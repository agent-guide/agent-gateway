package gemini

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
)

func TestListModelsTransportErrorOmitsAPIKey(t *testing.T) {
	const key = "discovery-key-fixture&suffix"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models" || r.URL.Query().Has("key") || r.Header.Get("x-goog-api-key") != key {
			t.Error("unexpected Gemini model list request")
		}
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(upstream.Close)
	p := &Provider{ProviderConfig: provider.ProviderConfig{BaseURL: upstream.URL, APIKey: key}}
	_, err := p.ListModels(t.Context())
	if !errors.Is(err, io.EOF) {
		t.Fatalf("expected a transport EOF, got %v", err)
	}
	if strings.Contains(err.Error(), "discovery-key-fixture") {
		t.Fatal("transport error includes the API key")
	}
}

func TestListModelsDoesNotExposeUpstreamErrorBody(t *testing.T) {
	const key = "discovery-key-fixture"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, key, http.StatusUnauthorized)
	}))
	t.Cleanup(upstream.Close)
	p := &Provider{ProviderConfig: provider.ProviderConfig{BaseURL: upstream.URL, APIKey: key}}
	_, err := p.ListModels(t.Context())
	var upstreamErr *provider.UpstreamError
	if !errors.As(err, &upstreamErr) || upstreamErr.StatusCode() != http.StatusUnauthorized {
		t.Fatalf("expected an upstream 401, got %v", err)
	}
	if strings.Contains(err.Error(), key) {
		t.Fatal("upstream error includes the API key")
	}
}

func TestListModelsDoesNotForwardCredentialsOnRedirect(t *testing.T) {
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("Gemini model discovery followed the redirect")
	}))
	t.Cleanup(destination.Close)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusFound)
	}))
	t.Cleanup(upstream.Close)
	p := &Provider{ProviderConfig: provider.ProviderConfig{BaseURL: upstream.URL, APIKey: "discovery-key-fixture"}}
	_, err := p.ListModels(t.Context())
	var upstreamErr *provider.UpstreamError
	if !errors.As(err, &upstreamErr) || upstreamErr.StatusCode() != http.StatusFound {
		t.Fatalf("expected an upstream 302, got %v", err)
	}
}

func TestListModelsOmitsMalformedRedirectFromError(t *testing.T) {
	const key = "discovery-key-fixture"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/%zz/"+key)
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(upstream.Close)
	p := &Provider{ProviderConfig: provider.ProviderConfig{BaseURL: upstream.URL, APIKey: key}}
	_, err := p.ListModels(t.Context())
	if err == nil || strings.Contains(err.Error(), key) {
		t.Fatal("malformed redirect was not reported safely")
	}
}

func TestListModelsFollowsPageTokens(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models" || r.Header.Get("x-goog-api-key") != "test-key" {
			t.Error("invalid model discovery request")
		}
		switch r.URL.Query().Get("pageToken") {
		case "":
			fmt.Fprint(w, `{"models":[{"name":"models/first"}],"nextPageToken":"a+b/="}`)
		case "a+b/=":
			fmt.Fprint(w, `{"models":[{"name":"models/second","inputTokenLimit":1024}]}`)
		default:
			t.Error("unexpected model page token")
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	p := &Provider{ProviderConfig: provider.ProviderConfig{BaseURL: upstream.URL, APIKey: "test-key"}}
	models, err := p.ListModels(t.Context())
	if err != nil || len(models) != 2 || models[1].ID != "second" || models[1].Capabilities.ContextWindow != 1024 {
		t.Fatalf("model pages = %+v, %v", models, err)
	}
	if caps := models[1].Capabilities; !caps.Streaming || !caps.Tools || !caps.Vision {
		t.Fatalf("token metadata suppressed generation capabilities: %+v", caps)
	}
}

func TestListModelsRejectsMalformedPages(t *testing.T) {
	for _, body := range []string{
		`{"error":{"message":"temporarily unavailable"}}`,
		`{"models":null}`,
		`{"models":[{"displayName":"not an upstream model ID"}]}`,
	} {
		t.Run(body, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("pageToken") == "" {
					fmt.Fprint(w, `{"models":[{"name":"models/first"}],"nextPageToken":"second"}`)
					return
				}
				fmt.Fprint(w, body)
			}))
			t.Cleanup(upstream.Close)
			p := &Provider{ProviderConfig: provider.ProviderConfig{BaseURL: upstream.URL}}
			if models, err := p.ListModels(t.Context()); err == nil || models != nil {
				t.Fatalf("expected the malformed page to discard the entire result, got %v, %v", models, err)
			}
		})
	}
}

func TestListModelsReportsStreamingFromGenerationMethods(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"models":[
			{"name":"models/chat","inputTokenLimit":1024,"outputTokenLimit":512,
				"supportedGenerationMethods":["generateContent","countTokens"]},
			{"name":"models/embedding","supportedGenerationMethods":["embedContent"]},
			{"name":"models/unlisted-methods"}
		]}`)
	}))
	t.Cleanup(upstream.Close)
	p := &Provider{ProviderConfig: provider.ProviderConfig{BaseURL: upstream.URL}}
	models, err := p.ListModels(t.Context())
	if err != nil || len(models) != 3 {
		t.Fatalf("models = %+v, %v", models, err)
	}
	chat, embedding, unknown := models[0], models[1], models[2]
	if !chat.Capabilities.Streaming || !chat.Capabilities.Tools || !chat.Capabilities.Vision || chat.Capabilities.Embeddings || chat.Capabilities.ContextWindow != 1024 || chat.Capabilities.MaxOutputTokens != 512 || chat.CapabilitySource != provider.ModelCapabilityReported {
		t.Fatalf("chat capabilities = %+v (%s)", chat.Capabilities, chat.CapabilitySource)
	}
	if embedding.Capabilities.Streaming || embedding.Capabilities.Tools || embedding.Capabilities.Vision || !embedding.Capabilities.Embeddings || embedding.CapabilitySource != provider.ModelCapabilityReported {
		t.Fatalf("embedding capabilities = %+v (%s)", embedding.Capabilities, embedding.CapabilitySource)
	}
	if unknown.CapabilitySource != provider.ModelCapabilityDefault {
		t.Fatalf("missing metadata source = %s", unknown.CapabilitySource)
	}
}
