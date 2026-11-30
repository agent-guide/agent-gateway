package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func upstreamHTTPClient(client *http.Client, cfg Config, lifetime context.Context, progress *progressReceivers) (*http.Client, *upstreamHTTPTransport) {
	copy := *client
	transport := &upstreamHTTPTransport{base: client.Transport, lifetime: lifetime, progress: progress}
	origin, _ := url.Parse(cfg.URL) // Connector validation has admitted the configured URL.
	transport.origin = origin
	if auth := cfg.AuthConfig; auth != nil {
		switch auth.Type {
		case "", "api_key", "bearer", "oauth2":
			if auth.APIKey != "" {
				transport.authorization = "Bearer " + auth.APIKey
			}
		case "basic":
			r := &http.Request{Header: make(http.Header)}
			r.SetBasicAuth(auth.Username, auth.Password)
			transport.authorization = r.Header.Get("Authorization")
		}
	}
	if cfg.Transport == TransportSSE {
		postURL := cfg.PostURL
		if postURL == "" {
			postURL = deriveSSEPostURL(cfg.URL)
		}
		transport.postURL, _ = url.Parse(postURL)
	}
	copy.Transport = transport
	return &copy, transport
}

type upstreamHTTPTransport struct {
	base           http.RoundTripper
	origin         *url.URL
	postURL        *url.URL
	authorization  string
	lifetime       context.Context
	progress       *progressReceivers
	legacyProtocol atomic.Pointer[string]
}

type toolSessionRejectionKey struct{}

func (t *upstreamHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	var release func()
	if req.Method == http.MethodPost {
		// The SDK may send cancellation notifications after an operation's
		// own context ends. Bound those requests by the connector lifetime.
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		stop := context.AfterFunc(t.lifetime, cancel)
		release = func() { stop(); cancel() }
	}
	req = req.Clone(ctx)
	// Only the origins explicitly selected by the connector receive its
	// credentials. Redirects and all SSE POSTs still use the egress transport.
	if t.authorization != "" && (sameOrigin(req.URL, t.origin) || sameOrigin(req.URL, t.postURL)) {
		req.Header.Set("Authorization", t.authorization)
	}
	if version := t.legacyProtocol.Load(); version != nil && req.Method == http.MethodPost {
		req.Header.Set("MCP-Protocol-Version", *version)
	}
	method := req.Header.Get("Mcp-Method")
	discover := req.Method == http.MethodPost && method == "server/discover"
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		if release != nil {
			release()
		}
		return nil, err
	}
	if release != nil {
		resp.Body = &scopedResponseBody{ReadCloser: resp.Body, release: release}
	}
	if t.postURL == nil && req.Method == http.MethodPost && resp.StatusCode == http.StatusNotFound && req.Header.Get("Mcp-Session-Id") != "" {
		// The SDK shares terminal session errors with unrelated calls. Only the
		// tool attempt whose own HTTP request got this response may replay.
		if rejected, ok := ctx.Value(toolSessionRejectionKey{}).(*atomic.Bool); ok && (method == "" || method == "tools/call") {
			rejected.Store(true)
		}
		// The SDK decodes JSON-RPC errors before checking for a missing
		// session. A 404 on a session-bound HTTP request takes precedence.
		resp.Body.Close()
		resp.Body = http.NoBody
		resp.ContentLength = 0
		resp.Header.Del("Content-Length")
	}
	if discover && (resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent) {
		// Legacy peers sometimes treat unrecognized calls like notifications.
		// A non-2xx response lets the SDK fall back to initialize on the same
		// transport rather than aborting the JSON-RPC connection.
		resp.StatusCode = http.StatusBadRequest
		resp.Status = "400 Bad Request"
	}
	if resp.StatusCode == http.StatusOK && t.postURL == nil {
		mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if mediaType == "text/event-stream" && t.progress != nil {
			resp.Body = &upstreamSSEBody{ReadCloser: resp.Body, reader: bufio.NewReader(resp.Body), progress: t.progress}
		} else if req.Method == http.MethodPost && mediaType != "application/json" && mediaType != "text/event-stream" {
			// The original gateway accepted JSON from old servers even when
			// they omitted Content-Type or used text/plain.
			resp.Header.Set("Content-Type", "application/json")
		}
	}
	if t.postURL != nil && req.Method == http.MethodGet && resp.StatusCode == http.StatusOK {
		// The SDK expects an endpoint event. Existing connectors choose a
		// configured or derived POST URL, including servers that omit it.
		resp.Body = &upstreamSSEBody{
			ReadCloser: resp.Body,
			reader:     bufio.NewReader(resp.Body),
			pending:    []byte("event: endpoint\ndata: " + t.postURL.String() + "\n\n"),
			legacy:     true,
		}
	}
	return resp, nil
}

type scopedResponseBody struct {
	io.ReadCloser
	release func()
}

func (b *scopedResponseBody) Close() error {
	b.release()
	return b.ReadCloser.Close()
}

func sameOrigin(a, b *url.URL) bool {
	return a != nil && b != nil && strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

// upstreamSSEBody preserves Streamable HTTP frames for the SDK and observes
// progress before handing over any later result frame. The SDK's asynchronous
// notification callback can run after a result has removed its listener.
// For legacy SSE, it supplies the configured endpoint and filters control frames.
type upstreamSSEBody struct {
	io.ReadCloser
	reader   *bufio.Reader
	pending  []byte
	legacy   bool
	progress *progressReceivers
}

func (b *upstreamSSEBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(b.pending) == 0 {
		var frame bytes.Buffer
		var endpoint, hasData, continued bool
		for {
			line, err := b.reader.ReadSlice('\n')
			if frame.Len()+len(line) > sdk.DefaultMaxEventSize {
				return 0, fmt.Errorf("MCP SSE event exceeds %d bytes", sdk.DefaultMaxEventSize)
			}
			frame.Write(line)
			if !continued {
				key, value, _ := bytes.Cut(line, []byte{':'})
				switch string(key) {
				case "event":
					endpoint = bytes.Equal(bytes.TrimSpace(value), []byte("endpoint"))
				case "data":
					hasData = true
				}
			}
			if err == bufio.ErrBufferFull {
				continued = true
				continue
			}
			if err != nil && (err != io.EOF || frame.Len() == 0) {
				return 0, err
			}
			if err == io.EOF || !continued && len(bytes.TrimRight(line, "\r\n")) == 0 {
				break
			}
			continued = false
		}
		if b.progress != nil && hasData {
			b.observeProgress(frame.Bytes())
		}
		if !b.legacy || hasData && !endpoint {
			b.pending = frame.Bytes()
		}
	}
	n := copy(p, b.pending)
	b.pending = b.pending[n:]
	return n, nil
}

func (b *upstreamSSEBody) observeProgress(frame []byte) {
	var payload bytes.Buffer
	for line := range bytes.SplitSeq(frame, []byte{'\n'}) {
		key, value, found := bytes.Cut(line, []byte{':'})
		if found && bytes.Equal(key, []byte("data")) {
			payload.Write(bytes.TrimSpace(value))
			payload.WriteByte('\n')
		}
	}
	var message struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(payload.Bytes(), &message); err != nil || message.Version != "2.0" ||
		message.Method != "notifications/progress" || len(message.ID) != 0 && !bytes.Equal(message.ID, []byte("null")) {
		return
	}
	if notification := decodeProgress(message.Params); notification != nil {
		b.progress.notify(*notification, false)
	}
}
