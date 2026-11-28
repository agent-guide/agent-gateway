package admin

import (
	"errors"
	"net/http"

	"github.com/agent-guide/agent-gateway/internal/httpjson"
	"github.com/agent-guide/agent-gateway/pkg/acp/launcher"
	"github.com/agent-guide/agent-gateway/pkg/gateway"
	"go.uber.org/zap"
)

// ACPLauncherItem describes a registered launcher in the Admin inventory.
type ACPLauncherItem struct {
	ID string `json:"id"`
	launcher.Launcher
	IsCustom bool `json:"is_custom"`
}

func (h *Handler) handleListACPLaunchers(w http.ResponseWriter, r *http.Request) {
	items := []ACPLauncherItem{}
	if h.gateway != nil {
		for _, def := range h.gateway.ListACPLaunchers() {
			items = append(items, ACPLauncherItem{
				ID:       def.ID,
				Launcher: def.Launcher,
				IsCustom: !launcher.IsBuiltin(def.ID),
			})
		}
	}
	_ = httpjson.Write(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) handleSetACPLauncher(w http.ResponseWriter, r *http.Request) {
	if h.gateway == nil {
		_ = httpjson.Error(w, http.StatusServiceUnavailable, gateway.ErrACPLauncherUnavailable.Error())
		return
	}
	var def launcher.Definition
	if err := httpjson.Decode(r, &def); err != nil {
		_ = httpjson.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	action, err := h.gateway.SetACPLauncher(r.Context(), def)
	switch {
	case errors.Is(err, gateway.ErrInvalidACPLauncher):
		_ = httpjson.Error(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, gateway.ErrACPLauncherUnavailable):
		_ = httpjson.Error(w, http.StatusServiceUnavailable, err.Error())
	case err != nil:
		if h.logger != nil {
			h.logger.Error("set ACP launcher", zap.String("launcher_id", def.ID), zap.Error(err))
		}
		_ = httpjson.Error(w, http.StatusInternalServerError, "could not set ACP launcher")
	default:
		_ = httpjson.Write(w, http.StatusOK, map[string]string{"action": action})
	}
}
