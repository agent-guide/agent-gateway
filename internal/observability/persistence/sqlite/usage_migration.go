package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"

	"gorm.io/gorm"
)

func migrateLegacyUsageColumns(db *gorm.DB) error {
	err := db.Transaction(func(tx *gorm.DB) error {
		var legacy bool
		if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM pragma_table_info('acp_usage_events') WHERE name = 'agent_type')`).Row().Scan(&legacy); err != nil {
			return err
		}
		if !legacy {
			return nil
		}
		return tx.Exec(`ALTER TABLE acp_usage_events RENAME COLUMN agent_type TO launcher_id`).Error
	})
	if err != nil {
		return fmt.Errorf("migrate ACP launcher column: %w (see docs/guides/upgrade.md#upgrading-the-sqlite-usage-schema)", err)
	}

	// Current writers and queries work with the unused columns present.
	// A dependent view or index must not roll back the required rename.
	dropEmptyLegacyUsageColumns(db)
	return nil
}

func dropEmptyLegacyUsageColumns(db *gorm.DB) {
	columns := []struct{ table, name string }{
		{"acp_usage_events", "service_id"},
		{"mcp_usage_events", "presented_tool_name"},
		{"mcp_usage_events", "executed_tool_name"},
		{"mcp_usage_events", "execution_mode"},
		{"mcp_usage_events", "policy_action"},
	}
	for _, column := range columns {
		// Each column has its own transaction so a dependency on one column
		// does not block unrelated cleanup or leave that column's index removed.
		populated, err := dropEmptyLegacyUsageColumn(db, column.table, column.name)
		if err != nil {
			db.Logger.Warn(context.Background(), "usage schema kept legacy column %s.%s after cleanup failed: %v (see docs/guides/upgrade.md)", column.table, column.name, err)
		} else if populated {
			db.Logger.Warn(context.Background(), "usage schema kept populated legacy column %s.%s (see docs/guides/upgrade.md)", column.table, column.name)
		}
	}
}

func dropEmptyLegacyUsageColumn(db *gorm.DB, table, column string) (bool, error) {
	var populated bool
	err := db.Transaction(func(tx *gorm.DB) error {
		var exists bool
		if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM pragma_table_info(?) WHERE name = ?)`, table, column).Row().Scan(&exists); err != nil || !exists {
			return err
		}
		if err := tx.Raw("SELECT EXISTS (SELECT 1 FROM " + table + " WHERE " + column + " <> '')").Row().Scan(&populated); err != nil || populated {
			return err
		}
		if table == "acp_usage_events" && column == "service_id" {
			var indexed bool
			if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM pragma_index_list('acp_usage_events') WHERE name = 'idx_acp_events_service')`).Row().Scan(&indexed); err != nil {
				return err
			}
			if indexed {
				if err := tx.Exec(`DROP INDEX idx_acp_events_service`).Error; err != nil {
					return err
				}
			}
		}
		return tx.Exec("ALTER TABLE " + table + " DROP COLUMN " + column).Error
	})
	return populated, err
}

// PrepareLegacyACPUsage applies only explicitly confirmed event-to-Agent
// bindings, then clears service IDs so startup can drop the legacy column.
// The offline caller must first archive the original database.
func PrepareLegacyACPUsage(ctx context.Context, db *sql.DB, eventAgents map[string]string) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var legacy, agentID bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pragma_table_info('acp_usage_events') WHERE name = 'service_id'),
		EXISTS (SELECT 1 FROM pragma_table_info('acp_usage_events') WHERE name = 'agent_id')`).Scan(&legacy, &agentID); err != nil {
		return 0, err
	}
	if !legacy {
		return 0, fmt.Errorf("legacy acp_usage_events.service_id column is absent")
	}
	if len(eventAgents) > 0 && !agentID {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE acp_usage_events ADD COLUMN agent_id TEXT`); err != nil {
			return 0, err
		}
	}
	eventIDs := slices.Sorted(maps.Keys(eventAgents))
	for _, eventID := range eventIDs {
		id := eventAgents[eventID]
		result, err := tx.ExecContext(ctx, `UPDATE acp_usage_events SET agent_id = ?
			WHERE event_id = ? AND service_id <> '' AND (NULLIF(agent_id, '') IS NULL OR agent_id = ?)`, id, eventID, id)
		if err != nil {
			return 0, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		if n != 1 {
			return 0, fmt.Errorf("ACP event %q has no legacy service ID or has a conflicting Agent ID", eventID)
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE acp_usage_events SET service_id = NULL WHERE service_id <> ''`)
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	var remaining bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM acp_usage_events WHERE service_id <> '')`).Scan(&remaining); err != nil {
		return 0, err
	}
	if remaining {
		return 0, fmt.Errorf("legacy ACP service IDs remain after clearing")
	}
	for _, eventID := range eventIDs {
		var matches bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM acp_usage_events WHERE event_id = ? AND agent_id = ?
		)`, eventID, eventAgents[eventID]).Scan(&matches); err != nil {
			return 0, err
		}
		if !matches {
			return 0, fmt.Errorf("ACP event %q did not retain its confirmed Agent ID", eventID)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}
