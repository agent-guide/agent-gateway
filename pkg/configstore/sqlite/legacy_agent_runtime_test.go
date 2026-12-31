package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPreflightLegacyAgentRuntimeMissingFileDoesNotCreate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.db")
	if err := PreflightLegacyAgentRuntime(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing database was created: %v", err)
	}
}

func TestPreflightLegacyAgentRuntimeAcceptsRelativePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clean.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	workingDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relativePath, err := filepath.Rel(workingDir, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := PreflightLegacyAgentRuntime(context.Background(), relativePath); err != nil {
		t.Fatal(err)
	}
}

func TestPreflightLegacyAgentRuntimeCollectsFamiliesWithoutChangingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`CREATE TABLE acp_services (id TEXT PRIMARY KEY, config BLOB)`,
		`INSERT INTO acp_services VALUES ('svc-old','{}')`,
		`CREATE TABLE agents (id TEXT PRIMARY KEY, config BLOB)`,
		`INSERT INTO agents VALUES ('agent-old','{"runtime":{"type":"acp","acp":{"service_id":"svc-old"}}}')`,
		`INSERT INTO agents VALUES ('mixed-reference','{"Runtime":{"ACP":{"Service_ID":null}}}')`,
		`INSERT INTO agents VALUES ('mixed-flag','{"Owns_Service":false}')`,
		`INSERT INTO agents VALUES ('env-only','{"runtime":{"acp":{"env":{"SERVICE_ID":"value"}}}}')`,
		`CREATE TABLE routes (id TEXT PRIMARY KEY, config BLOB)`,
		`INSERT INTO routes VALUES ('route-old','{"kind":"builtin"}')`,
		`INSERT INTO routes VALUES ('mixed-route','{"Kind":"acp"}')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	beforeHash := sha256.Sum256(before)
	err = PreflightLegacyAgentRuntime(context.Background(), path)
	var legacy *LegacyAgentRuntimeConfigError
	if !errors.As(err, &legacy) || !strings.Contains(err.Error(), LegacyAgentRuntimeConfigCode) {
		t.Fatalf("error = %v", err)
	}
	after, _ := os.ReadFile(path)
	if sha256.Sum256(after) != beforeHash {
		t.Fatal("preflight modified database")
	}
	for family, ids := range map[string][]string{
		"acp_services":                 {"svc-old"},
		"agent.runtime.acp.service_id": {"agent-old", "mixed-flag", "mixed-reference"},
		"routes(kind=acp|builtin)":     {"mixed-route", "route-old"},
	} {
		if got := legacy.Families[family]; !slices.Equal(got, ids) {
			t.Errorf("%s: got %v, want %v", family, got, ids)
		}
	}
}
