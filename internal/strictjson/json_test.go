package strictjson

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStrictJSON(t *testing.T) {
	for _, raw := range []string{`{"x":1,"x":2}`, `{} []`, `"\ud800"`, `"\udc00"`, string([]byte{'"', 0xff, '"'}), strings.Repeat("[", 65) + strings.Repeat("]", 65)} {
		if _, err := Parse([]byte(raw), 1<<20, 64); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	v, err := Parse([]byte(`{"n":9007199254740993,"unicode":"\ud83d\ude00"}`), 1<<20, 64)
	if err != nil {
		t.Fatal(err)
	}
	if v.(map[string]any)["n"] != json.Number("9007199254740993") {
		t.Fatal("number rounded")
	}
}

func TestDecodeStructChecksFoldedNamesOnlyForClosedSchemas(t *testing.T) {
	raw := []byte(`[{"key":"a","\u212Aey":"b"}]`)
	var fields []struct{ Key string }
	if err := DecodeStruct(raw, &fields, 1024, 5); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate field error, got %v", err)
	}
	var entries []map[string]string
	if err := Decode(raw, &entries, 1024, 5); err != nil || len(entries[0]) != 2 {
		t.Fatalf("case-sensitive keys: %v, %v", entries, err)
	}
}
