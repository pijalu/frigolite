package frigodb

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"
)

func newTestConn(t *testing.T) *frigoliteConn {
	t.Helper()
	c, err := (&frigoliteDriver{}).Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c.(*frigoliteConn)
}

func TestDriverConnDirectMethods(t *testing.T) {
	c := newTestConn(t)

	if _, err := c.Prepare("SELECT 1"); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if !c.IsValid() {
		t.Fatal("open connection must be valid")
	}
	if err := c.ResetSession(context.Background()); err != nil {
		t.Fatalf("ResetSession: %v", err)
	}

	// Begin (non-context) and BeginTx both drive BEGIN; commit and rollback
	// through the concrete Tx type to cover their happy and done paths.
	tx, err := c.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := tx.Commit(); err == nil {
		t.Error("second Commit must fail")
	}
	if err := tx.Rollback(); err == nil {
		t.Error("Rollback after Commit must fail")
	}

	tx2, err := c.BeginTx(context.Background(), driver.TxOptions{})
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if err := tx2.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if err := tx2.Rollback(); err == nil {
		t.Error("second Rollback must fail")
	}

	// ExecContext / QueryContext with named arguments interpolate in place.
	named := []driver.NamedValue{{Ordinal: 1, Value: int64(7)}}
	if _, err := c.ExecContext(context.Background(), "CREATE TABLE t (x INTEGER)", nil); err != nil {
		t.Fatalf("ExecContext create: %v", err)
	}
	res, err := c.ExecContext(context.Background(), "INSERT INTO t VALUES (?)", named)
	if err != nil {
		t.Fatalf("ExecContext insert: %v", err)
	}
	if affected, err := res.RowsAffected(); err != nil || affected < 1 {
		t.Errorf("RowsAffected = (%d, %v)", affected, err)
	}
	if _, err := res.LastInsertId(); err != nil {
		t.Errorf("LastInsertId: %v", err)
	}

	rows, err := c.QueryContext(context.Background(), "SELECT x FROM t WHERE x = ?", named)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil || dest[0] != int64(7) {
		t.Errorf("rows.Next = (%v, %v)", dest, err)
	}
	if err := rows.Next(dest); err == nil {
		t.Error("rows.Next past end must return io.EOF")
	}
	rows.Close()
}

func TestDriverStmtDirectMethods(t *testing.T) {
	c := newTestConn(t)
	if _, err := c.ExecContext(context.Background(), "CREATE TABLE t (x INTEGER)", nil); err != nil {
		t.Fatal(err)
	}

	stmt, err := c.Prepare("INSERT INTO t VALUES (?)")
	if err != nil {
		t.Fatal(err)
	}
	concrete := stmt.(*frigoliteStmt)
	if n := concrete.NumInput(); n != 1 {
		t.Errorf("NumInput = %d, want 1", n)
	}
	if _, err := concrete.Exec([]driver.Value{int64(11)}); err != nil {
		t.Fatalf("Stmt.Exec: %v", err)
	}
	if err := concrete.Close(); err != nil {
		t.Errorf("Stmt.Close: %v", err)
	}
	if n := (&frigoliteStmt{query: "SELECT 1"}).NumInput(); n != -1 {
		t.Errorf("NumInput without placeholders = %d, want -1", n)
	}

	qstmt, err := c.Prepare("SELECT x FROM t WHERE x = ?")
	if err != nil {
		t.Fatal(err)
	}
	qconcrete := qstmt.(*frigoliteStmt)
	rows, err := qconcrete.Query([]driver.Value{int64(11)})
	if err != nil {
		t.Fatalf("Stmt.Query: %v", err)
	}
	dest := make([]driver.Value, 1)
	if err := rows.Next(dest); err != nil || dest[0] != int64(11) {
		t.Errorf("Stmt.Query row = (%v, %v)", dest, err)
	}

	// Context variants convert NamedValue slices into driver.Values.
	named := []driver.NamedValue{{Ordinal: 1, Value: int64(11)}}
	if _, err := concrete.ExecContext(context.Background(), named); err != nil {
		t.Errorf("Stmt.ExecContext: %v", err)
	}
	if rows, err := qconcrete.QueryContext(context.Background(), named); err != nil || rows == nil {
		t.Errorf("Stmt.QueryContext = (%v, %v)", rows, err)
	}
}

func TestDriverRowsValueConversion(t *testing.T) {
	rows := &frigoliteRows{
		columns: []string{"a"},
		rows: [][]interface{}{
			{nil}, {int64(1)}, {2.5}, {"text"}, {[]byte("blob")}, {true}, {struct{ N int }{3}},
		},
	}
	dest := make([]driver.Value, 1)
	wants := []interface{}{nil, int64(1), 2.5, "text", []byte("blob"), true, "{3}"}
	for i, want := range wants {
		if err := rows.Next(dest); err != nil {
			t.Fatalf("row %d: %v", i, err)
		}
		if want == nil {
			if dest[0] != nil {
				t.Errorf("row %d = %v, want nil", i, dest[0])
			}
		} else if w, ok := want.([]byte); ok {
			if string(dest[0].([]byte)) != string(w) {
				t.Errorf("row %d = %v, want %q", i, dest[0], w)
			}
		} else if dest[0] != want {
			t.Errorf("row %d = %v, want %v", i, dest[0], want)
		}
	}
	if err := rows.Next(dest); err == nil {
		t.Error("past-end Next must error")
	}
	if cols := rows.Columns(); len(cols) != 1 || cols[0] != "a" {
		t.Errorf("Columns = %v", cols)
	}
}

