package transport

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type ProcessConfig struct {
	Command string
	Args    []string
	Dir     string
	Env     []string
}

const (
	// PermissionOutcomeSelected and PermissionOutcomeCancelled are the only two
	// ACP RequestPermissionOutcome discriminators.
	PermissionOutcomeSelected  = "selected"
	PermissionOutcomeCancelled = "cancelled"
)

// PermissionResponse is the host's decision for a session/request_permission.
// Outcome is the ACP outcome discriminator ("selected" or "cancelled");
// SelectedOptionID is required when Outcome == "selected".
type PermissionResponse struct {
	Outcome          string
	SelectedOptionID string
}

// permissionResultWire is the on-wire ACP RequestPermissionResponse shape:
// {"outcome":{"outcome":"selected","optionId":"..."}} or {"outcome":{"outcome":"cancelled"}}.
type permissionResultWire struct {
	Outcome permissionOutcomeWire `json:"outcome"`
}

type permissionOutcomeWire struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}

type Handlers struct {
	Permission func(ctx context.Context, params json.RawMessage) PermissionResponse
}

type Message struct {
	Order  uint64 `json:"-"` // inbound frame order on this connection
	Method string
	Params json.RawMessage
}

// ErrUpdateOverflow means a subscriber could not keep up with the agent.
var ErrUpdateOverflow = errors.New("ACP update buffer overflow")

type Transport interface {
	Request(ctx context.Context, method string, params any) (json.RawMessage, error)
	Notify(ctx context.Context, method string, params any) error
	// Updates subscribes without blocking JSON-RPC responses. On the first
	// dropped update, overflow closes. Unsubscribe stops delivery and returns
	// ErrUpdateOverflow if any update was dropped during this subscription.
	Updates(buffer int) (messages <-chan Message, overflow <-chan struct{}, unsubscribe func() error)
	// Alive reports whether the underlying connection is still usable. A pooled
	// transport whose process has exited must not be reused.
	Alive() bool
	Close() error
}

// permissionTimeout bounds how long a host permission handler may take before
// the transport fails closed (responds "cancelled"). It is a var so tests can
// shorten it.
var permissionTimeout = 60 * time.Second

// stderrCaptureBytes caps how much agent stderr is retained for diagnostics.
const stderrCaptureBytes = 8 * 1024

// stdioMaxFrameBytes caps one JSONL frame from the ACP subprocess. The default
// bufio.Scanner limit is 64 KiB, which is too small for real tool output and
// structured content updates.
const stdioMaxFrameBytes = 16 * 1024 * 1024

// Bound draining if an agent exits while a descendant still holds its pipes.
const processDrainTimeout = 2 * time.Second

// A wedged adapter must not block requests and cancellation on its stdin.
const processWriteTimeout = 5 * time.Second

type StdioTransport struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	stderr *ringBuffer

	writeGate chan struct{}
	seq       atomic.Uint64
	closing   atomic.Bool

	pendingMu sync.Mutex
	pending   map[string]chan response
	exitErr   error

	updatesMu sync.Mutex
	updates   map[chan Message]*updateSubscriber

	done chan struct{}

	handlers Handlers
}

type updateSubscriber struct {
	overflow chan struct{}
	dropped  bool
}

// ringBuffer keeps the most recent bytes written to it, bounded to max.
type ringBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (r *ringBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	if len(r.buf) > r.max {
		r.buf = r.buf[len(r.buf)-r.max:]
	}
	return len(p), nil
}

func (r *ringBuffer) String() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.TrimSpace(string(r.buf))
}

type wireMessage struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

// RPCError retains the adapter's structured JSON-RPC error for protocol
// decisions. Keep Data out of public error messages and diagnostics.
type RPCError struct {
	Code    int
	Message string
	Data    json.RawMessage
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("acp error %d: %s", e.Code, e.Message)
}

type response struct {
	order  uint64
	result json.RawMessage
	err    error
}

