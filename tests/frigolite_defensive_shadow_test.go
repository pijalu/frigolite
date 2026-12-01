package tests

import . "github.com/pijalu/frigolite"

import (
	"strings"
	"testing"
)

// TestNativeDefensiveFTS5ShadowCreation pins SQLITE_DBCONFIG_DEFENSIVE: a
// virtual table module may create and write its own shadow tables, while user
// DDL using a reserved shadow name is still refused.
func TestNativeDefensiveFTS5ShadowCreation(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetDefensive(true)

	setup := `
CREATE TABLE a(id INTEGER PRIMARY KEY, name TEXT);
CREATE VIRTUAL TABLE b USING fts5(name);
CREATE TRIGGER a_trigger AFTER INSERT ON a BEGIN
  INSERT INTO b(name) VALUES('foo');
END;
INSERT INTO a VALUES(1, 'foo');
`
	if r := db.Exec(setup); r.Error != nil {
		t.Fatalf("defensive module DDL failed: %v", r.Error)
	}

	r := db.Query("SELECT rowid FROM b WHERE b MATCH 'foo'")
	if r.Error != nil {
		t.Fatalf("query fts5 table: %v", r.Error)
	}
	if len(r.Rows) != 1 || len(r.Rows[0]) == 0 || r.Rows[0][0] != int64(1) {
		t.Fatalf("fts5 rows = %v, want rowid 1", r.Rows)
	}

	reserved := db.Exec("CREATE TABLE b_data(x)")
	if reserved.Error == nil || !strings.Contains(reserved.Error.Error(), "object name reserved for internal use: b_data") {
		t.Fatalf("user CREATE b_data error = %v, want reserved-name error", reserved.Error)
	}
}
