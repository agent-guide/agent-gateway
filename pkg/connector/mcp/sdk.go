package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// ProtocolVersion is the newest handshake-based version the gateway serves.
const ProtocolVersion = "2025-11-25"

type upstreamClient interface {
	Close() error
	ID() string
	InitializeResult() *sdk.InitializeResult
	ListTools(context.Context, *sdk.ListToolsParams) (*sdk.ListToolsResult, error)
	ListResources(context.Context, *sdk.ListResourcesParams) (*sdk.ListResourcesResult, error)
	ListResourceTemplates(context.Context, *sdk.ListResourceTemplatesParams) (*sdk.ListResourceTemplatesResult, error)
	ListPrompts(context.Context, *sdk.ListPromptsParams) (*sdk.ListPromptsResult, error)
	ReadResource(context.Context, *sdk.ReadResourceParams) (*sdk.ReadResourceResult, error)
	GetPrompt(context.Context, *sdk.GetPromptParams) (*sdk.GetPromptResult, error)
	Complete(context.Context, *sdk.CompleteParams) (*sdk.CompleteResult, error)
	CallTool(context.Context, *sdk.CallToolParams) (*sdk.CallToolResult, error)
}

type connectUpstream func(initialization, lifetime context.Context, progress *progressReceivers) (upstreamClient, error)

func newUpstreamClient(cfg Config, httpClient *http.Client) connectUpstream {
	return func(initialization, lifetime context.Context, progress *progressReceivers) (upstreamClient, error) {
		var transport sdk.Transport
		options := &sdk.ClientSessionOptions{}
		client := sdk.NewClient(&sdk.Implementation{Name: "agent-gateway", Version: "dev"}, &sdk.ClientOptions{
			MultiRoundTrip: &sdk.MultiRoundTripOptions{Disabled: true},
		})
		client.AddSendingMiddleware(gatewayRequestParams)
		switch cfg.Transport {
		case TransportStreamableHTTP:
			httpClient, _ := upstreamHTTPClient(httpClient, cfg, lifetime, progress)
			transport = &sdk.StreamableClientTransport{
				Endpoint: cfg.URL, HTTPClient: httpClient,
				DisableStandaloneSSE: true,
			}
		case TransportStdio:
			// Older commands can silently ignore server/discover. Bound the
			// probe independently so initialize still has the caller's budget.
			client.AddSendingMiddleware(boundedDiscover)
			cmd := exec.Command(cfg.Command, cfg.Args...)
			cmd.Env = osEnvWithOverrides(cfg.Env)
			transport = &sdk.CommandTransport{Command: cmd, TerminateDuration: 2 * time.Second}
		case TransportSSE:
			options.ProtocolVersion = ProtocolVersion
			httpClient, compatibility := upstreamHTTPClient(httpClient, cfg, lifetime, nil)
			client.AddSendingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
				return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
					if method == "notifications/initialized" {
						version := req.GetSession().(*sdk.ClientSession).InitializeResult().ProtocolVersion
						compatibility.legacyProtocol.Store(&version)
					}
					return next(ctx, method, req)
				}
			})
			transport = &sdk.SSEClientTransport{Endpoint: cfg.URL, HTTPClient: httpClient}
		default:
			return nil, fmt.Errorf("unsupported MCP upstream transport %q", cfg.Transport)
		}
		adapter := &sdkTransport{
			transport: transport, lifetime: lifetime, progress: progress,
			legacyStream: cfg.Transport != TransportStreamableHTTP,
			stdio:        cfg.Transport == TransportStdio,
		}
		session, err := client.Connect(initialization, adapter, options)
		if err != nil {
			if adapter.connection != nil {
				// Connect closes a failed SDK session but can discard Close's error.
				// The transports retain it and Close is idempotent.
				if closeErr := adapter.connection.Close(); closeErr != nil {
					return nil, &upstreamStartError{err, closeErr}
				}
			}
			return nil, err
		}
		return session, nil
	}
}

func boundedDiscover(next sdk.MethodHandler) sdk.MethodHandler {
	return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
		if method == "server/discover" {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Second)
			defer cancel()
		}
		return next(ctx, method, req)
	}
}

type upstreamStartError struct {
	cause    error
	closeErr error
}

func (e *upstreamStartError) Error() string   { return errors.Join(e.cause, e.closeErr).Error() }
func (e *upstreamStartError) Unwrap() []error { return []error{e.cause, e.closeErr} }

type sdkTransport struct {
	transport    sdk.Transport
	connection   sdk.Connection
	lifetime     context.Context
	progress     *progressReceivers
	legacyStream bool
	stdio        bool
}

