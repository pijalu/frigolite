// Package execquery: transitive index constraints across join equalities.
package execquery

import (
	"strings"

	"github.com/pijalu/frigolite/internal/sql"
)

// columnEquality is one cross-table column equality: table a's aCol equals
// table b's bCol (a and b index the FROM list).
type columnEquality struct {
	a, b       int
	aCol, bCol string
}

// constantComparison is one `<table>.<col> <op> <constant>` predicate.
type constantComparison struct {
	table    int
	col      string
	op       string
	constant interface{}
}

// transitiveConstantRefs derives the extra index constraints a loop can apply
// through an equality to another table's column that is itself compared with a
// constant: with `t1.id = t2.id AND t2.id > 999` the t1 loop may apply
// `id > 999`, because substituting the equality into the range yields a bound
// that needs no other loop. This is where.c's transitive constraint
// (whereScan walks the WO_EQUIV equivalence class of the column and picks up
// the partner's terms). Only constant bounds propagate: a bound that is itself
// another table's column stays dependent on that loop and is left to
// joinSatisfiedRefFilter.
//
// A ref is derived once per index that holds the equivalent column, since
// otherwise the constraint attaches only to the column's first matching index
// (rowvalue 34.5: t1.id is an INTEGER PRIMARY KEY, but the loop uses the
// covering index t1a(a,id) and must report the derived `id>?` there too).
func (e *SelectEngine) transitiveConstantRefs(tableName string, where sql.Expr, tables []queryTable) []indexedRef {
	own := joinTableIndex(tables, tableName)
	if own < 0 || len(tables) < 2 {
		return nil
	}
	eqs := e.columnEqualities(where, tables)
	if len(eqs) == 0 {
		return nil
	}
	consts := e.constantComparisons(where, tables)
	var derived []indexedRef
	for _, eq := range eqs {
		var ownCol, otherCol string
		var otherTable int
		switch own {
		case eq.a:
			ownCol, otherCol, otherTable = eq.aCol, eq.bCol, eq.b
		case eq.b:
			ownCol, otherCol, otherTable = eq.bCol, eq.aCol, eq.a
		default:
			continue
		}
		for _, cc := range consts {
			if cc.table != otherTable || !strings.EqualFold(cc.col, otherCol) {
				continue
			}
			for _, idx := range e.indexTokensForColumn(tableName, ownCol, where) {
				derived = append(derived, indexedRef{
					indexName: idx,
					colName:   ownCol,
					constant:  cc.constant,
					op:        cc.op,
				})
			}
		}
	}
	return derived
}

// columnEqualities returns every `A.x = B.y` predicate whose operands resolve
// to two different FROM tables.
func (e *SelectEngine) columnEqualities(where sql.Expr, tables []queryTable) []columnEquality {
	var out []columnEquality
	_ = walkExpr(where, func(x sql.Expr) {
		bin, ok := x.(*sql.BinaryOp)
		if !ok || (bin.Operator != "=" && bin.Operator != "==") {
			return
		}
		left, lok := bin.Left.(*sql.ColumnRef)
		right, rok := bin.Right.(*sql.ColumnRef)
		if !lok || !rok {
			return
		}
		li := e.resolveJoinTable(tables, left)
		ri := e.resolveJoinTable(tables, right)
		if li < 0 || ri < 0 || li == ri {
			return
		}
		out = append(out, columnEquality{a: li, b: ri, aCol: left.Name, bCol: right.Name})
	})
	return out
}

// constantComparisons returns every `<table>.<col> <op> <constant>` predicate,
// with the operator normalized to the column's side (5 < t2.id is t2.id > 5).
func (e *SelectEngine) constantComparisons(where sql.Expr, tables []queryTable) []constantComparison {
	var out []constantComparison
	_ = walkExpr(where, func(x sql.Expr) {
		bin, ok := x.(*sql.BinaryOp)
		if !ok {
			return
		}
		col, op, constant := comparisonColumnAndConstant(bin)
		if col == nil || constant == nil {
			return
		}
		ti := e.resolveJoinTable(tables, col)
		if ti < 0 {
			return
		}
		out = append(out, constantComparison{table: ti, col: col.Name, op: op, constant: constant})
	})
	return out
}

// comparisonColumnAndConstant splits a comparison into its column side, the
// operator oriented towards that column, and the constant other side.
func comparisonColumnAndConstant(bin *sql.BinaryOp) (*sql.ColumnRef, string, interface{}) {
	if col, ok := bin.Left.(*sql.ColumnRef); ok {
		if v := extractConst(bin.Right); v != nil {
			return col, bin.Operator, v
		}
		return nil, "", nil
	}
	col, ok := bin.Right.(*sql.ColumnRef)
	if !ok {
		return nil, "", nil
	}
	v := extractConst(bin.Left)
	if v == nil {
		return nil, "", nil
	}
	return col, flipComparisonOp(bin.Operator), v
}

// joinTableIndex resolves a FROM term by its display (alias) or real name.
func joinTableIndex(tables []queryTable, name string) int {
	for i := range tables {
		if strings.EqualFold(tables[i].real, name) || strings.EqualFold(tables[i].display, name) {
			return i
		}
	}
	return -1
}

// indexTokensForColumn returns every planner index token of the table whose
// key columns include colName at ANY position, including the rowid aliases
// ("INTEGER PRIMARY KEY" / "PRIMARY KEY"). A derived (transitive) constraint
// must be offered to each of them: the loop picks one index and lists the
// constraints belonging to it.
func (e *SelectEngine) indexTokensForColumn(tableName, colName string, where sql.Expr) []string {
	base := e.findIndexOnColumn(tableName, colName)
	tokens := []string{}
	if base != "" {
		tokens = append(tokens, base)
	}
	entries, err := e.ctx.Schema().GetEntries("")
	if err != nil {
		return tokens
	}
	for _, entry := range entries {
		if entry.Type != "index" || entry.TblName != tableName {
			continue
		}
		if !indexEntryContains(e.indexEntryColumns(entry), colName) {
			continue
		}
		if where != nil && !e.partialIndexImplied(entry, where) {
			continue
		}
		token := indexLookupToken(entry.Name)
		if token != base {
			tokens = append(tokens, token)
		}
	}
	return tokens
}
