package dispatcher

import (
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

func TestMCPRequestEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		id   string
		code int
	}{
		{"large ID and omitted version", `{"method":"ping","id":9007199254740993}`, `9007199254740993`, 0},
		{"invalid ID", `{"jsonrpc":"2.0","method":"ping","id":true}`, `null`, jsonrpc.CodeInvalidRequest},
		{"unexpected result", `{"jsonrpc":"2.0","method":"ping","id":"test","result":null}`, `"test"`, jsonrpc.CodeInvalidRequest},
		{"unexpected error", `{"jsonrpc":"2.0","method":"ping","id":"test","error":{"code":-1,"message":"test"}}`, `"test"`, jsonrpc.CodeInvalidRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg, code, err := decodeMCPRequest([]byte(tc.body))
			id, marshalErr := json.Marshal(msg.ID)
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			if (err != nil) != (tc.code != 0) || code != tc.code || string(id) != tc.id {
				t.Fatalf("id = %s, code = %d, err = %v, want id %s and code %d", id, code, err, tc.id, tc.code)
			}
		})
	}
}
