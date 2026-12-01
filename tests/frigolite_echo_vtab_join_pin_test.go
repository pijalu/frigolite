package tests

import (
	"testing"

	"github.com/pijalu/frigolite"
)

// TestSQLiteEchoVtabJoinPin pins tkt3121: two echo virtual tables (proxies
// for shadow tables r1/r2) must join like ordinary tables — the vtab join
// materialization mirrors the source table's rows and columns.
func TestSQLiteEchoVtabJoinPin(t *testing.T) {
	db, err := frigolite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// The echo module is per-connection registered (register_echo_module
	// parity); it is not part of the default module set.
	db.RegisterEchoModule()
	mustExecSwarm := func(sql string) {
		if r := db.Exec(sql); r.Error != nil {
			t.Fatalf("exec %s: %v", sql, r.Error)
		}
	}
	mustExecSwarm("CREATE TABLE r1(field)")
	mustExecSwarm("CREATE TABLE r2(col PRIMARY KEY, descr)")
	mustExecSwarm("INSERT INTO r1 VALUES('abcd')")
	mustExecSwarm("INSERT INTO r2 VALUES('abcd', 'A nice description')")
	mustExecSwarm("INSERT INTO r2 VALUES('efgh', 'Another description')")
	mustExecSwarm("CREATE VIRTUAL TABLE t1 USING echo(r1)")
	mustExecSwarm("CREATE VIRTUAL TABLE t2 USING echo(r2)")

	r := db.Query("SELECT t1.field, t2.descr FROM t1 INNER JOIN t2 ON t1.field = t2.col ORDER BY t1.field")
	if r.Error != nil {
		t.Fatalf("echo vtab join: %v", r.Error)
	}
	if len(r.Rows) != 1 || r.Rows[0][0] != "abcd" || r.Rows[0][1] != "A nice description" {
		t.Fatalf("got %v, want [[abcd A nice description]]", r.Rows)
	}
}
