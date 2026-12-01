package tests

import . "github.com/pijalu/frigolite"

import (
	"fmt"
	"testing"

	"github.com/pijalu/frigolite/internal/vtab"
)

// TestNativeFTS4RowidOrderBy pins fts3sort: an FTS4 index's natural docid
// direction must not override an explicit rowid ORDER BY direction.
func TestNativeFTS4RowidOrderBy(t *testing.T) {
	for _, param := range []string{"", "order=asc", "order=desc"} {
		db, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		ddl := "CREATE VIRTUAL TABLE t1 USING fts4(" + param + ")"
		if r := db.Exec(ddl); r.Error != nil {
			t.Fatal(r.Error)
		}
		for _, doc := range []string{"aa bb", "aa cc", "bb cc"} {
			if r := db.Exec("INSERT INTO t1 VALUES('" + doc + "')"); r.Error != nil {
				t.Fatal(r.Error)
			}
		}

		cases := []struct {
			sql  string
			want string
		}{
			{"SELECT docid FROM t1 WHERE t1 MATCH 'aa' ORDER BY rowid ASC", "1 2"},
			{"SELECT docid FROM t1 WHERE t1 MATCH 'aa' ORDER BY rowid DESC", "2 1"},
			{"SELECT docid FROM t1 ORDER BY rowid ASC", "1 2 3"},
			{"SELECT docid FROM t1 ORDER BY rowid DESC", "3 2 1"},
		}
		for _, tc := range cases {
			r := db.Query(tc.sql)
			if r.Error != nil {
				t.Fatal(r.Error)
			}
			got := ftsPinDocIDs(r.Rows)
			if got != tc.want {
				t.Errorf("%s %q: got %q want %q", param, tc.sql, got, tc.want)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func ftsPinDocIDs(rows [][]interface{}) string {
	out := ""
	for i, row := range rows {
		if i > 0 {
			out += " "
		}
		out += fmt.Sprint(row[0])
	}
	return out
}

// TestNativeFTS3MatchInfoUnmatchedAnd pins fts3matchinfo 11.x: a phrase inside
// an AND branch that does not match the current row reports zero local hits
// for 'y' and 'b', even when the row matched another OR branch.
func TestNativeFTS3MatchInfoUnmatchedAnd(t *testing.T) {
	vtab.TclVarSet("sqlite_fts3_enable_parentheses", "", "1")
	defer vtab.TclVarSet("sqlite_fts3_enable_parentheses", "", "")

	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	docs := [][2]string{
		{"c d a c d d", "e a g b d a"},
		{"c c g a e b", "c g d g e c"},
		{"b e f d e g", "b a c b c g"},
		{"a c f f g d", "d b f d e g"},
		{"g a c f c f", "d g g b c c"},
		{"g a c e b b", "d b f b g g"},
		{"f d a a f c", "e e a d c f"},
		{"a c b b g f", "a b a e d f"},
		{"b a f e c c", "f d b b a b"},
		{"f d c e a c", "f a f a a f"},
	}
	if r := db.Exec("CREATE VIRTUAL TABLE tt USING fts3(x, y)"); r.Error != nil {
		t.Fatal(r.Error)
	}
	for _, d := range docs {
		sql := fmt.Sprintf("INSERT INTO tt VALUES('%s', '%s')", d[0], d[1])
		if r := db.Exec(sql); r.Error != nil {
			t.Fatal(r.Error)
		}
	}

	r := db.Query("SELECT rowid, hex(matchinfo(tt,'y')), hex(matchinfo(tt,'b')) FROM tt WHERE tt MATCH 'a OR (a AND b)' ORDER BY rowid")
	if r.Error != nil {
		t.Fatal(r.Error)
	}
	want := map[int64][2]string{
		7:  {"020000000100000000000000000000000000000000000000", "030000000000000000000000"},
		10: {"010000000300000000000000000000000000000000000000", "030000000000000000000000"},
	}
	for _, row := range r.Rows {
		id, ok := row[0].(int64)
		if !ok {
			t.Fatalf("rowid has type %T", row[0])
		}
		expect, pinned := want[id]
		if !pinned {
			continue
		}
		gotY := fmt.Sprint(row[1])
		gotB := fmt.Sprint(row[2])
		if gotY != expect[0] || gotB != expect[1] {
			t.Errorf("row %d matchinfo y=%s b=%s, want y=%s b=%s", id, gotY, gotB, expect[0], expect[1])
		}
	}
}
