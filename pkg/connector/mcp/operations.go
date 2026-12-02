package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/agent-guide/agent-gateway/pkg/connector/execution"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// UpstreamProgress is progress observed during an upstream operation.
type UpstreamProgress struct {
	ProgressToken any
	Progress      float64
	Total         *float64
	Message       string
}

func (m *Engine) CallTool(ctx context.Context, target *Target, call execution.ToolCall) (*sdk.CallToolResult, error) {
	var relay func(UpstreamProgress)
	if call.Progress != nil {
		ch := make(chan UpstreamProgress, 64)
		done := make(chan struct{})
		go func() {
			defer func() { _ = recover(); close(done) }()
			for p := range ch {
				call.Progress(execution.Progress{ProgressToken: p.ProgressToken, Progress: p.Progress, Total: p.Total, Message: p.Message})
			}
		}()
		defer func() { close(ch); <-done }()
		relay = progressRelay(ch)
	}
	return callUpstream(ctx, m, target, retryRejectedTool, func(s *Session) (*sdk.CallToolResult, error) {
		params := &sdk.CallToolParams{Name: call.Name, Arguments: call.Arguments}
		defer s.progress.listen(params, relay)()
		var rejected atomic.Bool
		attemptCtx := context.WithValue(ctx, toolSessionRejectionKey{}, &rejected)
		result, err := s.client.CallTool(attemptCtx, params)
		if errors.Is(err, sdk.ErrSessionMissing) && rejected.Load() {
			err = &toolSessionRejection{cause: err}
		}
		return result, err
	})
}

type toolSessionRejection struct{ cause error }

func (e *toolSessionRejection) Error() string { return e.cause.Error() }
func (e *toolSessionRejection) Unwrap() error { return e.cause }

func (m *Engine) ReadResource(ctx context.Context, target *Target, uri string, progress chan<- UpstreamProgress) (*sdk.ReadResourceResult, error) {
	if uri == "" {
		return nil, fmt.Errorf("resource uri is required")
	}
	return callUpstream(ctx, m, target, retryRead, func(s *Session) (*sdk.ReadResourceResult, error) {
		params := &sdk.ReadResourceParams{URI: uri}
		defer s.progress.listen(params, progressRelay(progress))()
		return s.client.ReadResource(ctx, params)
	})
}

func (m *Engine) GetPrompt(ctx context.Context, target *Target, name string, args map[string]any, progress chan<- UpstreamProgress) (*sdk.GetPromptResult, error) {
	if name == "" {
		return nil, fmt.Errorf("prompt name is required")
	}
	ctx = context.WithValue(ctx, requestArgumentsKey{}, args)
	return callUpstream(ctx, m, target, retryRead, func(s *Session) (*sdk.GetPromptResult, error) {
		params := &sdk.GetPromptParams{Name: name}
		defer s.progress.listen(params, progressRelay(progress))()
		return s.client.GetPrompt(ctx, params)
	})
}

func (m *Engine) Complete(ctx context.Context, target *Target, ref sdk.CompleteReference, argument sdk.CompleteParamsArgument, args map[string]string) (*sdk.CompleteResult, error) {
	switch ref.Type {
	case "":
		return nil, fmt.Errorf("completion ref type is required")
	case "ref/prompt":
		if ref.Name == "" {
			return nil, fmt.Errorf("completion ref name is required")
		}
	case "ref/resource":
		if ref.URI == "" {
			return nil, fmt.Errorf("completion ref uri is required")
		}
	}
	if argument.Name == "" {
		return nil, fmt.Errorf("completion argument name is required")
	}
	return callUpstream(ctx, m, target, retryRead, func(s *Session) (*sdk.CompleteResult, error) {
		params := &sdk.CompleteParams{
			Ref:      &ref,
			Argument: argument,
		}
		if len(args) != 0 {
			params.Context = &sdk.CompleteContext{Arguments: args}
		}
		return s.client.Complete(ctx, params)
	})
}

func progressRelay(progress chan<- UpstreamProgress) func(UpstreamProgress) {
	if progress == nil {
		return nil
	}
	return func(p UpstreamProgress) {
		select {
		case progress <- p:
		default:
		}
	}
}

type sessionRetry uint8

const (
	noRetry sessionRetry = iota
	retryRead
	retryRejectedTool
)

// callUpstream can replace a failed cached session. A tool call is replayed
// only after that attempt's own response confirms a missing session.
func callUpstream[S sdk.Result](ctx context.Context, m *Engine, target *Target, mode sessionRetry, call func(*Session) (S, error)) (S, error) {
	var zero S
	session, reused, err := m.sessionClient(ctx, target)
	if err != nil {
		return zero, err
	}
	result, err := call(session)
	if err != nil && ctx.Err() == nil && shouldRetireSession(err, mode == retryRead) {
		_, rejectedTool := errors.AsType[*toolSessionRejection](err)
		retry := mode == retryRejectedTool && rejectedTool ||
			mode == retryRead && (reused || errors.Is(err, sdk.ErrSessionMissing))
		if m.retireSession(target.id) && retry {
			session, _, err = m.sessionClient(ctx, target)
			if err == nil {
				result, err = call(session)
				if err != nil && ctx.Err() == nil && shouldRetireSession(err, mode == retryRead) {
					m.retireSession(target.id)
				}
			}
		}
	}
	if err != nil {
		return zero, err
	}

	if pending, ok := any(result).(interface{ NeedsInput() bool }); ok && pending.NeedsInput() {
		return zero, &execution.CallError{Category: "unsupported_capability", Message: "MCP upstream result requires further client input"}
	}
	// The SDK may retain list and resource results in the shared session.
	// Give the caller its own copy so edits cannot change the session's cache.
	if _, ok := any(result).(sdk.CacheableResult); !ok {
		return result, nil
	}
	return cloneResult(result)
}

func cloneResult[S sdk.Result](result S) (S, error) {
	var zero S
	data, err := json.Marshal(result)
	if err != nil {
		return zero, fmt.Errorf("encode MCP result: %w", err)
	}
	var copied S
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&copied); err != nil {
		return zero, fmt.Errorf("copy MCP result: %w", err)
	}
	return copied, nil
}

func shouldRetireSession(err error, canRetryRead bool) bool {
	if _, ok := errors.AsType[catalogPaginationError](err); ok {
		return false
	}
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) {
		return true
	}
	// Request rejections leave the session healthy. Older peers use -32002
	// for missing resources, which newer peers report as InvalidParams.
	switch rpcErr.Code {
	case jsonrpc.CodeMethodNotFound, jsonrpc.CodeInvalidParams, -32002:
		return false
	}
	return canRetryRead
}