func TestInterpolateArgsStateMachine(t *testing.T) {
	cases := []struct {
		query string
		args  []driver.NamedValue
		want  string
	}{
		{"SELECT ?", []driver.NamedValue{{Ordinal: 1, Value: int64(3)}}, "SELECT 3"},
		{"SELECT $2, ?", []driver.NamedValue{{Ordinal: 1, Value: int64(9)}, {Ordinal: 2, Value: "x"}}, "SELECT 'x', 9"},
		{"SELECT '?' , ?", []driver.NamedValue{{Ordinal: 1, Value: int64(4)}}, "SELECT '?' , 4"},
		{"SELECT ? -- ?\nFROM t", []driver.NamedValue{{Ordinal: 1, Value: int64(5)}}, "SELECT 5 -- ?\nFROM t"},
		{"SELECT ? /* ? */ FROM t", []driver.NamedValue{{Ordinal: 1, Value: int64(6)}}, "SELECT 6 /* ? */ FROM t"},
		{"SELECT 'it''s ?', ?", []driver.NamedValue{{Ordinal: 1, Value: "z"}}, "SELECT 'it''s ?', 'z'"},
		{"SELECT ?", nil, "SELECT ?"},
	}
	for _, tc := range cases {
		got, err := interpolateArgs(tc.query, tc.args)
		if err != nil || got != tc.want {
			t.Errorf("interpolateArgs(%q) = (%q, %v), want (%q, nil)", tc.query, got, err, tc.want)
		}
	}
	if _, err := interpolateArgs("SELECT ?", []driver.NamedValue{{Ordinal: 2, Value: int64(1)}}); err == nil {
		t.Error("missing ? argument must error")
	}
	if _, err := interpolateArgs("SELECT $1", []driver.NamedValue{{Ordinal: 2, Value: int64(1)}}); err == nil {
		t.Error("missing $N argument must error")
	}
}

func TestEscapeSQLAndInterpolateValues(t *testing.T) {
	cases := []struct {
		val  driver.Value
		want string
	}{
		{nil, "NULL"},
		{int64(-5), "-5"},
		{1.5, "1.500000"},
		{true, "1"},
		{false, "0"},
		{"a'b", "'a''b'"},
		{[]byte{0xAB, 0xCD}, "X'abcd'"},
	}
	for _, tc := range cases {
		if got := escapeSQL(tc.val); got != tc.want {
			t.Errorf("escapeSQL(%v) = %q, want %q", tc.val, got, tc.want)
		}
	}
	if got := interpolateValues("SELECT ?, ?", []driver.Value{int64(1), "x"}); got != "SELECT 1, 'x'" {
		t.Errorf("interpolateValues = %q", got)
	}
	if got := interpolateValues("SELECT ?", nil); got != "SELECT ?" {
		t.Errorf("interpolateValues without args = %q", got)
	}
}

func TestDriverClosedConnectionErrors(t *testing.T) {
	c := newTestConn(t)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if c.IsValid() {
		t.Error("closed connection must be invalid")
	}
	if _, err := c.Prepare("SELECT 1"); err == nil {
		t.Error("Prepare on closed connection must error")
	}
	if err := c.Ping(context.Background()); err == nil {
		t.Error("Ping on closed connection must error")
	}
	if _, err := c.Begin(); err == nil {
		t.Error("Begin on closed connection must error")
	}
	if _, err := c.BeginTx(context.Background(), driver.TxOptions{}); err == nil {
		t.Error("BeginTx on closed connection must error")
	}
	if _, err := c.ExecContext(context.Background(), "SELECT 1", nil); err == nil {
		t.Error("ExecContext on closed connection must error")
	}
	if _, err := c.QueryContext(context.Background(), "SELECT 1", nil); err == nil {
		t.Error("QueryContext on closed connection must error")
	}
	stmt := &frigoliteStmt{conn: c, query: "SELECT 1"}
	if _, err := stmt.Exec(nil); err == nil {
		t.Error("Stmt.Exec on closed connection must error")
	}
	if _, err := stmt.Query(nil); err == nil {
		t.Error("Stmt.Query on closed connection must error")
	}
}

func TestCopySQLRuns(t *testing.T) {
	var b strings.Builder
	if got := copyStringLiteral("'ab''cd'x", &b, 0); got != 8 || b.String() != "'ab''cd'" {
		t.Errorf("copyStringLiteral = (%d, %q)", got, b.String())
	}
	b.Reset()
	if got := copyLineComment("-- hi\nSELECT", &b, 0); got != 5 || b.String() != "-- hi" {
		t.Errorf("copyLineComment = (%d, %q)", got, b.String())
	}
	b.Reset()
	if got := copyMultiLineComment("/* a */SELECT", &b, 0); got != 7 || b.String() != "/* a */" {
		t.Errorf("copyMultiLineComment = (%d, %q)", got, b.String())
	}
	b.Reset()
	if got := copyMultiLineComment("/* unclosed", &b, 0); got != len("/* unclosed")-1 {
		t.Errorf("unterminated comment = %d, want %d", got, len("/* unclosed")-1)
	}
}
