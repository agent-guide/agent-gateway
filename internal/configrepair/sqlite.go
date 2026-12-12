package configrepair

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/glebarez/go-sqlite"
)

var tables = []struct {
	family, table, column string
	keys                  []string
}{
	{"providers", "providers", "config", []string{"id"}}, {"routes", "routes", "config", []string{"id"}},
	{"agents", "agents", "config", []string{"id"}}, {"mcp_services", "mcp_services", "config", []string{"id"}}, {"connectors", "connectors", "config", []string{"id"}},
	{"acp_launchers", "acp_launchers", "config", []string{"id"}},
	{"virtual_keys", "virtual_keys", "config", []string{"id"}}, {"credentials", "cliauth_credentials", "data", []string{"id"}},
	{"provider_models", "model_configs", "data", []string{"provider_id", "upstream_model"}},
	{"logical_models", "logical_models", "data", []string{"id"}},
	{"extensions", "extensions", "config", []string{"module_id"}},
}

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// OpenSQLite never creates a missing database or performs schema migrations.
func OpenSQLite(path string, writable bool) (*sql.DB, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("SQLite input must be a regular file")
	}
	mode := "ro"
	if writable {
		mode = "rw"
	}
	dsn := (&url.URL{Scheme: "file", Path: absolute}).String() + "?mode=" + mode + "&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func ReadSQLite(ctx context.Context, db queryer) ([]Record, error) {
	var out []Record
	for _, t := range tables {
		var count int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, t.table).Scan(&count); err != nil {
			return nil, err
		}
		if count == 0 {
			continue
		}
		keys := strings.Join(t.keys, ", ")
		rows, err := db.QueryContext(ctx, `SELECT `+keys+`, `+t.column+` FROM `+t.table+` ORDER BY `+keys)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			r := Record{Family: t.family}
			var data sql.NullString
			values := make([]string, len(t.keys))
			dest := make([]any, 0, len(values)+1)
			for i := range values {
				dest = append(dest, &values[i])
			}
			dest = append(dest, &data)
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				return nil, err
			}
			r.ID = recordKey(values)
			if data.Valid {
				r.Data = json.RawMessage(data.String)
			} else {
				// Keep the damaged row addressable for explicit replacement or
				// deletion. Inspect reports null as an invalid JSON object.
				r.Data = json.RawMessage("null")
			}
			out = append(out, r)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// BackupSQLite captures committed WAL contents in a new standalone backup.
func BackupSQLite(ctx context.Context, db *sql.DB, backup string) error {
	if backup == "" {
		return fmt.Errorf("an unused --backup path is required")
	}
	// SQLite interprets filenames starting with file: as URIs. Use the same
	// absolute path for the exclusive reservation and the SQLite backup.
	absolute, err := filepath.Abs(backup)
	if err != nil {
		return fmt.Errorf("resolve backup path: %w", err)
	}
	file, err := os.OpenFile(absolute, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create backup: %w", err)
	}
	if err := file.Close(); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, absolute); err != nil {
		_ = os.Remove(absolute)
		return fmt.Errorf("backup: %w", err)
	}
	return nil
}

// RepairSQLite applies one transactional repair batch after the operator stops
// every service using the database.
func RepairSQLite(ctx context.Context, db *sql.DB, backup string, static []Record, operations []Operation) error {
	if err := validateSQLiteRepairOperations(operations, false); err != nil {
		return err
	}
	if err := CheckSQLiteLayout(ctx, db); err != nil {
		return err
	}
	if err := BackupSQLite(ctx, db, backup); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	records, err := ReadSQLite(ctx, tx)
	if err != nil {
		return err
	}
	records = append(records, static...)
	next, err := Apply(records, operations)
	if err != nil {
		return err
	}
	if err := Validate(next); err != nil {
		return fmt.Errorf("full recheck: %w", err)
	}
	if err := writeSQLiteRepair(ctx, tx, records, next, operations); err != nil {
		return err
	}
	// Read back the persisted batch before commit; a readback or validation
	// failure rolls back every mutation, never compensates after committing.
	stored, err := ReadSQLite(ctx, tx)
	if err != nil {
		return err
	}
	if err := verifySQLiteRecords(next, stored); err != nil {
		return err
	}
	if err := Validate(append(stored, static...)); err != nil {
		return fmt.Errorf("persisted recheck: %w", err)
	}
	return tx.Commit()
}

func validateSQLiteRepairOperations(operations []Operation, convertConnectors bool) error {
	for _, op := range operations {
		switch op.Family {
		case "routes", "agents", "provider_models", "logical_models", "acp_launchers":
		case "virtual_keys":
			if op.Action != "prune-missing-routes" || len(op.Data) != 0 {
				return fmt.Errorf("virtual_keys supports prune-missing-routes by ID only, without data")
			}
		case "connectors":
			if convertConnectors {
				return fmt.Errorf("use family %q for legacy connector repairs during conversion", "mcp_services")
			}
		case "mcp_services":
			if !convertConnectors {
				return fmt.Errorf("repair family %q requires --convert-connectors", op.Family)
			}
		default:
			return fmt.Errorf("SQLite repair does not support family %q", op.Family)
		}
	}
	return nil
}

