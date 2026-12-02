package jsonrpc

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestValidateResponse(t *testing.T) {
	id := json.RawMessage("\"request-1\"")
	if err := ValidateResponse([]byte("{\"jsonrpc\":\"2.0\",\"id\":\"request-1\",\"result\":{\"ok\":true}}"), id); err != nil {
		t.Fatalf("valid response rejected: %v", err)
	}
	if err := ValidateResponse([]byte(`{"jsonrpc":"2.0","id":"request-1","error":{"code":-32602,"message":"Invalid params","data":{"argument":"name"}}}`), id); err != nil {
		t.Fatalf("valid error response rejected: %v", err)
	}
	for _, body := range []string{
		"[]",
		"{\"jsonrpc\":\"2.0\",\"id\":\"other\",\"result\":{}}",
		"{\"jsonrpc\":\"2.0\",\"id\":\"request-1\"}",
		"{\"jsonrpc\":\"2.0\",\"id\":\"request-1\",\"result\":{},\"error\":{}}",
		"{\"jsonrpc\":\"2.0\",\"id\":\"request-1\",\"result\":{}} {}",
		`{"jsonrpc":"2.0","id":"request-1","error":null}`,
		`{"jsonrpc":"2.0","id":"request-1","error":"failed"}`,
		`{"jsonrpc":"2.0","id":"request-1","error":{}}`,
		`{"jsonrpc":"2.0","id":"request-1","error":{"code":0.5,"message":"failed"}}`,
		`{"jsonrpc":"2.0","id":"request-1","error":{"code":-32602,"message":null}}`,
	} {
		if err := ValidateResponse([]byte(body), id); err == nil {
			t.Fatalf("invalid response accepted: %s", body)
		}
	}
}

func TestInspectRequestPolicyFields(t *testing.T) {
	body := []byte(`{"jsonrpc":"2.0","id":"r1","method":"SendMessage","params":{"tenant":"tenant-a","configuration":{"taskPushNotificationConfig":{"url":"https://callback"}}}}`)
	got, err := InspectRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	if got.Notification || got.Tenant != "tenant-a" || !got.TenantPresent || !got.EmbeddedPushConfig || !AllowedMethod(got.Method) {
		t.Fatalf("inspection = %#v", got)
	}
	if err := ValidateTenant(got, "tenant-a"); err != nil {
		t.Fatal(err)
	}
	if err := ValidateTenant(got, "other"); err == nil {
		t.Fatal("tenant mismatch accepted")
	}
}

func TestInspectRequestInvalidParamsPreservesEnvelope(t *testing.T) {
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":7,"method":"SendStreamingMessage","params":[]}`,
		`{"jsonrpc":"2.0","id":7,"method":"SendStreamingMessage","params":{"tenant":5}}`,
		`{"jsonrpc":"2.0","id":7,"method":"SendStreamingMessage","params":{"configuration":[]}}`,
	} {
		got, err := InspectRequest([]byte(body))
		if !IsInvalidParams(err) {
			t.Fatalf("InspectRequest(%s) error = %v, want InvalidParamsError", body, err)
		}
		if got.Method != MethodSendStreamingMessage || string(got.ID) != "7" || got.Notification {
			t.Fatalf("InspectRequest(%s) metadata = %#v", body, got)
		}
	}
}

func TestServiceVersionAndQueryRemoval(t *testing.T) {
	header := http.Header{}
	query := url.Values{"a2a-version": {"1.0"}, "A2A-Extensions": {"urn:x"}}
	if err := ValidateServiceVersion(header, query); err != nil {
		t.Fatal(err)
	}
	header.Set(HeaderVersion, "0.3")
	if err := ValidateServiceVersion(header, query); err == nil {
		t.Fatal("conflicting version accepted")
	}
	if got := RemoveVersionQuery("x=1&a2a-version=1.0&A2A-Extensions=urn%3Ax"); got != "x=1&A2A-Extensions=urn%3Ax" {
		t.Fatalf("RemoveVersionQuery() = %q", got)
	}
}

func TestCopyValidatedSSEPreservesBytes(t *testing.T) {
	raw := []byte(": heartbeat\n\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n")
	var out bytes.Buffer
	if err := CopyValidatedSSE(&out, bytes.NewReader(raw), 1<<20, 1<<20, func(data []byte) error {
		return ValidateResponse(data, json.RawMessage("1"))
	}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), raw) {
		t.Fatalf("copied bytes = %q", out.Bytes())
	}
}

