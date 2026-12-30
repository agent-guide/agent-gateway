package transport

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStdioTransportPermissionHandlerPreservesSelectedOptionID(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	env := append(os.Environ(), "AGW_ACP_STDIO_HELPER=permission")
	tr, err := Open(ctx, ProcessConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestStdioTransportHelper", "--"},
		Env:     env,
	}, Handlers{
		Permission: func(context.Context, json.RawMessage) PermissionResponse {
			return PermissionResponse{Outcome: PermissionOutcomeSelected, SelectedOptionID: " allow_once "}
		},
	})
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	defer tr.Close()

	// The helper exits non-zero unless the permission response uses the nested
	// ACP RequestPermissionOutcome shape, so a successful Request proves the
	// wire format, and the echoed fields prove the option id round-trips.
	result, err := tr.Request(ctx, "ping", map[string]any{"ok": true})
	if err != nil {
		t.Fatalf("Request returned error: %v", err)
	}
	var payload struct {
		Outcome  string `json:"outcome"`
		OptionID string `json:"optionId"`
	}
	if err := json.Unmarshal(result, &payload); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if payload.Outcome != PermissionOutcomeSelected {
		t.Fatalf("permission outcome = %q, want %q", payload.Outcome, PermissionOutcomeSelected)
	}
	if payload.OptionID != " allow_once " {
		t.Fatalf("selected option id = %q, want %q", payload.OptionID, " allow_once ")
	}
}

func TestStdioTransportDeniedPermissionIsCancelled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	env := append(os.Environ(), "AGW_ACP_STDIO_HELPER=permission")
	tr, err := Open(ctx, ProcessConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestStdioTransportHelper", "--"},
		Env:     env,
	}, Handlers{
		// Anything that is not an explicit "selected" with an option id must
		// fail closed to "cancelled" on the wire.
		Permission: func(context.Context, json.RawMessage) PermissionResponse {
			return PermissionResponse{Outcome: "declined", SelectedOptionID: "allow_once"}
		},
	})
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	defer tr.Close()

	result, err := tr.Request(ctx, "ping", map[string]any{"ok": true})
	if err != nil {
		t.Fatalf("Request returned error: %v", err)
	}
	var payload struct {
		Outcome  string `json:"outcome"`
		OptionID string `json:"optionId"`
	}
	if err := json.Unmarshal(result, &payload); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if payload.Outcome != PermissionOutcomeCancelled {
		t.Fatalf("permission outcome = %q, want %q", payload.Outcome, PermissionOutcomeCancelled)
	}
	if payload.OptionID != "" {
		t.Fatalf("cancelled outcome carried option id %q, want empty", payload.OptionID)
	}
}

func TestStdioTransportRepliesMethodNotFoundForUnhandledServerRequest(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	env := append(os.Environ(), "AGW_ACP_STDIO_HELPER=unhandled")
	tr, err := Open(ctx, ProcessConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestStdioTransportHelper", "--"},
		Env:     env,
	}, Handlers{})
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	defer tr.Close()

	// The helper issues a server-initiated fs/read_text_file request and only
	// answers the ping once it has received a JSON-RPC error response. A timeout
	// here would mean the transport dropped the request and deadlocked the agent.
	result, err := tr.Request(ctx, "ping", map[string]any{"ok": true})
	if err != nil {
		t.Fatalf("Request returned error: %v", err)
	}
	var payload struct {
		ErrorCode int `json:"errorCode"`
	}
	if err := json.Unmarshal(result, &payload); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if payload.ErrorCode != -32601 {
		t.Fatalf("error code = %d, want -32601", payload.ErrorCode)
	}
}

func TestStdioTransportPreflightRejectsMissingCommand(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := Open(ctx, ProcessConfig{Command: "agw-nonexistent-acp-binary"}, Handlers{})
	if err == nil {
		t.Fatal("Open returned nil error for a missing command")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("error = %q, want it to mention the command was not found", err)
	}
}

func TestStdioTransportValidatesResponseEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name, frame string
		valid       bool
	}{
		{"missing result", `{"jsonrpc":"2.0","id":"1"}`, false},
		{"both result and error", `{"jsonrpc":"2.0","id":"1","result":{},"error":null}`, false},
		{"malformed error", `{"jsonrpc":"2.0","id":"1","error":{}}`, false},
		{"request fields in response", `{"jsonrpc":"2.0","id":"1","params":{},"result":{}}`, false},
		{"response fields in request", `{"jsonrpc":"2.0","id":"1","method":"ping","result":{}}`, false},
		{"empty method in response", `{"jsonrpc":"2.0","id":"1","method":"","result":{}}`, false},
		{"wrong ID type", `{"jsonrpc":"2.0","id":1,"result":{}}`, false},
		{"escaped ID", `{"jsonrpc":"2.0","id":"\u0031","result":{}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			tr, err := Open(ctx, ProcessConfig{
				Command: os.Args[0],
				Args:    []string{"-test.run=TestStdioTransportHelper", "--"},
				Env:     append(os.Environ(), "AGW_ACP_STDIO_HELPER=response", "AGW_ACP_STDIO_RESPONSE="+tc.frame),
			}, Handlers{})
			if err != nil {
				t.Fatal(err)
			}
			defer tr.Close()
			result, err := tr.Request(ctx, "ping", nil)
			if tc.valid {
				if err != nil || string(result) != "{}" {
					t.Fatalf("valid response: result = %s, error = %v", result, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "invalid JSON-RPC response") {
				t.Fatalf("malformed response: result = %s, error = %v", result, err)
			}
		})
	}
}

func TestStdioTransportRejectsInvalidRequestFields(t *testing.T) {
	for _, frame := range []string{
		`{"jsonrpc":"2.0","id":true,"method":"session/request_permission","params":{}}`,
		`{"jsonrpc":"2.0","id":{},"method":"session/request_permission","params":{}}`,
		`{"jsonrpc":"2.0","method":"session/update","params":"invalid"}`,
		`{"jsonrpc":"2.0","method":"session/update","params":null}`,
	} {
		var tr StdioTransport
		if err := tr.readLoop(strings.NewReader(frame)); err == nil || !strings.Contains(err.Error(), "invalid JSON-RPC request") {
			t.Errorf("readLoop(%s) returned %v", frame, err)
		}
	}
}

func TestStdioTransportPermissionTimeoutFailsClosed(t *testing.T) {
	prev := permissionTimeout
	permissionTimeout = 50 * time.Millisecond
	defer func() { permissionTimeout = prev }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	release := make(chan struct{})
	defer close(release)

	env := append(os.Environ(), "AGW_ACP_STDIO_HELPER=permission")
	tr, err := Open(ctx, ProcessConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestStdioTransportHelper", "--"},
		Env:     env,
	}, Handlers{
		// Block past the timeout, ignoring ctx, to prove the transport itself
		// fails closed rather than waiting on a wedged handler.
		Permission: func(context.Context, json.RawMessage) PermissionResponse {
			<-release
			return PermissionResponse{Outcome: PermissionOutcomeSelected, SelectedOptionID: "allow_once"}
		},
	})
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	defer tr.Close()

	result, err := tr.Request(ctx, "ping", map[string]any{"ok": true})
	if err != nil {
		t.Fatalf("Request returned error: %v", err)
	}
	var payload struct {
		Outcome  string `json:"outcome"`
		OptionID string `json:"optionId"`
	}
	if err := json.Unmarshal(result, &payload); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if payload.Outcome != PermissionOutcomeCancelled {
		t.Fatalf("permission outcome = %q, want %q on timeout", payload.Outcome, PermissionOutcomeCancelled)
	}
}

func TestStdioTransportSurfacesStderrOnExit(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	env := append(os.Environ(), "AGW_ACP_STDIO_HELPER=stderr")
	tr, err := Open(ctx, ProcessConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestStdioTransportHelper", "--"},
		Env:     env,
	}, Handlers{})
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	defer tr.Close()

	_, err = tr.Request(ctx, "ping", map[string]any{"ok": true})
	if err == nil {
		t.Fatal("Request returned nil error after the process exited")
	}
	var exit *ProcessExitError
	if !errors.As(err, &exit) || exit.ExitCode != 1 || exit.Signal != "" {
		t.Fatalf("expected structured exit code 1, got %v", err)
	}
	if !strings.Contains(err.Error(), "agent-boom") {
		t.Fatalf("error = %q, want it to include captured stderr %q", err, "agent-boom")
	}
}

func TestStdioTransportDrainsLargeJSONLFrameOnExit(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	env := append(os.Environ(), "AGW_ACP_STDIO_HELPER=large")
	tr, err := Open(ctx, ProcessConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestStdioTransportHelper", "--"},
		Env:     env,
	}, Handlers{})
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	defer tr.Close()

	result, err := tr.Request(ctx, "ping", map[string]any{"ok": true})
	if err != nil {
		t.Fatalf("Request returned error for a large JSONL frame: %v", err)
	}
	var payload struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(result, &payload); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if len(payload.Text) < 128*1024 {
		t.Fatalf("large frame text length = %d, want at least 128KiB", len(payload.Text))
	}
}

func TestStdioTransportRetiresProcessWhenStdoutCloses(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	tr, err := Open(ctx, ProcessConfig{
		Command: "/bin/sh",
		Args:    []string{"-c", "read -r request; exec 1>&-; while read -r request; do :; done"},
	}, Handlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	if _, err := tr.Request(ctx, "ping", nil); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("request after stdout EOF = %v, want a transport failure", err)
	}
	if tr.Alive() {
		t.Fatal("adapter with closed stdout remained reusable")
	}
}

func TestStdioTransportCancelsBlockedRequestWrite(t *testing.T) {
	t.Parallel()
	tr, err := Open(t.Context(), ProcessConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestStdioTransportHelper", "--"},
		Env:     append(os.Environ(), "AGW_ACP_STDIO_HELPER=blocked"),
	}, Handlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := tr.Request(ctx, "session/prompt", map[string]string{"input": strings.Repeat("x", 1<<20)})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) || tr.Alive() {
			t.Fatalf("blocked request = %v, transport alive = %t", err, tr.Alive())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("request remained blocked after its deadline")
	}
}

func TestStdioTransportCancellationHonorsContextWhileWaitingToWrite(t *testing.T) {
	t.Parallel()
	tr, err := Open(t.Context(), ProcessConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestStdioTransportHelper", "--"},
		Env:     append(os.Environ(), "AGW_ACP_STDIO_HELPER=blocked"),
	}, Handlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	stdio := tr.(*StdioTransport)
	stdio.writeGate <- struct{}{}
	defer func() { <-stdio.writeGate }()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err = tr.Notify(ctx, "session/cancel", map[string]string{"sessionId": "session-1"})
	if !errors.Is(err, context.DeadlineExceeded) || !tr.Alive() {
		t.Fatalf("queued cancellation = %v, transport alive = %t", err, tr.Alive())
	}
}

func TestStdioTransportHelper(t *testing.T) {
	mode := os.Getenv("AGW_ACP_STDIO_HELPER")
	if mode == "" {
		return
	}
	if mode == "stderr" {
		_, _ = fmt.Fprintln(os.Stderr, "agent-boom")
		os.Exit(1)
	}
	if mode == "blocked" {
		<-time.After(time.Minute)
		os.Exit(3)
	}
	scanner := bufio.NewScanner(os.Stdin)
	writer := bufio.NewWriter(os.Stdout)
	defer writer.Flush()

	if !scanner.Scan() {
		os.Exit(2)
	}
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
		os.Exit(2)
	}
	if strings.TrimSpace(req.Method) != "ping" {
		os.Exit(2)
	}

	switch mode {
	case "permission":
		runPermissionHelper(scanner, writer, req.ID)
	case "unhandled":
		runUnhandledHelper(scanner, writer, req.ID)
	case "response":
		_, _ = fmt.Fprintln(writer, os.Getenv("AGW_ACP_STDIO_RESPONSE"))
		_ = writer.Flush()
		os.Exit(0)
	case "large":
		writeJSON(writer, map[string]any{
			"jsonrpc": "2.0",
			"id":      json.RawMessage(req.ID),
			"result":  map[string]any{"text": strings.Repeat("x", 128*1024)},
		})
		os.Exit(0)
	default:
		os.Exit(2)
	}
}

func runPermissionHelper(scanner *bufio.Scanner, writer *bufio.Writer, pingID json.RawMessage) {
	writeJSON(writer, map[string]any{
		"jsonrpc": "2.0",
		"id":      "perm-1",
		"method":  "session/request_permission",
		"params": map[string]any{
			"options": []map[string]any{
				{"id": "reject_once", "kind": "reject"},
				{"id": "allow_once", "kind": "allow"},
			},
		},
	})
	if !scanner.Scan() {
		os.Exit(2)
	}
	// Decode strictly against the nested ACP RequestPermissionResponse shape.
	// A flat {"outcome":"selected",...} response fails to unmarshal here (a
	// string cannot decode into the outcome object), so the helper exits and the
	// test sees a transport error rather than a false pass.
	var resp struct {
		Result struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		} `json:"result"`
	}
	if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
		os.Exit(3)
	}
	if strings.TrimSpace(resp.Result.Outcome.Outcome) == "" {
		os.Exit(4)
	}
	writeJSON(writer, map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(pingID),
		"result": map[string]any{
			"outcome":  resp.Result.Outcome.Outcome,
			"optionId": resp.Result.Outcome.OptionID,
		},
	})
	os.Exit(0)
}

func runUnhandledHelper(scanner *bufio.Scanner, writer *bufio.Writer, pingID json.RawMessage) {
	writeJSON(writer, map[string]any{
		"jsonrpc": "2.0",
		"id":      "fs-1",
		"method":  "fs/read_text_file",
		"params":  map[string]any{"path": "/etc/hosts"},
	})
	if !scanner.Scan() {
		os.Exit(2)
	}
	var resp struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
		os.Exit(3)
	}
	code := 0
	if resp.Error != nil {
		code = resp.Error.Code
	}
	writeJSON(writer, map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(pingID),
		"result":  map[string]any{"errorCode": code},
	})
	os.Exit(0)
}

func writeJSON(w *bufio.Writer, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	_, _ = w.Write(append(data, '\n'))
	_ = w.Flush()
}

func TestUpdateOverflowIsReportedPerSubscriber(t *testing.T) {
	tr := &StdioTransport{updates: make(map[chan Message]*updateSubscriber)}
	slow, overflow, stopSlow := tr.Updates(1)
	fast, fastOverflow, stopFast := tr.Updates(2)
	tr.publish(Message{Method: "first"})
	tr.publish(Message{Method: "second"})

	select {
	case <-overflow:
	default:
		t.Fatal("full update buffer did not signal overflow")
	}
	select {
	case <-fastOverflow:
		t.Fatal("slow subscriber affected a separate update stream")
	default:
	}
	if err := stopSlow(); !errors.Is(err, ErrUpdateOverflow) {
		t.Fatalf("unsubscribe error = %v", err)
	}
	if msg := <-slow; msg.Method != "first" {
		t.Fatalf("queued message = %+v", msg)
	}
	if _, open := <-slow; open {
		t.Fatal("unsubscribed stream is still open")
	}
	if err := stopFast(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"first", "second"} {
		if msg := <-fast; msg.Method != want {
			t.Fatalf("queued message = %+v, want %s", msg, want)
		}
	}
}

func TestOpenKeepsRelativeLauncherAnchoredToGatewayDirectory(t *testing.T) {
	bin, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	gatewayDir, workspace := t.TempDir(), t.TempDir()
	if err := os.Symlink(bin, filepath.Join(gatewayDir, "acp-helper")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(gatewayDir)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tr, err := Open(ctx, ProcessConfig{
		Command: "./acp-helper",
		Args:    []string{"-test.run=TestStdioTransportHelper", "--"},
		Dir:     workspace,
		Env:     append(os.Environ(), "AGW_ACP_STDIO_HELPER=large"),
	}, Handlers{})
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	if _, err := tr.Request(ctx, "ping", nil); err != nil {
		t.Fatal(err)
	}
}

func TestResponsesAndUpdatesShareWireOrder(t *testing.T) {
	ch := make(chan response, 1)
	tr := &StdioTransport{pending: map[string]chan response{"opt": ch}, updates: make(map[chan Message]*updateSubscriber)}
	updates, _, stop := tr.Updates(2)
	defer stop()
	err := tr.readLoop(strings.NewReader(`{"jsonrpc":"2.0","method":"session/update","params":{}}
{"jsonrpc":"2.0","id":"opt","result":{}}
{"jsonrpc":"2.0","method":"session/update","params":{}}
`))
	if err != nil {
		t.Fatal(err)
	}
	before, after := (<-updates).Order, (<-updates).Order
	if seq := (<-ch).order; before == 0 || !(before < seq && seq < after) {
		t.Fatalf("wire order %d, %d, %d", before, seq, after)
	}
}

func TestCloseWaitsForProcessExit(t *testing.T) {
	tr, err := Open(t.Context(), ProcessConfig{
		Command: os.Args[0],
		Args:    []string{"-test.run=TestStdioTransportHelper", "--"},
		Env:     append(os.Environ(), "AGW_ACP_STDIO_HELPER=blocked"),
	}, Handlers{})
	if err != nil {
		t.Fatal(err)
	}
	stdio := tr.(*StdioTransport)
	for range 2 {
		if err := tr.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-stdio.done:
			if stdio.cmd.ProcessState == nil {
				t.Fatal("process was not reaped")
			}
		default:
			t.Fatal("Close returned before the adapter finished exiting")
		}
	}
}
