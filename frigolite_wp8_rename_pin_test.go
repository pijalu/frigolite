package frigolite

import (
	"strings"
	"testing"
)

// TestNativeAlterRenameEmptyIn pins altertab3's two empty-IN rename rules:
// a bare column operand of an empty IN list is left alone, but a column
// nested in a function operand of the same empty IN list is renamed.
func TestNativeAlterRenameEmptyIn(t *testing.T) {
	t.Run("bare-column-in-view", func(t *testing.T) {
		db, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, sql := range []string{
			"CREATE TABLE t1(a, b, c, d)",
			"CREATE VIEW v1 AS SELECT * FROM t1 WHERE a=1 OR (b IN ())",
			"ALTER TABLE t1 RENAME b TO bbb",
		} {
			if r := db.Exec(sql); r.Error != nil {
				t.Fatalf("%s: %v", sql, r.Error)
			}
		}
		r := db.Query("SELECT sql FROM sqlite_master WHERE name='v1'")
		if r.Error != nil {
			t.Fatal(r.Error)
		}
		got := flattenResult("", r)
		want := "CREATE VIEW v1 AS SELECT * FROM t1 WHERE a=1 OR (b IN ())"
		if got != want {
			t.Fatalf("view SQL:\n got: %s\nwant: %s", got, want)
		}
	})

	t.Run("function-in-index", func(t *testing.T) {
		db, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, sql := range []string{
			"CREATE TABLE t2(c0)",
			"CREATE INDEX i2 ON t2((LIKELIHOOD(c0, 1.0) IN ()))",
			"ALTER TABLE t2 RENAME COLUMN c0 TO c1",
		} {
			if r := db.Exec(sql); r.Error != nil {
				t.Fatalf("%s: %v", sql, r.Error)
			}
		}
		r := db.Query("SELECT sql FROM sqlite_master WHERE name='i2'")
		if r.Error != nil {
			t.Fatal(r.Error)
		}
		got := strings.TrimSpace(flattenResult("", r))
		if !strings.Contains(got, "LIKELIHOOD(c1, 1.0)") {
			t.Fatalf("index SQL did not rename nested column: %s", got)
		}
	})
}
