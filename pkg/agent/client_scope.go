package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
	"github.com/agent-guide/agent-gateway/pkg/acp"
)

type virtualKeyGeneration struct{}

// WithVirtualKeyGeneration distinguishes separately issued credentials
// under a reused management ID. Keep this digest private to session binding,
// outside attribution, event payloads and usage dimensions.
func WithVirtualKeyGeneration(ctx context.Context, digest [sha256.Size]byte) context.Context {
	return context.WithValue(ctx, virtualKeyGeneration{}, digest)
}

// ClientScope binds data-plane sessions to trusted dispatcher dimensions.
// A session or request ID alone never confers access. Admin calls have no
// route dimension and retain operator inspection authority.
func ClientScope(ctx context.Context, a Agent) string {
	dims, _ := usage.DimensionsFromContext(ctx)
	if dims.RouteID == "" {
		return ""
	}
	raw, _ := json.Marshal([]any{dims.RouteID, dims.VirtualKeyID, ctx.Value(virtualKeyGeneration{}), a.ID, a.Runtime})
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

// ACPClientScope preserves the client binding when a declared pool setting
// changes between inherited and explicit values with the same effect.
func ACPClientScope(ctx context.Context, a Agent, pool acp.PoolConfig) string {
	if a.Runtime.ACP != nil {
		cfg := a.Runtime.ACP.withPoolDefaults(pool)
		a.Runtime.ACP = &cfg
	}
	return ClientScope(ctx, a)
}
