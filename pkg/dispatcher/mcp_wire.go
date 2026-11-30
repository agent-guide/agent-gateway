package dispatcher

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/agent-guide/agent-gateway/internal/strictjson"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

// mcpRequest retains the original numeric values for tool arguments, request
// tracking and response IDs.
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
	req := mcpRequest{Params: fields["params"]}
	switch id := fields["id"].(type) {
	case nil:
	case string, json.Number:
		req.ID = id
	default:
		return req, jsonrpc.CodeInvalidRequest, fmt.Errorf("id must be a string or number")
	}
	if version := fields["jsonrpc"]; version != nil && version != "" && version != "2.0" {
		return req, jsonrpc.CodeInvalidRequest, fmt.Errorf("jsonrpc must be \"2.0\"")
	}
	req.Method, _ = fields["method"].(string)
	if strings.TrimSpace(req.Method) == "" {
		return req, jsonrpc.CodeInvalidRequest, fmt.Errorf("method is required")
	}
	for key := range fields {
		switch key {
		case "jsonrpc", "id", "method", "params":
		case "result", "error":
			return req, jsonrpc.CodeInvalidRequest, fmt.Errorf("json-rpc request must not contain %q", key)
		default:
			return mcpRequest{}, jsonrpc.CodeParseError, fmt.Errorf("unknown json-rpc field %q", key)
		}
	}
	return req, 0, nil
}
