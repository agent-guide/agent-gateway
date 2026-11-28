package gateway

import (
	"strings"
	"testing"
)

func TestLoadACPLaunchersRejectsMismatchedStorageID(t *testing.T) {
	_, backend, creator := controlPlaneGateway(t)
	if err := creator.Database().Exec(
		`INSERT INTO acp_launchers (id, config) VALUES (?, ?)`,
		"storage-id", `{"id":"launcher-id","command":"custom-acp"}`,
	).Error; err != nil {
		t.Fatal(err)
	}
	_, err := loadACPLaunchers(t.Context(), backend)
	if err == nil || !strings.Contains(err.Error(), "launcher-id") ||
		!strings.Contains(err.Error(), "repair-architecture-config") {
		t.Fatalf("expected launcher identity error with offline repair guidance, got %v", err)
	}
}
