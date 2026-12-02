// Package jsonrpc defines the A2A v1.0 JSON-RPC wire constants and validation
// shared by the gateway-owned HTTP guards.
package jsonrpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

// InvalidSSEError identifies an SSE framing, size, or payload validation
// failure separately from source reads and destination writes.
type InvalidSSEError struct{ Err error }

func (e *InvalidSSEError) Error() string { return "invalid A2A SSE response: " + e.Err.Error() }
func (e *InvalidSSEError) Unwrap() error { return e.Err }

// IsInvalidSSE reports whether err represents invalid upstream SSE content.
func IsInvalidSSE(err error) bool {
	var target *InvalidSSEError
	return errors.As(err, &target)
}

// InvalidParamsError identifies a request whose JSON-RPC envelope is usable
// but whose A2A params cannot be inspected safely. Callers can still use the
// returned request metadata to preserve the id, method-specific response
// channel, notification semantics, and validation order.
type InvalidParamsError struct{ Err error }

func (e *InvalidParamsError) Error() string { return "invalid A2A params: " + e.Err.Error() }
func (e *InvalidParamsError) Unwrap() error { return e.Err }

func IsInvalidParams(err error) bool {
	var target *InvalidParamsError
	return errors.As(err, &target)
}

const (
	Version       = "2.0"
	A2AVersion    = string(a2a.Version)
	HeaderVersion = a2a.SvcParamVersion
	// Method constants are local because the SDK's constants are internal. Keep
	// these literals identical to the A2A v1.0 SDK wire method strings.
	MethodSendMessage          = "SendMessage"
	MethodSendStreamingMessage = "SendStreamingMessage"
	MethodGetTask              = "GetTask"
	MethodListTasks            = "ListTasks"
	MethodCancelTask           = "CancelTask"
	MethodSubscribeToTask      = "SubscribeToTask"
)

type RequestMeta struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	ID      json.RawMessage `json:"id"`
}

// InspectedRequest is the bounded, read-only view Path A needs before it
// forwards the original request bytes unchanged.
type InspectedRequest struct {
	RequestMeta
	Notification       bool
	Tenant             string
	TenantPresent      bool
	EmbeddedPushConfig bool
}

// InspectRequest validates one non-batch JSON-RPC request and extracts only
// the policy fields needed by the governed proxy. It deliberately does not
// return a typed A2A request: accepted bytes must not be re-marshaled.
func InspectRequest(body []byte) (InspectedRequest, error) {
	var raw struct {
		JSONRPC string          `json:"jsonrpc"`
		Method  string          `json:"method"`
		ID      json.RawMessage `json:"id"`
		Params  json.RawMessage `json:"params"`
	}
	if err := decodeOneObject(body, &raw); err != nil {
		return InspectedRequest{}, err
	}
	if raw.JSONRPC != Version || strings.TrimSpace(raw.Method) == "" {
		return InspectedRequest{}, fmt.Errorf("invalid JSON-RPC request envelope")
	}
	inspected := InspectedRequest{RequestMeta: RequestMeta{JSONRPC: raw.JSONRPC, Method: raw.Method, ID: raw.ID}}
	inspected.Notification = len(bytes.TrimSpace(raw.ID)) == 0
	if len(bytes.TrimSpace(raw.Params)) == 0 || bytes.Equal(bytes.TrimSpace(raw.Params), []byte("null")) {
		return inspected, nil
	}
	var params map[string]json.RawMessage
	if err := json.Unmarshal(raw.Params, &params); err != nil {
		return inspected, &InvalidParamsError{Err: fmt.Errorf("params must be an object")}
	}
	if tenant, ok := params["tenant"]; ok {
		inspected.TenantPresent = true
		if err := json.Unmarshal(tenant, &inspected.Tenant); err != nil {
			return inspected, &InvalidParamsError{Err: fmt.Errorf("tenant must be a string")}
		}
	}
	if raw.Method == MethodSendMessage || raw.Method == MethodSendStreamingMessage {
		if configuration, ok := params["configuration"]; ok && !bytes.Equal(bytes.TrimSpace(configuration), []byte("null")) {
			var cfg map[string]json.RawMessage
			if err := json.Unmarshal(configuration, &cfg); err != nil {
				return inspected, &InvalidParamsError{Err: fmt.Errorf("configuration must be an object")}
			}
			if push, ok := cfg["taskPushNotificationConfig"]; ok && !bytes.Equal(bytes.TrimSpace(push), []byte("null")) {
				inspected.EmbeddedPushConfig = true
			}
		}
	}
	return inspected, nil
}

