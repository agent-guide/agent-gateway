package sqlite

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/agent-guide/agent-gateway/internal/strictjson"
	"gorm.io/gorm"
)

// Migrate before returning the routes store so its codec only sees current
// protocol values. Work on raw rows to leave damaged config available to repair.
func migrateAgentRouteProtocols(db *gorm.DB) error {
	err := db.Transaction(func(tx *gorm.DB) error {
		rows, err := tx.Raw(`SELECT id, config FROM routes WHERE id IS NOT NULL`).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		var updates []struct{ id, config string }
		for rows.Next() {
			var id string
			var raw []byte
			if err := rows.Scan(&id, &raw); err != nil {
				return err
			}
			if config, ok := upgradeAgentRouteProtocol(raw); ok {
				updates = append(updates, struct{ id, config string }{id, config})
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, update := range updates {
			result := tx.Exec(`UPDATE routes SET config = ? WHERE id = ?`, update.config, update.id)
			if result.Error != nil {
				return fmt.Errorf("route %q: %w", update.id, result.Error)
			}
			if result.RowsAffected != 1 {
				return fmt.Errorf("route %q was not updated", update.id)
			}
		}
		for _, update := range updates {
			var stored string
			if err := tx.Raw(`SELECT config FROM routes WHERE id = ?`, update.id).Row().Scan(&stored); err != nil {
				return fmt.Errorf("read migrated route %q: %w", update.id, err)
			}
			if stored != update.config {
				return fmt.Errorf("route %q did not retain its migrated configuration", update.id)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("migrate stored AgentRoute protocols: %w (see docs/guides/architecture-config-recovery.md)", err)
	}
	return nil
}

func upgradeAgentRouteProtocol(raw []byte) (string, bool) {
	var route struct{ Kind, Protocol string }
	if err := json.Unmarshal(raw, &route); err != nil || route.Kind != "agent" || strings.TrimSpace(route.Protocol) != "agent" {
		return "", false
	}
	if _, err := strictjson.Parse(raw, len(raw), 64); err != nil {
		return "", false
	}
	// Patch the effective protocol value in place. Re-encoding a map sorts
	// keys, which can change which case variant of a field Go decodes last.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if _, err := decoder.Token(); err != nil {
		return "", false
	}
	var start, end int
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return "", false
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return "", false
		}
		// A null does not overwrite a previously decoded string field.
		if strings.EqualFold(key.(string), "protocol") && value[0] == '"' {
			end = int(decoder.InputOffset())
			start = end - len(value)
		}
	}
	if end == 0 {
		return "", false
	}
	return string(raw[:start]) + `"at"` + string(raw[end:]), true
}
