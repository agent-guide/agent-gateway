package anthropicbase

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
)

func TestListModelsKeepsCredentialsAtConfiguredEndpoint(t *testing.T) {
	const key = "discovery-key-fixture"
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("model discovery followed a redirect")
	}))
	t.Cleanup(destination.Close)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != key {
			t.Error("model discovery omitted the configured key")
		}
		w.Header().Set("Location", destination.URL)
		http.Error(w, key, http.StatusFound)
	}))
	t.Cleanup(upstream.Close)
	_, err := ListModels(t.Context(), upstream.Client(), upstream.URL, func(r *http.Request) error {
		r.Header.Set("x-api-key", key)
		return nil
	}, provider.ModelCapabilities{})
	var upstreamErr *provider.UpstreamError
	if !errors.As(err, &upstreamErr) || upstreamErr.StatusCode() != http.StatusFound || strings.Contains(err.Error(), key) {
		t.Fatalf("expected a sanitized redirect error, got %v", err)
	}
}

func TestListModelsFollowsPages(t *testing.T) {
	for _, repeat := range []bool{false, true} {
		t.Run(fmt.Sprintf("repeat=%t", repeat), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/models" || r.Header.Get("x-api-key") != "test-key" {
					t.Error("invalid model discovery request")
				}
				switch r.URL.Query().Get("after_id") {
				case "":
					fmt.Fprint(w, `{"data":[{"id":"first"}],"has_more":true,"last_id":"first"}`)
				case "first":
					if repeat {
						fmt.Fprint(w, `{"data":[{"id":"second"}],"has_more":true,"last_id":"first"}`)
					} else {
						fmt.Fprint(w, `{"data":[{"id":"second"}],"has_more":false,"last_id":"second"}`)
					}
				default:
					t.Error("unexpected page cursor")
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			models, err := ListModels(t.Context(), server.Client(), server.URL, func(r *http.Request) error {
				r.Header.Set("x-api-key", "test-key")
				return nil
			}, provider.ModelCapabilities{Streaming: true})
			if repeat {
				if err == nil || !strings.Contains(err.Error(), "repeated") || models != nil {
					t.Fatalf("repeated cursor = %v, %v", models, err)
				}
				return
			}
			if err != nil || len(models) != 2 || models[1].ID != "second" || !models[1].Capabilities.Streaming {
				t.Fatalf("model pages = %+v, %v", models, err)
			}
		})
	}
}

func TestListModelsRejectsMalformedFinalPage(t *testing.T) {
	for name, response := range map[string]string{
		"missing data array": `{"error":{"message":"unavailable"}}`,
		"missing model ID":   `{"data":[{"display_name":"A display name"}]}`,
		"null entry":         `{"data":[null]}`,
	} {
		t.Run(name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("after_id") == "" {
					fmt.Fprint(w, `{"data":[{"id":"first"}],"has_more":true,"last_id":"first"}`)
					return
				}
				fmt.Fprint(w, response)
			}))
			t.Cleanup(upstream.Close)
			models, err := ListModels(t.Context(), upstream.Client(), upstream.URL, func(*http.Request) error { return nil }, provider.ModelCapabilities{})
			if err == nil || models != nil {
				t.Fatalf("malformed final page returned partial results %v, %v", models, err)
			}
		})
	}
}
