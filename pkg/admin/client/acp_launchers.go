package client

import (
	"context"
	"net/http"

	"github.com/agent-guide/agent-gateway/pkg/acp/launcher"
	"github.com/agent-guide/agent-gateway/pkg/admin"
)

func (c *Client) ListACPLaunchers(ctx context.Context) ([]admin.ACPLauncherItem, error) {
	var out itemsResponse[admin.ACPLauncherItem]
	err := c.do(ctx, http.MethodGet, "/admin/acp/launchers", nil, &out, true, http.StatusOK)
	return out.Items, err
}

func (c *Client) SetACPLauncher(ctx context.Context, def launcher.Definition) (string, error) {
	var out struct {
		Action string `json:"action"`
	}
	err := c.do(ctx, http.MethodPost, "/admin/acp/launchers", def, &out, true, http.StatusOK)
	return out.Action, err
}