func writeSQLiteRepair(ctx context.Context, tx *sql.Tx, records, next []Record, operations []Operation) error {
	byKey := map[string]Record{}
	for _, r := range next {
		if !r.Static {
			byKey[r.Family+"/"+r.ID] = r
		}
	}
	// New logical records are inserted in the same transaction as route extraction.
	original := map[string]bool{}
	for _, r := range records {
		key := r.Family + "/" + r.ID
		original[key] = true
		if r.Family == "virtual_keys" && !r.Static {
			// Both explicit pruning and route deletions can change grants.
			if updated, ok := byKey[key]; ok && !bytes.Equal(r.Data, updated.Data) {
				if _, err := tx.ExecContext(ctx, `UPDATE virtual_keys SET config=?, updated_at=? WHERE id=?`, string(updated.Data), time.Now().UTC(), r.ID); err != nil {
					return err
				}
			}
		}
	}
	for _, r := range next {
		if r.Family == "provider_models" && !r.Static && !original[r.Family+"/"+r.ID] {
			if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS model_configs (provider_id TEXT NOT NULL,upstream_model TEXT NOT NULL,data TEXT NOT NULL,PRIMARY KEY(provider_id,upstream_model))`); err != nil {
				return err
			}
			var key []string
			if err := json.Unmarshal([]byte(r.ID), &key); err != nil || len(key) != 2 {
				return fmt.Errorf("invalid ProviderModel key")
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO model_configs (provider_id,upstream_model,data) VALUES (?,?,?)`, key[0], key[1], string(r.Data)); err != nil {
				return err
			}
			continue
		}
		if r.Family != "logical_models" || r.Static || original[r.Family+"/"+r.ID] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS logical_models (id TEXT PRIMARY KEY, data TEXT NOT NULL)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO logical_models (id,data) VALUES (?,?)`, r.ID, string(r.Data)); err != nil {
			return err
		}
	}
	for _, op := range operations {
		if op.Family == "virtual_keys" {
			continue // Written once above, including changes caused by route deletion.
		}
		r, remains := byKey[op.Family+"/"+op.ID]
		if op.Family == "acp_launchers" {
			if !remains {
				if _, err := tx.ExecContext(ctx, "DELETE FROM acp_launchers WHERE id=?", op.ID); err != nil {
					return err
				}
				continue
			}
			if err := writeACPLauncher(ctx, tx, r); err != nil {
				return err
			}
			continue
		}
		if op.Family == "provider_models" {
			if op.Action == "create" {
				continue // New models were inserted with the generated models above.
			}
			var key []string
			if err := json.Unmarshal([]byte(op.ID), &key); err != nil || len(key) != 2 {
				return fmt.Errorf("provider model repair requires compound JSON identity")
			}
			// A subsequent route conversion can recreate an explicitly deleted
			// model. Persist the staged result for the existing SQLite key.
			if !remains {
				if _, err := tx.ExecContext(ctx, `DELETE FROM model_configs WHERE provider_id=? AND upstream_model=?`, key[0], key[1]); err != nil {
					return err
				}
			} else {
				if _, err := tx.ExecContext(ctx, `UPDATE model_configs SET data=? WHERE provider_id=? AND upstream_model=?`, string(r.Data), key[0], key[1]); err != nil {
					return err
				}
			}
			continue
		}
		if !remains {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+op.Family+` WHERE id=?`, op.ID); err != nil {
				return err
			}
			continue
		}
		if op.Family == "logical_models" {
			if _, err := tx.ExecContext(ctx, `UPDATE logical_models SET data=? WHERE id=?`, string(r.Data), op.ID); err != nil {
				return err
			}
			continue
		}
		var fields struct {
			Kind    string `json:"kind"`
			Runtime struct {
				Type string `json:"type"`
			} `json:"runtime"`
		}
		if err := json.Unmarshal(r.Data, &fields); err != nil {
			return err
		}
		// Route tags are operator-defined; retain them. Agent tags index runtime.
		query := `UPDATE ` + op.Family + ` SET config=?, updated_at=? WHERE id=?`
		args := []any{string(r.Data), time.Now().UTC(), op.ID}
		if op.Family == "agents" {
			query = `UPDATE agents SET config=?, updated_at=?, tag=? WHERE id=?`
			args = []any{string(r.Data), time.Now().UTC(), fields.Runtime.Type, op.ID}
		}
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}
	return nil
}

func writeACPLauncher(ctx context.Context, tx *sql.Tx, r Record) error {
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS acp_launchers (id TEXT NOT NULL PRIMARY KEY, config TEXT NOT NULL)`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO acp_launchers (id,config) VALUES (?,?) ON CONFLICT(id) DO UPDATE SET config=excluded.config`, r.ID, string(r.Data))
	return err
}

// Verify the complete staged result, including unchanged records: triggers may
// silently ignore a write or change another record while leaving valid config.
func verifySQLiteRecords(next, stored []Record) error {
	expected := make(map[string]json.RawMessage)
	for _, r := range next {
		if !r.Static {
			expected[r.Family+"/"+r.ID] = r.Data
		}
	}
	for _, r := range stored {
		key := r.Family + "/" + r.ID
		data, ok := expected[key]
		if !ok || !bytes.Equal(data, r.Data) {
			return fmt.Errorf("persisted repair differs from staged record %s", key)
		}
		delete(expected, key)
	}
	if len(expected) != 0 {
		return fmt.Errorf("persisted repair is missing staged records")
	}
	return nil
}
