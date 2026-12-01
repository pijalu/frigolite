package tests

import . "github.com/pijalu/frigolite"

import (
	"strings"
	"testing"
)

// TestAlterRenameColumnQuoteFixOpaqueSpans pins SQLite's DQS quotefix
// contract: only parse tokens are rewritten, so a double quote inside a line
// comment, a block comment or a single-quoted literal survives ALTER TABLE
// RENAME COLUMN byte-for-byte.
func TestAlterRenameColumnQuoteFixOpaqueSpans(t *testing.T) {
	db, err := Open("")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	exec := func(sqlText string) {
		t.Helper()
		if r := db.Exec(sqlText); r.Error != nil {
			t.Fatalf("exec %q: %v", sqlText, r.Error)
		}
	}
	exec(`CREATE TABLE t1(a INT, b REAL, c TEXT);
CREATE VIEW v1 AS SELECT a, 'lit"quote' AS s FROM t1;
CREATE VIEW v2 AS SELECT a /* "keep" */ FROM t1;`)

	// Oracle (sqlite3 3.54): both bodies are unchanged by the rename.
	exec(`ALTER TABLE t1 RENAME COLUMN c TO cc;`)

	for name, want := range map[string]string{
		"v1": `CREATE VIEW v1 AS SELECT a, 'lit"quote' AS s FROM t1`,
		"v2": `CREATE VIEW v2 AS SELECT a /* "keep" */ FROM t1`,
	} {
		r := db.Query(`SELECT sql FROM sqlite_master WHERE name = '` + name + `'`)
		if r.Error != nil {
			t.Fatalf("query %s: %v", name, r.Error)
		}
		if len(r.Rows) != 1 || len(r.Rows[0]) != 1 {
			t.Fatalf("%s: unexpected rows %v", name, r.Rows)
		}
		got, _ := r.Rows[0][0].(string)
		if got != want {
			t.Errorf("%s SQL changed\n got: %q\nwant: %q", name, got, want)
		}
	}
}

// TestAlterRenameColumnWritableSchemaSkipsFailedRewrite pins altercol-23.13
// against the sqlite3 3.54 oracle: with PRAGMA writable_schema=ON, schema rows
// whose rewrite cannot be re-parsed (a trigger body referencing a missing
// table) keep their original text instead of being rewritten or erroring.
func TestAlterRenameColumnWritableSchemaSkipsFailedRewrite(t *testing.T) {
	db, err := Open("")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	exec := func(sqlText string) {
		t.Helper()
		if r := db.Exec(sqlText); r.Error != nil {
			t.Fatalf("exec %q: %v", sqlText, r.Error)
		}
	}
	exec(`CREATE TABLE t1(a INT, b REAL, c TEXT, d BLOB, e ANY);
CREATE TABLE schema_copy(name TEXT, sql TEXT);
INSERT INTO schema_copy SELECT name, sql FROM sqlite_schema WHERE sql IS NOT NULL;
CREATE TRIGGER r3 AFTER INSERT ON t1 BEGIN
  INSERT INTO t3(x,y) VALUES(new.a, new.b);
  INSERT INTO t4(p) VALUES(new.c);    -- no such table "t4"
END;
DELETE FROM schema_copy;
INSERT INTO schema_copy SELECT name, sql FROM sqlite_schema WHERE sql IS NOT NULL;`)

	r := db.Query(`BEGIN;
PRAGMA writable_schema=ON;
ALTER TABLE t1 RENAME COLUMN e TO eeee;
PRAGMA writable_schema=OFF;
SELECT name FROM sqlite_master
 WHERE (name, sql) NOT IN (SELECT name, sql FROM schema_copy);
ROLLBACK;`)
	if r.Error != nil {
		t.Fatalf("query: %v", r.Error)
	}
	if len(r.Rows) != 1 || len(r.Rows[0]) != 1 {
		t.Fatalf("unexpected rows %v", r.Rows)
	}
	if got, _ := r.Rows[0][0].(string); got != "t1" {
		t.Fatalf("changed rows = %v, want only t1 (oracle altercol-23.13)", r.Rows)
	}
	if got := strings.TrimSpace(testAltercolTriggerSQL(t, db)); got == "" {
		t.Fatal("trigger r3 SQL lost")
	}
}

// testAltercolTriggerSQL reads the stored r3 SQL after the rolled-back ALTER.
func testAltercolTriggerSQL(t *testing.T, db *DB) string {
	t.Helper()
	r := db.Query(`SELECT sql FROM sqlite_master WHERE name = 'r3'`)
	if r.Error != nil || len(r.Rows) != 1 {
		t.Fatalf("r3 lookup: err=%v rows=%v", r.Error, r.Rows)
	}
	out, _ := r.Rows[0][0].(string)
	return out
}
