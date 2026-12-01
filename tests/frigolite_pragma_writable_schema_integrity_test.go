package tests

import . "github.com/pijalu/frigolite"

import (
	"strings"
	"testing"
)

// TestPragmaWritableSchemaIntegrity pins PRAGMA integrity_check's NOT NULL and
// UNIQUE reporting after schema surgery through PRAGMA writable_schema
// (pragma-3.20..3.23).
//
// Oracle (sqlite3 3.54) on the same statement sequence:
//
//	CREATE TABLE t1(a,b); CREATE INDEX t1a ON t1(a);
//	INSERT INTO t1 VALUES(1,1),(2,2),(3,3),(2,4),(NULL,5),(NULL,6);
//	PRAGMA writable_schema=ON;
//	UPDATE sqlite_master SET sql='CREATE UNIQUE INDEX t1a ON t1(a)' ...
//	UPDATE sqlite_master SET sql='CREATE TABLE t1(a NOT NULL,b)' ...
//	PRAGMA writable_schema=OFF;
//	ALTER TABLE t1 RENAME TO t1x;
//	PRAGMA integrity_check    -> non-unique entry in index t1a /
//	                             NULL value in t1x.a / (both again)
//	PRAGMA integrity_check(3) -> the first three of those rows
//
// Two engine contracts make it work: the rename rewrites the STORED row text
// (alter.c feeds each row's sql to sqlite_rename_table), so the edited
// "a NOT NULL" clause survives the rename, and the reloaded schema then
// reports the repeated (now UNIQUE) index key 2 plus the NULLs stored in the
// NOT NULL column of the rows whose key is NULL.
func TestPragmaWritableSchemaIntegrity(t *testing.T) {
	db, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	res := db.Exec(`
CREATE TABLE t1(a,b);
CREATE INDEX t1a ON t1(a);
INSERT INTO t1 VALUES(1,1),(2,2),(3,3),(2,4),(NULL,5),(NULL,6);
PRAGMA writable_schema=ON;
UPDATE sqlite_master SET sql='CREATE UNIQUE INDEX t1a ON t1(a)' WHERE name='t1a';
UPDATE sqlite_master SET sql='CREATE TABLE t1(a NOT NULL,b)' WHERE name='t1';
PRAGMA writable_schema=OFF;
ALTER TABLE t1 RENAME TO t1x;`)
	if res.Error != nil {
		t.Fatalf("setup: %v", res.Error)
	}

	flat := func(sql string) string {
		t.Helper()
		r := db.Query(sql)
		if r.Error != nil {
			t.Fatalf("query %q: %v", sql, r.Error)
		}
		return flattenRowsP2(r.Rows)
	}

	// The rename preserves the edited NOT NULL clause and re-quotes the name.
	if got, want := flat("SELECT sql FROM sqlite_master WHERE name='t1x'"),
		`CREATE TABLE "t1x"(a NOT NULL,b)`; got != want {
		t.Fatalf("renamed SQL = %q, want %q", got, want)
	}
	if got, want := flat("SELECT sql FROM sqlite_master WHERE name='t1a'"),
		`CREATE UNIQUE INDEX t1a ON "t1x"(a)`; got != want {
		t.Fatalf("renamed index SQL = %q, want %q", got, want)
	}

	cases := []struct{ sql, want string }{
		{"PRAGMA integrity_check", "non-unique entry in index t1a NULL value in t1x.a non-unique entry in index t1a NULL value in t1x.a"},
		{"PRAGMA integrity_check(3)", "non-unique entry in index t1a NULL value in t1x.a non-unique entry in index t1a"},
		{"PRAGMA integrity_check(2)", "non-unique entry in index t1a NULL value in t1x.a"},
		{"PRAGMA integrity_check(1)", "non-unique entry in index t1a"},
	}
	for _, c := range cases {
		if got := flat(c.sql); got != c.want {
			t.Errorf("%s = %q, want %q", c.sql, got, c.want)
		}
	}
}

// TestAlterRenameColumnFromStoredText pins altercol-13.1.5: when a
// PRAGMA writable_schema edit leaves an index row referencing a column that
// does not exist (`CREATE INDEX x1i ON x1(j)`), the ALTER TABLE RENAME COLUMN
// rewrite validates the STORED text and fails with alter.c's
// "error in index %s: %s". Oracle (sqlite3 3.54) returns exactly:
//
//	error in index x1i: no such column: j
func TestAlterRenameColumnFromStoredText(t *testing.T) {
	db, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetDefensive(false)

	if res := db.Exec(`
CREATE TABLE x1(i INTEGER, t TEXT UNIQUE);
CREATE INDEX x1i ON x1(i);
PRAGMA writable_schema=ON;
UPDATE sqlite_master SET sql='CREATE INDEX x1i ON x1(j)' WHERE name='x1i';
PRAGMA writable_schema=OFF;`); res.Error != nil {
		t.Fatalf("setup: %v", res.Error)
	}
	res := db.Exec("ALTER TABLE x1 RENAME COLUMN t TO ttt")
	if res.Error == nil || res.Error.Error() != "error in index x1i: no such column: j" {
		t.Fatalf("rename error = %v, want \"error in index x1i: no such column: j\"", res.Error)
	}
}

// TestPragmaTempStoreDirectoryDropsTempTables pins pragma-9.10: assigning
// PRAGMA temp_store_directory discards the TEMP database (pragma.c
// invalidateTempStorage closes the temp btree and resets every schema of the
// connection), so a temp table created before the change stops resolving.
func TestPragmaTempStoreDirectoryDropsTempTables(t *testing.T) {
	db, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if res := db.Exec(`
PRAGMA temp_store=FILE;
CREATE TEMP TABLE temp_store_directory_test(a integer);
INSERT INTO temp_store_directory_test VALUES(2)`); res.Error != nil {
		t.Fatalf("setup: %v", res.Error)
	}
	if got := db.Query("SELECT * FROM temp_store_directory_test"); got.Error != nil ||
		flattenRowsP2(got.Rows) != "2" {
		t.Fatalf("temp table read = %q (err %v), want 2", flattenRowsP2(got.Rows), got.Error)
	}
	if res := db.Exec(`PRAGMA temp_store_directory='` + t.TempDir() + `'`); res.Error != nil {
		t.Fatalf("temp_store_directory: %v", res.Error)
	}
	res := db.Query("SELECT * FROM temp_store_directory_test")
	if res.Error == nil || !strings.Contains(res.Error.Error(), "no such table: temp_store_directory_test") {
		t.Fatalf("post-change lookup error = %v, want \"no such table: temp_store_directory_test\"", res.Error)
	}
}