func AllowedMethod(method string) bool {
	switch method {
	case MethodSendMessage, MethodSendStreamingMessage, MethodGetTask, MethodListTasks, MethodCancelTask, MethodSubscribeToTask:
		return true
	default:
		return false
	}
}

// ValidateTenant requires the request tenant to exactly match the selected
// interface tenant, including presence versus omission.
func ValidateTenant(req InspectedRequest, selected string) error {
	if selected == "" {
		if req.TenantPresent {
			return fmt.Errorf("tenant must be omitted")
		}
		return nil
	}
	if !req.TenantPresent || req.Tenant != selected {
		return fmt.Errorf("tenant does not match the selected interface")
	}
	return nil
}

// ValidateServiceVersion accepts A2A 1.0 from the header or any
// case-insensitive query-key spelling, rejecting duplicates and conflicts.
func ValidateServiceVersion(header http.Header, query url.Values) error {
	var values []string
	for _, value := range header.Values(HeaderVersion) {
		values = append(values, value)
	}
	for key, keyValues := range query {
		if strings.EqualFold(key, HeaderVersion) {
			values = append(values, keyValues...)
		}
	}
	if len(values) == 0 {
		return fmt.Errorf("A2A version is required")
	}
	for _, value := range values {
		if value != A2AVersion {
			return fmt.Errorf("unsupported or conflicting A2A version")
		}
	}
	return nil
}

// RemoveVersionQuery removes every case variant of A2A-Version while
// retaining the ordering of all other raw query fields.
func RemoveVersionQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	parts := strings.Split(rawQuery, "&")
	out := parts[:0]
	for _, part := range parts {
		key := part
		if index := strings.IndexByte(key, '='); index >= 0 {
			key = key[:index]
		}
		decoded, err := url.QueryUnescape(key)
		if err == nil && strings.EqualFold(decoded, HeaderVersion) {
			continue
		}
		out = append(out, part)
	}
	return strings.Join(out, "&")
}

func ParseRequestMeta(body []byte) (RequestMeta, error) {
	var meta RequestMeta
	if err := decodeOneObject(body, &meta); err != nil {
		return meta, fmt.Errorf("invalid JSON-RPC request: %w", err)
	}
	if meta.JSONRPC != Version || meta.Method == "" || len(meta.ID) == 0 || bytes.Equal(meta.ID, []byte("null")) {
		return meta, fmt.Errorf("invalid JSON-RPC request envelope")
	}
	return meta, nil
}

func ValidateResponse(body []byte, requestID json.RawMessage) error {
	_, err := ResponseResult(body, requestID)
	return err
}

// ResponseResult validates the envelope and returns the raw result. A
// JSON-RPC error response has no result and is decoded by the caller.
func ResponseResult(body []byte, requestID json.RawMessage) (json.RawMessage, error) {
	var envelope struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
	}
	if err := decodeOneObject(body, &envelope); err != nil {
		return nil, err
	}
	if envelope.JSONRPC != Version || !jsonEqual(envelope.ID, requestID) {
		return nil, fmt.Errorf("JSON-RPC version or response id mismatch")
	}
	hasResult := len(envelope.Result) != 0
	hasError := len(envelope.Error) != 0
	if hasResult == hasError {
		return nil, fmt.Errorf("JSON-RPC response must contain exactly one of result or error")
	}
	if hasError {
		var rpcError struct {
			Code    *int    `json:"code"`
			Message *string `json:"message"`
		}
		if err := decodeOneObject(envelope.Error, &rpcError); err != nil || rpcError.Code == nil || rpcError.Message == nil {
			return nil, fmt.Errorf("JSON-RPC error must contain an integer code and a string message")
		}
	}
	return envelope.Result, nil
}

