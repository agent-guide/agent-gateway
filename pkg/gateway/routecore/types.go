package routecore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type RouteKind string

const (
	RouteKindLLM RouteKind = "llm"
	RouteKindMCP RouteKind = "mcp"
	// RouteKindAgent is the unified Agent ingress route kind. It targets an
	// agent_id and stays runtime-neutral: the resolved Agent's runtime.type
	// selects the execution backend (docs/design/agents-control-plane.md).
	RouteKindAgent RouteKind = "agent"
)

type RouteProtocol string

const (
	RouteProtocolOpenAI    RouteProtocol = "openai"
	RouteProtocolAnthropic RouteProtocol = "anthropic"
	RouteProtocolCC        RouteProtocol = "cc"
	RouteProtocolMCP       RouteProtocol = "mcp"
	RouteProtocolAT        RouteProtocol = "at"
	RouteProtocolA2A       RouteProtocol = "a2a"
)

// NormalizeAgentRouteProtocol defaults Agent routes to Agent Turn Protocol.
func NormalizeAgentRouteProtocol(protocol RouteProtocol) RouteProtocol {
	protocol = RouteProtocol(strings.TrimSpace(string(protocol)))
	if protocol == "" {
		return RouteProtocolAT
	}
	return protocol
}

// ValidateAgentRouteProtocol checks the protocol after applying the route default.
func ValidateAgentRouteProtocol(routeID string, protocol RouteProtocol) error {
	switch NormalizeAgentRouteProtocol(protocol) {
	case RouteProtocolAT, RouteProtocolA2A:
		return nil
	default:
		return fmt.Errorf("route %q protocol must be %q or %q", routeID, RouteProtocolAT, RouteProtocolA2A)
	}
}

func (c RouteConfig) withNormalizedProtocol() RouteConfig {
	if c.Kind == RouteKindAgent {
		c.Protocol = NormalizeAgentRouteProtocol(c.Protocol)
	}
	return c
}

type RouteTargetPolicyKind string

const (
	RouteTargetPolicyKindModels    RouteTargetPolicyKind = "models"
	RouteTargetPolicyKindConnector RouteTargetPolicyKind = "connector"
	RouteTargetPolicyKindAgent     RouteTargetPolicyKind = "agent"
)

type RouteConfig struct {
	ID           string           `json:"id"`
	Kind         RouteKind        `json:"kind"`
	Protocol     RouteProtocol    `json:"protocol"`
	Description  string           `json:"description,omitempty"`
	Disabled     bool             `json:"disabled"`
	AuthPolicy   RouteAuthPolicy  `json:"auth_policy"`
	MatchPolicy  RouteMatchPolicy `json:"match_policy"`
	TargetPolicy json.RawMessage  `json:"target_policy"`
	CreatedAt    time.Time        `json:"created_at"`
	UpdatedAt    time.Time        `json:"updated_at"`
}

// Fingerprint identifies all persisted fields, including target changes whose
// timestamps collide in custom stores. Hash the whole value because callers may
// mutate a detached config without updating its timestamp.
func (c RouteConfig) Fingerprint() string {
	data, _ := json.Marshal(c)
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

// RouteMatchPolicy contains transport-facing match fields.
type RouteMatchPolicy struct {
	Host       string   `json:"host,omitempty"`
	PathPrefix string   `json:"path_prefix,omitempty"`
	Methods    []string `json:"methods,omitempty"`
}

type RouteAuthPolicy struct {
	RequireVirtualKey bool `json:"require_virtual_key"`
}
