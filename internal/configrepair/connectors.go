package configrepair

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/agent-guide/agent-gateway/internal/strictjson"
)

var ErrLegacyConnectorLayout = errors.New("legacy mcp_services table found, rerun with --convert-connectors")

// CheckSQLiteLayout checks the layout required by normal gateway startup.
func CheckSQLiteLayout(ctx context.Context, db *sql.DB) error {
	return checkConnectorLayout(ctx, db, false)
}

// ConvertConnectors is an explicit stopped-service cutover. It never opens the
// runtime stores, creates credentials, or modifies historical usage tables.
// Static records provide read-only validation context.
func ConvertConnectors(ctx context.Context, db *sql.DB, backup string, static []Record, operations ...Operation) error {
	if err := validateSQLiteRepairOperations(operations, true); err != nil {
		return err
	}
	if backup == "" {
		return fmt.Errorf("conversion requires an unused --backup path")
	}
	if err := checkConnectorLayout(ctx, db, true); err != nil {
		return err
	}
	f, err := os.OpenFile(backup, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if _, err = db.ExecContext(ctx, `VACUUM INTO ?`, backup); err != nil {
		_ = os.Remove(backup)
		return fmt.Errorf("backup failed: %w", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	original, err := ReadSQLite(ctx, tx)
	if err != nil {
		return err
	}
	records, err := stageConnectorConversion(append(original, static...), operations)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE mcp_services RENAME TO connectors`); err != nil {
		return err
	}
	var repairOps []Operation
	repaired := make(map[[2]string]bool)
	for _, op := range operations {
		switch op.Family {
		case "routes", "agents", "acp_launchers", "provider_models", "logical_models":
			repairOps = append(repairOps, op)
			repaired[[2]string{op.Family, op.ID}] = true
		}
	}
	if err := writeSQLiteRepair(ctx, tx, original, records, repairOps); err != nil {
		return err
	}
	if err := writeConvertedConnectors(ctx, tx, original, records, repaired); err != nil {
		return err
	}
	return tx.Commit()
}

func checkConnectorLayout(ctx context.Context, db queryer, convert bool) error {
	var old, target int
	if err := db.QueryRowContext(ctx, `SELECT count(CASE WHEN name='mcp_services' THEN 1 END), count(CASE WHEN name='connectors' THEN 1 END) FROM sqlite_master WHERE type='table'`).Scan(&old, &target); err != nil {
		return err
	}
	if !convert && old != 0 {
		return ErrLegacyConnectorLayout
	}
	if convert && old == 0 {
		return fmt.Errorf("legacy mcp_services table not found")
	}
	if convert && target != 0 {
		return fmt.Errorf("target connectors table already exists; resolve table conflict through explicit offline repair")
	}
	return nil
}

func stageConnectorConversion(records []Record, operations []Operation) ([]Record, error) {
	if len(operations) > 0 {
		var err error
		records, err = Apply(records, operations)
		if err != nil {
			return nil, err
		}
	} else {
		records = append([]Record(nil), records...)
	}
	for i := range records {
		r := &records[i]
		if r.Static {
			continue
		}
		v, err := strictjson.Parse(r.Data, 4<<20, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid raw %s/%s", r.Family, r.ID)
		}
		obj, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid record %s/%s", r.Family, r.ID)
		}
		changed := false
		switch r.Family {
		case "mcp_services":
			if _, exists := obj["type"]; exists {
				return nil, fmt.Errorf("mcp_services/%s: legacy connector contains type", r.ID)
			}
			if _, exists := obj["mcp"]; exists {
				return nil, fmt.Errorf("mcp_services/%s: legacy connector contains mcp branch", r.ID)
			}
			connection := map[string]any{}
			for _, k := range []string{"transport", "command", "args", "url", "post_url", "env", "auto_auth", "auth"} {
				if v, ok := obj[k]; ok {
					connection[k] = v
					delete(obj, k)
				}
			}
			obj["type"] = "mcp"
			obj["mcp"] = connection
			r.Family = "connectors"
			changed = true
		case "agents":
			if resources, ok := obj["resources"].(map[string]any); ok {
				if err := moveField(resources, "mcp_service_ids", "connector_ids"); err != nil {
					return nil, fmt.Errorf("agents/%s resources: %w", r.ID, err)
				}
			}
			if runtime, ok := obj["runtime"].(map[string]any); ok {
				if builtin, ok := runtime["builtin"].(map[string]any); ok {
					if err := moveBuiltin(builtin); err != nil {
						return nil, fmt.Errorf("agents/%s runtime.builtin: %w", r.ID, err)
					}
				}
			}
			changed = true
		case "routes":
			if obj["kind"] == "mcp" {
				if policy, ok := obj["target_policy"].(map[string]any); ok {
					if policy["kind"] == "mcp-service" {
						policy["kind"] = "connector"
					}
					if err := moveField(policy, "service_id", "connector_id"); err != nil {
						return nil, fmt.Errorf("routes/%s target_policy: %w", r.ID, err)
					}
					changed = true
				}
			}
		}
		if changed {
			r.Data, err = json.Marshal(obj)
			if err != nil {
				return nil, err
			}
		}
	}
	if err := Validate(records); err != nil {
		return nil, fmt.Errorf("conversion final-state validation: %w", err)
	}
	return records, nil
}

func writeConvertedConnectors(ctx context.Context, tx *sql.Tx, original, records []Record, repaired map[[2]string]bool) error {
	nextIDs := map[string]bool{}
	for _, r := range records {
		if !r.Static {
			nextIDs[r.Family+"/"+r.ID] = true
		}
	}
	for _, r := range original {
		if repaired[[2]string{r.Family, r.ID}] {
			continue
		}
		family := r.Family
		if family == "mcp_services" {
			family = "connectors"
		}
		if !nextIDs[family+"/"+r.ID] {
			switch family {
			case "connectors", "agents", "routes":
				if _, err := tx.ExecContext(ctx, `DELETE FROM `+family+` WHERE id=?`, r.ID); err != nil {
					return err
				}
			}
		}
	}
	for _, r := range records {
		if r.Static || repaired[[2]string{r.Family, r.ID}] {
			continue
		}
		switch r.Family {
		case "connectors":
			if _, err := tx.ExecContext(ctx, `UPDATE connectors SET config=?, tag='mcp' WHERE id=?`, string(r.Data), r.ID); err != nil {
				return err
			}
		case "agents", "routes":
			if _, err := tx.ExecContext(ctx, `UPDATE `+r.Family+` SET config=? WHERE id=?`, string(r.Data), r.ID); err != nil {
				return err
			}
		}
	}
	authoritative, err := ReadSQLite(ctx, tx)
	if err != nil {
		return err
	}
	if err := verifySQLiteRecords(records, authoritative); err != nil {
		return fmt.Errorf("conversion readback: %w", err)
	}
	for _, r := range records {
		if r.Static {
			authoritative = append(authoritative, r)
		}
	}
	if err := Validate(authoritative); err != nil {
		return fmt.Errorf("conversion readback validation: %w", err)
	}
	return nil
}

func moveField(obj map[string]any, old, next string) error {
	v, ok := obj[old]
	if !ok {
		return nil
	}
	if _, exists := obj[next]; exists {
		return fmt.Errorf("conflicting old and new reference fields")
	}
	obj[next] = v
	delete(obj, old)
	return nil
}
func moveBuiltin(v any) error {
	switch x := v.(type) {
	case map[string]any:
		if err := moveField(x, "mcp_service_id", "connector_id"); err != nil {
			return err
		}
		for _, v := range x {
			if err := moveBuiltin(v); err != nil {
				return err
			}
		}
	case []any:
		for _, v := range x {
			if err := moveBuiltin(v); err != nil {
				return err
			}
		}
	}
	return nil
}