func Open(ctx context.Context, cfg ProcessConfig, handlers Handlers) (Transport, error) {
	command := strings.TrimSpace(cfg.Command)
	if command == "" {
		return nil, fmt.Errorf("acp command is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resolved, err := exec.LookPath(command)
	if err != nil {
		return nil, fmt.Errorf("acp command %q not found: %w", command, err)
	}
	// Anchor an explicit relative command before applying the Agent workspace.
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return nil, fmt.Errorf("resolve acp command %q: %w", command, err)
	}
	cmd := exec.Command(resolved, cfg.Args...)
	cmd.Args[0] = command
	cmd.Dir = strings.TrimSpace(cfg.Dir)
	cmd.WaitDelay = processDrainTimeout
	if len(cfg.Env) > 0 {
		cmd.Env = cfg.Env
	} else {
		cmd.Env = os.Environ()
	}
	stderr := &ringBuffer{max: stderrCaptureBytes}
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// Own the read end so cmd.Wait cannot close it before the final ACP frames
	// have been delivered to pending requests.
	stdout, childStdout, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	cmd.Stdout = childStdout
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = childStdout.Close()
		return nil, err
	}
	_ = childStdout.Close()
	t := &StdioTransport{
		cmd:       cmd,
		in:        stdin,
		stderr:    stderr,
		writeGate: make(chan struct{}, 1),
		pending:   map[string]chan response{},
		updates:   map[chan Message]*updateSubscriber{},
		done:      make(chan struct{}),
		handlers:  handlers,
	}
	readDone := make(chan error, 1)
	go func() {
		defer stdout.Close()
		err := t.readLoop(stdout)
		// EOF ends the protocol even if the adapter is still running.
		// Retire it so pending requests can receive the process exit error.
		t.stop()
		readDone <- err
	}()
	go func() {
		_ = cmd.Wait()
		timer := time.AfterFunc(processDrainTimeout, func() { _ = stdout.Close() })
		err := <-readDone
		timer.Stop()
		if err == nil || errors.Is(err, os.ErrClosed) {
			err = t.processExitError()
		}
		t.closePending(err)
		close(t.done)
	}()
	select {
	case <-ctx.Done():
		_ = t.Close()
		return nil, ctx.Err()
	default:
		return t, nil
	}
}

func (t *StdioTransport) Request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	raw, _, err := t.RequestWithOrder(ctx, method, params)
	return raw, err
}

// RequestWithOrder returns the response's place among inbound notifications.
// Readers can apply snapshots in wire order even when consumers run later.
func (t *StdioTransport) RequestWithOrder(ctx context.Context, method string, params any) (json.RawMessage, uint64, error) {
	if t == nil {
		return nil, 0, fmt.Errorf("acp transport is nil")
	}
	id := strconv.FormatUint(t.seq.Add(1), 10)
	ch := make(chan response, 1)
	t.pendingMu.Lock()
	if t.exitErr != nil {
		err := t.exitErr
		t.pendingMu.Unlock()
		return nil, 0, err
	}
	t.pending[id] = ch
	t.pendingMu.Unlock()
	writeErr := t.write(ctx, wireMessage{JSONRPC: "2.0", ID: json.RawMessage(strconv.Quote(id)), Method: method, Params: mustMarshal(params)})
	if writeErr != nil && !errors.Is(writeErr, os.ErrClosed) && !errors.Is(writeErr, syscall.EPIPE) {
		t.deletePending(id)
		return nil, 0, writeErr
	}
	if writeErr != nil {
		// A closed stdin makes the transport unusable. Let the exit path
		// finish capturing stdout and stderr before failing the request.
		t.stop()
	}
	select {
	case res := <-ch:
		if res.err != nil && writeErr != nil {
			return nil, 0, errors.Join(res.err, writeErr)
		}
		return res.result, res.order, res.err
	case <-ctx.Done():
		t.deletePending(id)
		return nil, 0, ctx.Err()
	}
}

// ProcessExitError exposes only structured exit status to diagnostic code.
// The error string can contain sensitive agent stderr and must not be logged.
type ProcessExitError struct {
	ExitCode int
	Signal   string
	stderr   string
}

func (e *ProcessExitError) Error() string {
	if e.stderr != "" {
		return "acp process exited: " + e.stderr
	}
	return "acp process exited"
}

func (t *StdioTransport) processExitError() error {
	state := t.cmd.ProcessState // cmd.Wait has completed.
	exit := &ProcessExitError{ExitCode: -1, stderr: t.stderr.String()}
	if state != nil {
		exit.ExitCode = state.ExitCode()
		if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			exit.Signal = status.Signal().String()
		}
	}
	return exit
}

func (t *StdioTransport) Notify(ctx context.Context, method string, params any) error {
	if t == nil {
		return fmt.Errorf("acp transport is nil")
	}
	return t.write(ctx, wireMessage{JSONRPC: "2.0", Method: method, Params: mustMarshal(params)})
}

