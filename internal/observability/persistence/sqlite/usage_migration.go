package sqlite

import (
	"fmt"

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

	return nil
}
