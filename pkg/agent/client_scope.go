package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/agent-guide/agent-gateway/internal/observability/usage"
)

// ClientScope binds data-plane sessions to trusted dispatcher dimensions.
// A session or request ID alone never confers access. Admin calls have no
// route dimension and retain operator inspection authority.
func ClientScope(ctx context.Context, a Agent) string {
	dims, _ := usage.DimensionsFromContext(ctx)
	if dims.RouteID == "" {
		return ""
	}
	raw, _ := json.Marshal([]any{dims.RouteID, dims.VirtualKeyID, a.ID, a.Runtime})
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}
