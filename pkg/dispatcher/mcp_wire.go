package dispatcher

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/agent-guide/agent-gateway/internal/strictjson"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

// mcpRequest retains the original numeric values for tool arguments, request
// tracking and response IDs. The SDK codec normalizes JSON-RPC IDs to int64.
type mcpRequest struct {
	ID     any
	Method string
	Params any
}

func decodeMCPRequest(body []byte) (mcpRequest, int, error) {
	value, err := strictjson.Parse(body, MaxMCPRequestBodyBytes, 64)
	if err != nil {
		return mcpRequest{}, jsonrpc.CodeParseError, fmt.Errorf("decode json-rpc request: %w", err)
	}
	fields, ok := value.(map[string]any)
	if !ok {
		return mcpRequest{}, jsonrpc.CodeInvalidRequest, fmt.Errorf("json-rpc request must be an object")
	}
	for key := range fields {
		switch key {
		case "jsonrpc", "id", "method", "params", "result", "error":
		default:
			return mcpRequest{}, jsonrpc.CodeParseError, fmt.Errorf("unknown json-rpc field %q", key)
		}
	}

	req := mcpRequest{ID: fields["id"], Params: fields["params"]}
	if fields["jsonrpc"] == nil || fields["jsonrpc"] == "" {
		fields["jsonrpc"] = "2.0"
		body, err = json.Marshal(fields)
		if err != nil {
			return req, jsonrpc.CodeParseError, fmt.Errorf("encode json-rpc request: %w", err)
		}
	}
	if fields["jsonrpc"] != "2.0" {
		return req, jsonrpc.CodeInvalidRequest, fmt.Errorf("jsonrpc must be \"2.0\"")
	}
	if method, _ := fields["method"].(string); strings.TrimSpace(method) == "" {
		return req, jsonrpc.CodeInvalidRequest, fmt.Errorf("method is required")
	}
	decoded, err := jsonrpc.DecodeMessage(body)
	if err != nil {
		return req, jsonrpc.CodeInvalidRequest, fmt.Errorf("decode json-rpc request: %w", err)
	}
	req.Method = decoded.(*jsonrpc.Request).Method
	return req, 0, nil
}
