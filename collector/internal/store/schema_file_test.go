package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// schemaFile is the collector's schema as the MCP server's Python tests use
// it to build their databases (mcp_server/tests/conftest.py). Generating it
// from a real Open keeps the two from drifting apart: a schema change here
// fails this test until the file is regenerated with
//
//	UPDATE_SCHEMA=1 go test ./internal/store -run TestSchemaFileForMCPServer
const schemaFile = "../../../mcp_server/tests/schema.sql"

func currentSchema(t *testing.T) string {
	t.Helper()
	s, _ := openTemp(t)
	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	// FTS5 and AUTOINCREMENT create their own shadow tables; the
	// CREATE VIRTUAL TABLE and CREATE TABLE statements recreate them.
	rows, err := s.db.Query(`SELECT sql FROM sqlite_master
		WHERE sql IS NOT NULL AND name NOT LIKE 'logs_fts_%' AND name != 'sqlite_sequence'
		ORDER BY CASE type WHEN 'table' THEN 0 WHEN 'index' THEN 1 ELSE 2 END, name`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()

	var b strings.Builder
	b.WriteString("-- Generated from the collector's store.Open by\n")
	b.WriteString("-- collector/internal/store/schema_file_test.go. Do not edit by hand.\n\n")
	for rows.Next() {
		var sql string
		if err := rows.Scan(&sql); err != nil {
			t.Fatal(err)
		}
		b.WriteString(strings.TrimSpace(sql) + ";\n\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(&b, "PRAGMA user_version = %d;\n", version)
	return b.String()
}

func TestSchemaFileForMCPServer(t *testing.T) {
	want := currentSchema(t)
	if os.Getenv("UPDATE_SCHEMA") != "" {
		if err := os.WriteFile(filepath.Clean(schemaFile), []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(schemaFile)
	if err != nil {
		t.Fatalf("read %s: %v (generate it with UPDATE_SCHEMA=1)", schemaFile, err)
	}
	if string(got) != want {
		t.Fatalf("%s is out of date with the collector's schema; regenerate it with\n"+
			"  UPDATE_SCHEMA=1 go test ./internal/store -run TestSchemaFileForMCPServer", schemaFile)
	}
}
