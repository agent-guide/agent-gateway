package configrepair

import (
	"encoding/json"
	"testing"
)

func TestStaticRepairPreservesProviderNumbers(t *testing.T) {
	const options = `{"count":9007199254740993,"fraction":0.123456789012345678901,"values":[2.00,1e03]}`
	for _, tc := range []struct {
		name  string
		caddy bool
		input string
	}{
		{"bundle", false, "apiVersion: gateway.agw/v1alpha1\nkind: GatewayBundle\nproviders:\n  - id: p\n    options: " + options + "\n"},
		{"caddy", true, `{"other":1e400,"apps":{"agent_gateway":{"providers":{"p":{"options":` + options + `}}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := DecodeStatic([]byte(tc.input), tc.caddy)
			if err != nil {
				t.Fatal(err)
			}
			records, err := doc.Records()
			if err != nil {
				t.Fatal(err)
			}
			data, err := doc.Encode(records)
			if err != nil {
				t.Fatal(err)
			}
			if tc.caddy {
				var root struct{ Other json.RawMessage }
				if err := json.Unmarshal(data, &root); err != nil || string(root.Other) != "1e400" {
					t.Fatalf("unrelated Caddy number changed to %s, err=%v", root.Other, err)
				}
			}
			reloaded, err := DecodeStatic(data, tc.caddy)
			if err != nil {
				t.Fatal(err)
			}
			records, err = reloaded.Records()
			if err != nil || len(records) != 1 {
				t.Fatalf("got %d records after repair, err=%v", len(records), err)
			}
			var provider struct{ Options json.RawMessage }
			if err := json.Unmarshal(records[0].Data, &provider); err != nil {
				t.Fatal(err)
			}
			if string(provider.Options) != options {
				t.Fatalf("repair changed numeric options to %s", provider.Options)
			}
		})
	}
}
