package configrepair

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
)

// GenerateSQLiteRepairs stages a complete repair batch from one SQLite read
// transaction. Explicit operations supply any decisions the stored data lacks.
func GenerateSQLiteRepairs(ctx context.Context, db *sql.DB, static []Record, explicit []Operation, convertConnectors bool) ([]Operation, error) {
	if err := validateSQLiteRepairOperations(explicit, convertConnectors); err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := checkConnectorLayout(ctx, tx, convertConnectors); err != nil {
		return nil, err
	}
	records, err := ReadSQLite(ctx, tx)
	if err != nil {
		return nil, err
	}
	records = append(records, static...)
	// Validate deployment choices before generated Agent replacements can be
	// mistaken for explicit approval to remove a reserved launcher override.
	if err := validateACPLauncherRemovals(records, explicit); err != nil {
		return nil, err
	}
	ops := slices.Clone(explicit)
	byRecord := make(map[[2]string]int, len(explicit))
	for i, op := range explicit {
		byRecord[[2]string{op.Family, op.ID}] = i
	}
	for _, r := range records {
		if r.Static || r.StaticInput || (r.Family != "routes" && r.Family != "agents") {
			continue
		}
		pos, exists := byRecord[[2]string{r.Family, r.ID}]
		if exists && (r.Family != "agents" || ops[pos].Action != "remove-budget") {
			continue
		}
		obj, err := recordObject(r.Family, r.Data)
		if err != nil {
			continue // Leave malformed records intact for the final inspection.
		}
		switch r.Family {
		case "routes":
			var kind string
			_ = json.Unmarshal(obj["kind"], &kind)
			policy, _ := object(obj["target_policy"])
			if kind == "llm" && hasInlineModelTargets(policy) {
				ops = append(ops, Operation{Family: r.Family, ID: r.ID, Action: "extract-models"})
			}
		case "agents":
			data, err := migrateBuiltinACP(obj)
			if err != nil {
				return nil, fmt.Errorf("agents/%s: %w", r.ID, err)
			}
			policy, _ := object(obj["policy"])
			removeBudget := hasAgentBudget(policy)
			if data == nil {
				if !exists && removeBudget {
					ops = append(ops, Operation{Family: r.Family, ID: r.ID, Action: "remove-budget"})
				}
				continue
			}
			if removeBudget || exists {
				data, err = removeAgentBudget(data)
				if err != nil {
					return nil, fmt.Errorf("agents/%s: %w", r.ID, err)
				}
			}
			op := Operation{Family: r.Family, ID: r.ID, Action: "replace", Data: data}
			if exists {
				ops[pos] = op
			} else {
				ops = append(ops, op)
			}
		}
	}
	if convertConnectors {
		if _, err := stageConnectorConversion(records, ops); err != nil {
			return nil, err
		}
		return ops, nil
	}
	staged, err := Apply(records, ops)
	if err != nil {
		return nil, err
	}
	if err := Validate(staged); err != nil {
		return nil, err
	}
	return ops, nil
}