func TestCopyValidatedSSESupportsAllLineEndings(t *testing.T) {
	for _, tc := range []struct {
		name       string
		lineEnding string
		oneByte    bool
	}{
		{name: "LF", lineEnding: "\n"},
		{name: "CR", lineEnding: "\r"},
		{name: "CRLF across reads", lineEnding: "\r\n", oneByte: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eol := tc.lineEnding
			raw := []byte(": heartbeat" + eol + eol +
				`data: {"jsonrpc":"2.0","id":1,"result":{"sequence":1}}` + eol + eol +
				`data: {"jsonrpc":"2.0","id":1,"result":{"sequence":2}}` + eol + eol)
			var src io.Reader = bytes.NewReader(raw)
			if tc.oneByte {
				src = iotest.OneByteReader(src)
			}

			var out bytes.Buffer
			validated := 0
			if err := CopyValidatedSSE(&out, src, 1<<20, 1<<20, func(data []byte) error {
				validated++
				return ValidateResponse(data, json.RawMessage("1"))
			}); err != nil {
				t.Fatal(err)
			}
			if validated != 2 {
				t.Fatalf("validated events = %d, want 2", validated)
			}
			if !bytes.Equal(out.Bytes(), raw) {
				t.Fatalf("copied bytes = %q, want %q", out.Bytes(), raw)
			}
		})
	}
}

func TestCopyValidatedSSEFlushesCROnlyEventWhileStreamStaysOpen(t *testing.T) {
	input, upstream := io.Pipe()
	output, downstream := io.Pipe()
	t.Cleanup(func() { upstream.Close(); output.Close() })
	finished := make(chan error, 1)
	go func() {
		err := CopyValidatedSSE(downstream, input, 1024, 4096, func(data []byte) error {
			return ValidateResponse(data, json.RawMessage("1"))
		})
		_ = downstream.CloseWithError(err)
		finished <- err
	}()
	// Leave the upstream open after the complete event. The next event or
	// heartbeat may depend on the downstream client seeing this one.
	raw := "\xef\xbb\xbf" + `data: {"jsonrpc":"2.0","id":1,"result":{}}` + "\r\r"
	go func() { _, _ = io.WriteString(upstream, raw) }()
	forwarded := make(chan string, 1)
	go func() {
		data := make([]byte, len(raw))
		n, _ := io.ReadFull(output, data)
		forwarded <- string(data[:n])
	}()
	select {
	case got := <-forwarded:
		if got != raw {
			t.Fatalf("relayed %q, want %q", got, raw)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("event remained buffered while the upstream was idle")
	}
	if err := upstream.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}

func TestCopyValidatedSSEChecksCRLFBeforeForwardingAtLimit(t *testing.T) {
	const event = `data: {"jsonrpc":"2.0","id":1,"result":{}}` + "\r\n\r"
	for _, limit := range []string{"event", "stream"} {
		t.Run(limit, func(t *testing.T) {
			maxEvent, maxStream := int64(len(event)), int64(1024)
			if limit == "stream" {
				maxEvent, maxStream = maxStream, maxEvent
			}
			for _, suffix := range []string{"\n", ""} {
				var out bytes.Buffer
				src := iotest.OneByteReader(strings.NewReader(event + suffix))
				err := CopyValidatedSSE(&out, src, maxEvent, maxStream, nil)
				if suffix == "\n" {
					if err == nil || out.Len() != 0 {
						t.Fatalf("oversize event relayed %q, error = %v", out.String(), err)
					}
				} else if err != nil || out.String() != event {
					t.Fatalf("exact-size event relayed %q, error = %v", out.String(), err)
				}
			}
		})
	}
}

func TestCopyValidatedSSEDoesNotSplitBufferAlignedLine(t *testing.T) {
	const readerBufferSize = 32 << 10
	firstLine := "data: " + strings.Repeat(" ", readerBufferSize-len("data: "))
	raw := []byte(firstLine + "\n" + `data: {"jsonrpc":"2.0","id":1,"result":{}}` + "\n\n")
	var out bytes.Buffer
	if err := CopyValidatedSSE(&out, bytes.NewReader(raw), 1<<20, 1<<20, func(data []byte) error {
		return ValidateResponse(data, json.RawMessage("1"))
	}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), raw) {
		t.Fatalf("copied %d bytes, want %d", out.Len(), len(raw))
	}
}

func TestCopyValidatedSSERejectsUnterminatedRecord(t *testing.T) {
	const data = `data: {"jsonrpc":"2.0","id":1,"result":{}}`
	const complete = data + "\n\n"
	for _, ending := range []string{"", "\n", "\r", "\r\n"} {
		var out bytes.Buffer
		validated := 0
		err := CopyValidatedSSE(&out, strings.NewReader(complete+data+ending), 1024, 4096, func([]byte) error {
			validated++
			return nil
		})
		if !IsInvalidSSE(err) || out.String() != complete || validated != 1 {
			t.Errorf("ending %q: relayed %q, validated %d events, error = %v", ending, out.String(), validated, err)
		}
	}
}

func TestParseRequestMetaRequiresObjectAndID(t *testing.T) {
	meta, err := ParseRequestMeta([]byte("{\"jsonrpc\":\"2.0\",\"method\":\"SendMessage\",\"id\":7}"))
	if err != nil || meta.Method != MethodSendMessage {
		t.Fatalf("ParseRequestMeta() = %#v, %v", meta, err)
	}
	if _, err := ParseRequestMeta([]byte("{\"jsonrpc\":\"2.0\",\"method\":\"SendMessage\"}")); err == nil {
		t.Fatal("notification accepted")
	}
}
