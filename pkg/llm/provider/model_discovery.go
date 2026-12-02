package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// FetchModelListPage retrieves discovery metadata from the configured endpoint.
// Provider headers may contain credentials, so requests never follow redirects.
func FetchModelListPage(client *http.Client, req *http.Request, page any) error {
	discoveryClient := *client
	discoveryClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := discoveryClient.Do(req)
	if err != nil {
		return modelListRequestError{cause: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &UpstreamError{Status: resp.StatusCode, StatusText: http.StatusText(resp.StatusCode)}
	}
	const maxPageBytes = 4 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes+1))
	if err != nil {
		return modelListRequestError{cause: err}
	}
	if len(body) > maxPageBytes {
		return fmt.Errorf("model list response exceeds %d bytes", maxPageBytes)
	}
	if body := bytes.TrimSpace(body); len(body) == 0 || body[0] != '{' {
		return fmt.Errorf("model list response must be a JSON object")
	}
	if err := json.Unmarshal(body, page); err != nil {
		return fmt.Errorf("decode model list: %w", err)
	}
	return nil
}

// Transport errors may include URLs or Location values supplied by the upstream.
type modelListRequestError struct{ cause error }

func (e modelListRequestError) Error() string { return "model list request failed" }
func (e modelListRequestError) Unwrap() error { return e.cause }