func (t *StdioTransport) Updates(buffer int) (<-chan Message, <-chan struct{}, func() error) {
	if buffer <= 0 {
		buffer = 64
	}
	ch := make(chan Message, buffer)
	sub := &updateSubscriber{overflow: make(chan struct{})}
	t.updatesMu.Lock()
	t.updates[ch] = sub
	t.updatesMu.Unlock()
	return ch, sub.overflow, func() error {
		t.updatesMu.Lock()
		defer t.updatesMu.Unlock()
		if _, ok := t.updates[ch]; ok {
			delete(t.updates, ch)
			close(ch)
		}
		if sub.dropped {
			return ErrUpdateOverflow
		}
		return nil
	}
}

func (t *StdioTransport) Alive() bool {
	if t == nil || t.closing.Load() {
		return false
	}
	select {
	case <-t.done:
		return false
	default:
		return true
	}
}

// Close keeps the caller's pool slot occupied until the adapter has exited
// and outstanding requests have received their terminal result.
func (t *StdioTransport) Close() error {
	if t == nil {
		return nil
	}
	t.stop()
	<-t.done
	return nil
}

// The read loop and interrupted writes must be able to initiate shutdown
// without waiting for the read loop itself to finish.
func (t *StdioTransport) stop() {
	if !t.closing.CompareAndSwap(false, true) {
		return
	}
	_ = t.in.Close()
	if t.cmd != nil && t.cmd.Process != nil {
		_ = t.cmd.Process.Kill()
	}
}

func (t *StdioTransport) readLoop(r io.Reader) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), stdioMaxFrameBytes)
	var order uint64
	for scanner.Scan() {
		order++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg struct {
			wireMessage
			Method json.RawMessage `json:"method"`
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil || msg.JSONRPC != "2.0" {
			return fmt.Errorf("ACP stdout contained an invalid JSON-RPC 2.0 message")
		}
		if len(msg.Method) == 0 {
			if err := t.handleResponse(msg.wireMessage, order); err != nil {
				return err
			}
			continue
		}
		if len(msg.Result) != 0 || len(msg.Error) != 0 {
			return fmt.Errorf("ACP stdout contained an invalid JSON-RPC response: method is not allowed")
		}
		var method string
		if err := json.Unmarshal(msg.Method, &method); err != nil || strings.TrimSpace(method) == "" {
			return fmt.Errorf("ACP stdout contained an invalid JSON-RPC request method")
		}
		if params := msg.Params; len(params) > 0 && params[0] != '{' && params[0] != '[' {
			return fmt.Errorf("ACP stdout contained invalid JSON-RPC request params: expected an object or array")
		}
		method = strings.TrimSpace(method)
		if len(msg.ID) > 0 {
			// RawMessage has already been validated as JSON. Its first byte
			// distinguishes strings, numbers, and null without rewriting the ID.
			switch msg.ID[0] {
			case '"', 'n', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			default:
				return fmt.Errorf("ACP stdout contained an invalid JSON-RPC request ID")
			}
			// Server-initiated request. It carries an id, so the agent blocks
			// until we answer. Resolve session/request_permission through the
			// permission handler; reply method-not-found to anything else rather
			// than dropping it (which would deadlock the agent).
			if method == "session/request_permission" {
				// Answer off the read loop so a slow/interactive handler never
				// stalls inbound session/update processing.
				go t.answerPermission(msg.ID, msg.Params)
				continue
			}
			_ = t.write(context.Background(), methodNotFound(msg.ID, method))
			continue
		}
		t.publish(Message{Order: order, Method: method, Params: msg.Params})
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read acp stdout: %w", err)
	}
	return nil
}

