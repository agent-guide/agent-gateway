package session

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	acptransport "github.com/agent-guide/agent-gateway/pkg/acp/transport"
	"go.uber.org/zap"
)

type diagnosticKey struct{}

type turnDiagnostics struct {
	logger *zap.Logger
	start  time.Time
}

// WithDiagnosticLogger attaches a request-scoped logger. Callers supply any
// gateway correlation fields; the native host does not interpret their identity.
// Diagnostic records never include protocol payloads or raw error strings.
func WithDiagnosticLogger(ctx context.Context, logger *zap.Logger) context.Context {
	return context.WithValue(ctx, diagnosticKey{}, turnDiagnostics{logger: logger, start: time.Now()})
}

func diagnostic(ctx context.Context, phase string, fields ...zap.Field) {
	d, ok := ctx.Value(diagnosticKey{}).(turnDiagnostics)
	if !ok || d.logger == nil {
		return
	}
	fields = append(fields, zap.String("phase", phase),
		zap.String("timestamp", time.Now().UTC().Format(time.RFC3339Nano)),
		zap.Int64("elapsed_ms", time.Since(d.start).Milliseconds()))
	d.logger.Debug("acp: "+phase, fields...)
}

func diagnosticPhase(ctx context.Context, phase string, fields ...zap.Field) func(error) {
	start := time.Now()
	diagnostic(ctx, phase+" started", fields...)
	return func(err error) {
		completed := append([]zap.Field{}, fields...)
		completed = append(completed, zap.Int64("duration_ms", time.Since(start).Milliseconds()), zap.Bool("success", err == nil), zap.Bool("cancelled", errors.Is(err, context.Canceled)), zap.Bool("deadline_exceeded", errors.Is(err, context.DeadlineExceeded)))
		diagnostic(ctx, phase+" completed", completed...)
	}
}

func (i *instance) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	raw, _, err := i.requestWithOrder(ctx, method, params)
	return raw, err
}

func (i *instance) requestWithOrder(ctx context.Context, method string, params any) (raw json.RawMessage, order uint64, err error) {
	finish := diagnosticPhase(ctx, "request", zap.String("method", method), zap.String("session_id", i.sessionID))
	defer func() { finish(err) }()
	if t, ok := i.t.(interface {
		RequestWithOrder(context.Context, string, any) (json.RawMessage, uint64, error)
	}); ok {
		return t.RequestWithOrder(ctx, method, params)
	}
	raw, err = i.t.Request(ctx, method, params)
	return raw, 0, err
}

// A remote cancellation can complete normally while the local context is live.
// Keep this diagnostic outcome separate from the client-facing return value.
func cancelledDiagnosticError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return context.Canceled
}

func (m *Manager) recordInitializeError(ctx context.Context, err error) {
	var initErr *initializeError
	if !errors.As(err, &initErr) {
		return
	}
	m.mu.Lock()
	m.initializeFailures++
	used, limit := m.slotsUsedLocked(), m.pool.MaxTotalInstances
	m.mu.Unlock()
	d, ok := ctx.Value(diagnosticKey{}).(turnDiagnostics)
	if !ok || d.logger == nil || errors.Is(err, context.Canceled) {
		return
	}
	fields := []zap.Field{
		zap.String("phase", "initialize"),
		zap.Int("instances", used),
		zap.Int("max_total_instances", limit),
	}
	var exit *acptransport.ProcessExitError
	var rpc *acptransport.RPCError
	switch {
	case errors.As(err, &exit):
		fields = append(fields, zap.String("cause", "process_exit"), zap.Int("exit_code", exit.ExitCode), zap.String("signal", exit.Signal))
	case errors.Is(err, context.DeadlineExceeded):
		fields = append(fields, zap.String("cause", "timeout"))
	case errors.As(err, &rpc):
		fields = append(fields, zap.String("cause", "rpc_error"), zap.Int("rpc_code", rpc.Code))
	default:
		fields = append(fields, zap.String("cause", "protocol_or_transport"))
	}
	d.logger.Warn("acp: initialize failed", fields...)
}