func (t *sdkTransport) Connect(context.Context) (sdk.Connection, error) {
	if err := t.lifetime.Err(); err != nil {
		return nil, err
	}
	conn, err := t.transport.Connect(t.lifetime)
	if err != nil {
		return nil, err
	}
	t.connection = conn
	if t.stdio {
		conn = &stdioConnection{Connection: conn, writeGate: make(chan struct{}, 1)}
		// Closing the pipe on shutdown also unblocks writes to a child that
		// stopped reading. SDK session.Close waits for those writes.
		context.AfterFunc(t.lifetime, func() { _ = conn.Close() })
	}
	if t.legacyStream {
		return progressConnection{Connection: conn, receivers: t.progress}, nil
	}
	// The SDK Streamable HTTP connection uses a private interface to receive
	// protocol version and session updates. Pass it through directly.
	return conn, nil
}

// stdioConnection bounds admission to the SDK writer and interrupts an active
// write on cancellation. A partial JSON-RPC frame makes the pipe unusable.
type stdioConnection struct {
	sdk.Connection
	writeGate chan struct{}
}

func (c *stdioConnection) Write(ctx context.Context, msg jsonrpc.Message) error {
	select {
	case c.writeGate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-c.writeGate }()
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	err := c.Connection.Write(ctx, msg)
	if !stop() {
		return ctx.Err()
	}
	return err
}

type progressConnection struct {
	sdk.Connection
	receivers *progressReceivers
}

func (c progressConnection) Read(ctx context.Context) (jsonrpc.Message, error) {
	for {
		msg, err := c.Connection.Read(ctx)
		req, ok := msg.(*jsonrpc.Request)
		if err != nil || !ok || req.IsCall() || req.Method != "notifications/progress" {
			return msg, err
		}
		// Read progress before handing over the final response. This also
		// preserves the presence of an explicit zero total from legacy peers.
		if notification := decodeProgress(req.Params); notification != nil {
			c.receivers.notify(*notification, true)
		}
	}
}

type progressReceivers struct {
	mu        sync.Mutex
	listeners map[string]func(UpstreamProgress)
}

func (p *progressReceivers) listen(params sdk.RequestParams, receive func(UpstreamProgress)) func() {
	token := "agw-" + uuid.NewString()
	if receive != nil {
		params.SetProgressToken(token)
	}
	p.mu.Lock()
	if p.listeners == nil {
		p.listeners = make(map[string]func(UpstreamProgress))
	}
	p.listeners[token] = receive
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		delete(p.listeners, token)
		p.mu.Unlock()
	}
}

func (p *progressReceivers) notify(progress UpstreamProgress, allowUnmatched bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	token, _ := progress.ProgressToken.(string)
	if listener := p.listeners[token]; listener != nil {
		listener(progress)
		return
	}
	// Some older servers supply their own token. Associate that progress
	// only when there is exactly one possible receiving operation.
	if allowUnmatched && len(p.listeners) == 1 && !strings.HasPrefix(token, "agw-") {
		for _, listener := range p.listeners {
			if listener != nil {
				listener(progress)
			}
		}
	}
}

type requestArgumentsKey struct{}

type requestWithParams struct {
	sdk.Request
	params sdk.Params
}

func (r requestWithParams) GetParams() sdk.Params { return r.params }

// Keep the gateway's existing prompt argument values and the legacy top-level
// completion arguments on the wire. The embedded SDK params carry SDK metadata.
func gatewayRequestParams(next sdk.MethodHandler) sdk.MethodHandler {
	return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
		switch params := req.GetParams().(type) {
		case *sdk.GetPromptParams:
			args, _ := ctx.Value(requestArgumentsKey{}).(map[string]any)
			req = requestWithParams{req, &struct {
				*sdk.GetPromptParams
				Arguments map[string]any `json:"arguments"`
			}{params, args}}
		case *sdk.CompleteParams:
			if params.Context != nil {
				req = requestWithParams{req, &struct {
					*sdk.CompleteParams
					Arguments map[string]string `json:"arguments,omitempty"`
				}{params, params.Context.Arguments}}
			}
		}
		return next(ctx, method, req)
	}
}

func decodeProgress(raw json.RawMessage) *UpstreamProgress {
	var params struct {
		ProgressToken any      `json:"progressToken"`
		Progress      *float64 `json:"progress"`
		Total         *float64 `json:"total"`
		Message       string   `json:"message"`
	}
	if json.Unmarshal(raw, &params) != nil || params.Progress == nil {
		return nil
	}
	return &UpstreamProgress{params.ProgressToken, *params.Progress, params.Total, params.Message}
}
