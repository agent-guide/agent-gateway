package httpapi

import "testing"

func TestCompileEmptyBodyMapping(t *testing.T) {
	cfg := Config{BaseURL: "https://example.com", Tools: []Tool{{
		Name: "lookup", Description: "Look up orders",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Request:     Request{Method: "GET", Path: "/orders", Body: map[string]Binding{}},
	}}}
	if _, err := Compile(cfg); err == nil {
		t.Fatal("GET accepted an explicit empty body mapping")
	}
	cfg.Tools[0].Request.Method = "POST"
	if _, err := Compile(cfg); err != nil {
		t.Fatalf("POST rejected an empty body mapping: %v", err)
	}
	cfg.Tools[0].Request.Method = "GET"
	cfg.Tools[0].Request.Body = nil
	if _, err := Compile(cfg); err != nil {
		t.Fatalf("GET rejected an omitted body mapping: %v", err)
	}
}
