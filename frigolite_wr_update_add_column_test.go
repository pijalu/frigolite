package frigolite_test

import (
	"testing"

	"github.com/pijalu/frigolite"
)

// TestNativeWithoutRowidUpdateAfterAddColumn pins UPDATE on a WITHOUT ROWID
// table whose existing rows predate an ALTER TABLE ADD COLUMN. SQLite stores
// added columns as metadata only, so the UPDATE must find old rows by PRIMARY
// KEY rather than by an encoded record that includes the new field.
// Oracle: sqlite3 3.54.0.
func TestNativeWithoutRowidUpdateAfterAddColumn(t *testing.T) {
	db, err := frigolite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, sqlText := range []string{
		"CREATE TABLE t1(id ANY PRIMARY KEY, a,b,c) WITHOUT ROWID",
		"INSERT INTO t1(id,a,b,c) VALUES(1,'In_the_beginning_was_the_Word',1,1),(2,'and_the_Word_was_with_God',1,2),(3,'and_the_Word_was_God',1,3),(4,'The_same_was_in_the_beginning_with_God',2,1),(5,'All_things_were_made_by_him',3,1),(6,'and_without_him_was_not_any_thing_made_that_was_made',3,2)",
		"CREATE INDEX t1a1 ON t1(substr(a,1,12))",
		"ALTER TABLE t1 ADD COLUMN d",
		"UPDATE t1 SET d=length(a)",
	} {
		if res := db.Exec(sqlText); res.Error != nil {
			t.Fatalf("%s: %v", sqlText, res.Error)
		}
	}
	res := db.Query("SELECT id,d FROM t1 ORDER BY id")
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if got, want := flattenUpsertIdentityRows(res.Rows), "1 29 | 2 25 | 3 20 | 4 38 | 5 27 | 6 52"; got != want {
		t.Fatalf("rows got [%s], want [%s]", got, want)
	}
	res = db.Query("PRAGMA integrity_check")
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if got := flattenUpsertIdentityRows(res.Rows); got != "ok" {
		t.Fatalf("integrity_check got [%s], want ok", got)
	}
}
