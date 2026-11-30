package a2a

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRequiresAdmission(t *testing.T) {
	for _, tc := range []struct {
		method string
		path   string
		want   bool
	}{
		{http.MethodPost, "/", true},
		{http.MethodGet, "/", false},
		{http.MethodGet, "/.well-known/agent-card.json", false},
		{http.MethodPost, "/.well-known/agent-card.json", false},
		{http.MethodPost, "/extra", false},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			if got := RequiresAdmission(tc.method, tc.path); got != tc.want {
				t.Fatalf("RequiresAdmission = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestServeRejectsInvalidEndpoint(t *testing.T) {
	for _, tc := range []struct {
		method string
		path   string
		status int
		allow  string
	}{
		{http.MethodGet, "/", http.StatusMethodNotAllowed, http.MethodPost},
		{http.MethodPost, "/.well-known/agent-card.json", http.StatusMethodNotAllowed, http.MethodGet},
		{http.MethodPost, "/extra", http.StatusNotFound, ""},
		{http.MethodGet, "/.well-known/agent-card.json/", http.StatusNotFound, ""},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			rec := httptest.NewRecorder()
			if err := Serve(rec, req, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			if rec.Code != tc.status || rec.Header().Get("Allow") != tc.allow {
				t.Fatalf("status/Allow = %d/%q, want %d/%q", rec.Code, rec.Header().Get("Allow"), tc.status, tc.allow)
			}
		})
	}
}