func decodeOneObject(body []byte, out any) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("expected one JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("trailing JSON value")
		}
		return fmt.Errorf("trailing input: %w", err)
	}
	return nil
}

func jsonEqual(a, b json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(a), bytes.TrimSpace(b))
}

// CopyValidatedSSE copies complete SSE records without changing their bytes,
// while bounding each event and the aggregate stream. onEvent validates every
// non-heartbeat data payload before that record is written.
func CopyValidatedSSE(dst io.Writer, src io.Reader, maxEventBytes, maxStreamBytes int64, onEvent func([]byte) error) error {
	var event bytes.Buffer
	var total int64
	var lineContentBytes int64
	var endedEventBytes int64
	var pendingCR bool
	var pendingLimitCR bool
	firstEvent := true
	flush := func() error {
		if event.Len() == 0 {
			return nil
		}
		raw := append([]byte(nil), event.Bytes()...)
		event.Reset()
		content := raw
		if firstEvent {
			content = bytes.TrimPrefix(content, []byte("\xef\xbb\xbf"))
			firstEvent = false
		}
		data, hasFields := sseData(content)
		if len(data) == 0 && hasFields {
			return &InvalidSSEError{Err: fmt.Errorf("A2A SSE event has no data field")}
		}
		if len(data) > 0 && onEvent != nil {
			if err := onEvent(data); err != nil {
				return &InvalidSSEError{Err: err}
			}
		}
		_, err := dst.Write(raw)
		return err
	}
	checkByte := func(eventBytes int64) error {
		total++
		if total > maxStreamBytes {
			return &InvalidSSEError{Err: fmt.Errorf("A2A stream exceeds %d bytes", maxStreamBytes)}
		}
		if eventBytes > maxEventBytes {
			return &InvalidSSEError{Err: fmt.Errorf("A2A SSE event exceeds %d bytes", maxEventBytes)}
		}
		return nil
	}
	consumeByte := func(b byte) error {
		if pendingCR {
			pendingCR = false
			previousEventBytes := endedEventBytes
			endedEventBytes = 0
			if b == '\n' {
				if err := checkByte(previousEventBytes + int64(event.Len()) + 1); err != nil {
					return err
				}
				if previousEventBytes > 0 {
					// The CR already completed and released the event. Forward
					// its optional LF separately to preserve the original bytes.
					_, err := io.WriteString(dst, "\n")
					return err
				}
				return event.WriteByte(b)
			}
			if pendingLimitCR {
				pendingLimitCR = false
				if err := flush(); err != nil {
					return err
				}
			}
		}

		if err := checkByte(int64(event.Len()) + 1); err != nil {
			return err
		}
		_ = event.WriteByte(b)
		switch b {
		case '\r':
			pendingCR = true
			blankLine := lineContentBytes == 0
			lineContentBytes = 0
			if blankLine {
				// Only defer a completed CR-terminated record when a following
				// LF could make it exceed a byte limit.
				if int64(event.Len()) == maxEventBytes || total == maxStreamBytes {
					pendingLimitCR = true
					return nil
				}
				endedEventBytes = int64(event.Len())
				return flush()
			}
		case '\n':
			blankLine := lineContentBytes == 0
			lineContentBytes = 0
			if blankLine {
				return flush()
			}
		default:
			lineContentBytes++
		}
		return nil
	}

	buffer := make([]byte, 32<<10)
	for {
		n, err := src.Read(buffer)
		for _, b := range buffer[:n] {
			if consumeErr := consumeByte(b); consumeErr != nil {
				return consumeErr
			}
		}
		if err == io.EOF {
			if pendingLimitCR {
				// EOF confirms that the record's final CR stands alone.
				return flush()
			}
			if event.Len() != 0 {
				return &InvalidSSEError{Err: fmt.Errorf("A2A SSE record ended without a blank line: %w", io.ErrUnexpectedEOF)}
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func sseData(raw []byte) ([]byte, bool) {
	var data []string
	hasFields := false
	normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		hasFields = true
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	return []byte(strings.Join(data, "\n")), hasFields
}
