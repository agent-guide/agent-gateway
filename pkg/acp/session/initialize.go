package session

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	acpclient "github.com/agent-guide/agent-gateway/pkg/acp/client"
)

// initializeTimeout bounds writer setup and each session read, including
// the initialize handshake. It is a var so tests can shorten it.
var initializeTimeout = 30 * time.Second

// SessionCapabilities holds the optional features reported at ACP initialize.
type SessionCapabilities struct {
	List bool
	Load bool
}

// Preserve the underlying context, transport and protocol errors while
// distinguishing the initialize exchange from subsequent session operations.
type initializeError struct{ error }

func (e *initializeError) Unwrap() error { return e.error }

func initializeAgent(
	ctx context.Context,
	request func(context.Context, string, any) (json.RawMessage, error),
	params map[string]any,
	observe func(SessionCapabilities),
) (caps SessionCapabilities, err error) {
	defer func() {
		if err != nil {
			err = &initializeError{err}
		}
	}()
	raw, err := request(ctx, "initialize", params)
	if err != nil {
		return SessionCapabilities{}, fmt.Errorf("initialize: %w", err)
	}
	var result struct {
		ProtocolVersion   int `json:"protocolVersion"`
		AgentCapabilities struct {
			LoadSession bool `json:"loadSession"`
			Session     struct {
				List *struct{} `json:"list"`
			} `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return SessionCapabilities{}, fmt.Errorf("decode ACP initialize result: %w", err)
	}
	if result.ProtocolVersion != acpclient.ProtocolVersion {
		return SessionCapabilities{}, fmt.Errorf("ACP protocol version %d is unsupported; expected %d", result.ProtocolVersion, acpclient.ProtocolVersion)
	}
	caps = SessionCapabilities{List: result.AgentCapabilities.Session.List != nil, Load: result.AgentCapabilities.LoadSession}
	if observe != nil {
		observe(caps)
	}
	return caps, nil
}