func (t *StdioTransport) handleResponse(msg wireMessage, order uint64) error {
	if len(msg.Params) != 0 {
		return fmt.Errorf("ACP stdout contained an invalid JSON-RPC response: params are not allowed")
	}
	var id *string
	if err := json.Unmarshal(msg.ID, &id); err != nil || id == nil && len(msg.Result) != 0 {
		return fmt.Errorf("ACP stdout contained an invalid JSON-RPC response ID")
	}
	if (len(msg.Result) == 0) == (len(msg.Error) == 0) {
		return fmt.Errorf("ACP stdout contained an invalid JSON-RPC response: expected exactly one of result or error")
	}
	res := response{order: order, result: msg.Result}
	if len(msg.Error) > 0 {
		var rpcError struct {
			Code    *int            `json:"code"`
			Message *string         `json:"message"`
			Data    json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(msg.Error, &rpcError); err != nil || rpcError.Code == nil || rpcError.Message == nil {
			return fmt.Errorf("ACP stdout contained an invalid JSON-RPC response error")
		}
		res.err = &RPCError{Code: *rpcError.Code, Message: *rpcError.Message, Data: rpcError.Data}
	}
	if id == nil {
		return nil // An error with a null ID has no associated host request.
	}
	t.pendingMu.Lock()
	ch := t.pending[*id]
	delete(t.pending, *id)
	t.pendingMu.Unlock()
	if ch != nil {
		ch <- res
	}
	return nil
}

func (t *StdioTransport) publish(msg Message) {
	t.updatesMu.Lock()
	defer t.updatesMu.Unlock()
	for ch, sub := range t.updates {
		select {
		case ch <- msg:
		default:
			if !sub.dropped {
				sub.dropped = true
				close(sub.overflow)
			}
		}
	}
}

func (t *StdioTransport) write(ctx context.Context, msg wireMessage) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, processWriteTimeout)
	defer cancel()
	select {
	case t.writeGate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-t.writeGate }()
	if err := ctx.Err(); err != nil {
		return err
	}
	// A cancelled write may leave a partial JSONL frame in the pipe. Close
	// the connection to unblock the write and prevent later frames using it.
	aborted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		t.stop()
		close(aborted)
	})
	_, err = t.in.Write(append(data, '\n'))
	if !stop() {
		<-aborted
		return ctx.Err()
	}
	return err
}

func (t *StdioTransport) deletePending(id string) {
	t.pendingMu.Lock()
	delete(t.pending, id)
	t.pendingMu.Unlock()
}

func (t *StdioTransport) closePending(err error) {
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	t.exitErr = err
	for id, ch := range t.pending {
		delete(t.pending, id)
		ch <- response{err: err}
	}
}

func (t *StdioTransport) answerPermission(id json.RawMessage, params json.RawMessage) {
	_ = t.write(context.Background(), t.permissionWire(id, t.resolvePermission(params)))
}

// resolvePermission runs the host permission decision with a fail-closed
// timeout. A missing handler or timed-out decision yields "cancelled".
func (t *StdioTransport) resolvePermission(params json.RawMessage) PermissionResponse {
	if t.handlers.Permission == nil {
		return PermissionResponse{Outcome: PermissionOutcomeCancelled}
	}
	ctx, cancel := context.WithTimeout(context.Background(), permissionTimeout)
	defer cancel()
	resultCh := make(chan PermissionResponse, 1)
	go func() { resultCh <- t.handlers.Permission(ctx, params) }()
	select {
	case res := <-resultCh:
		return res
	case <-ctx.Done():
		return PermissionResponse{Outcome: PermissionOutcomeCancelled}
	}
}

// permissionWire builds the nested ACP RequestPermissionResponse. It fails
// closed: only an explicit "selected" with a concrete option id is emitted as
// selected; everything else becomes "cancelled".
func (t *StdioTransport) permissionWire(id json.RawMessage, res PermissionResponse) wireMessage {
	wire := permissionResultWire{Outcome: permissionOutcomeWire{Outcome: PermissionOutcomeCancelled}}
	if strings.TrimSpace(res.Outcome) == PermissionOutcomeSelected {
		if optionID := res.SelectedOptionID; optionID != "" {
			wire.Outcome.Outcome = PermissionOutcomeSelected
			wire.Outcome.OptionID = optionID
		}
	}
	return wireMessage{
		JSONRPC: "2.0",
		ID:      id,
		Result:  mustMarshal(wire),
	}
}

// AllowOptionID returns the id of the permission option that grants access, or
// "" when none of the offered options is an allow/approve option. It never falls
// back to an arbitrary option, so callers fail closed when no allow option
// exists. The ACP v1 PermissionOption id field is "optionId"; the legacy "id"
// spelling is accepted as a fallback.
func AllowOptionID(params json.RawMessage) string {
	var payload struct {
		Options []struct {
			OptionID string `json:"optionId"`
			ID       string `json:"id"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if err := json.Unmarshal(params, &payload); err != nil {
		return ""
	}
	for _, option := range payload.Options {
		id := option.OptionID
		if id == "" {
			id = option.ID
		}
		if id == "" {
			continue
		}
		switch option.Kind {
		case "allow_once", "allow_always":
			return id
		}
	}
	return ""
}

func methodNotFound(id json.RawMessage, method string) wireMessage {
	return wireMessage{
		JSONRPC: "2.0",
		ID:      id,
		Error:   mustMarshal(map[string]any{"code": -32601, "message": "method not found: " + method}),
	}
}

func mustMarshal(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return data
}
