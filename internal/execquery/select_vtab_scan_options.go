package execquery

import (
	"strings"

	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/vtab"
)

// vtabScanOptions builds the materialization options for a FROM-clause
// virtual-table reference: WHERE pushdown plus the LIMIT/OFFSET row cap
// (series.c consumes LIMIT via xBestIndex; an eager materializer must stop
// generating once the cap is reached). The planning fields (OrderBy..)
// populate unconditionally so prepare-time xBestIndex planning
// (BuildVtabIndexInfo — where.c allocateIndexInfo parity) sees the whole
// statement.
func (e *SelectEngine) vtabScanOptions(s *sql.SelectStmt) VtabScanOptions {
	return e.vtabScanOptionsFor(s, s.From.Name, s.From.As)
}

// vtabScanOptionsFor is vtabScanOptions for one FROM term of a multi-table
// statement (a join operand): the column-use list must describe THAT term's
// references, since the materialized instance is that term's table.
func (e *SelectEngine) vtabScanOptionsFor(s *sql.SelectStmt, table, alias string) VtabScanOptions {
	opts := VtabScanOptions{
		Where:          s.Where,
		MaxRows:        -1,
		OrderBy:        s.OrderBy,
		GroupBy:        s.GroupBy,
		Having:         s.Having,
		Distinct:       s.Distinct,
		DistinctCols:   vtabDistinctColumns(s),
		HasAggregate:   e.hasAggregate(s),
		Limit:          s.Limit,
		Offset:         s.Offset,
		RefColumnNames: collectVtabRefColsFor(s, table, alias),
		RefAllColumns:  selectStarCoversQualifier(s, table, alias),
		// Modules may consume operator constraints (omit = 1) while the scan
		// materializes; the residual WHERE is recomputed afterwards.
		ConsumedOperators: map[sql.Expr]bool{},
	}
	// The row cap is only safe for unbounded generator modules (series,
	// wholenumber) whose ValueRangeNarrower bounds the scan; for every other
	// virtual table the LIMIT must apply AFTER residual WHERE filtering and
	// ORDER BY, otherwise pre-filter rows are counted first
	// (amatch1-1.1: fts4aux LIMIT 5 with term>'b' returned pre-filter rows).
	pushdown := false
	if m, ok := e.ctx.VTables().Find(strings.ToLower(s.From.Name)); ok {
		// Only modules declaring unbounded output keep the pushdown; all
		// others (and created-vtab entries) materialize fully so residual
		// WHERE / ORDER BY still apply.
		if lp, declares := m.(vtab.LimitPushdown); declares && lp.NeedsLimitPushdown() {
			pushdown = true
		}
	}
	if !pushdown {
		return opts
	}
	limit, limOK := e.constIntExpr(s.Limit)
	if !limOK || limit < 0 {
		return opts
	}
	opts.MaxRows = limit
	if off, offOK := e.constIntExpr(s.Offset); offOK && off > 0 {
		opts.MaxRows += off
	}
	return opts
}

// collectVtabRefColsFor lists every column name the statement references for
// the FROM term named table/alias: refs whose qualifier is empty or names that
// term (case-insensitive). Names are collected from the select list, WHERE,
// ORDER BY, GROUP BY and HAVING so the planner can intersect them with the
// vtab's declared columns to build colUsed; unresolved names are included
// (they simply never intersect).
//
// The scope is one FROM term, not the statement: the join operands pass their
// own name/alias, because the materialized instance is that term's table.
// Collecting against the statement's first FROM term instead strips every
// column the term itself needs (rtree1-9.2/9.3: `bar b1, bar b2 WHERE
// b1.minX <= b2.maxX` reduced b2 to b1's referenced columns, so b2.maxX read
// NULL and the join returned no rows).
func collectVtabRefColsFor(s *sql.SelectStmt, table, alias string) []string {
	var names []string
	seen := make(map[string]bool)
	add := func(expr sql.Expr) {
		if expr == nil {
			return
		}
		WalkExprFull(expr, func(e2 sql.Expr) {
			cr, ok := e2.(*sql.ColumnRef)
			if !ok || !vtabRefQualifierMatchesName(cr, table, alias) || cr.Name == "*" {
				return
			}
			key := strings.ToLower(cr.Name)
			if seen[key] {
				return
			}
			seen[key] = true
			names = append(names, cr.Name)
		})
	}
	for _, col := range s.Columns {
		add(col.Expr)
	}
	add(s.Where)
	for _, ob := range s.OrderBy {
		add(ob.Expr)
	}
	for _, gb := range s.GroupBy {
		add(gb)
	}
	add(s.Having)
	// A JOIN's ON expression compares this term's columns against the other
	// side, so those columns must be materialized even when the select list
	// never names them (a LEFT JOIN's left term is read before the ON runs).
	for _, j := range s.Joins {
		add(j.On)
	}
	return names
}

// vtabRefQualifierMatchesName reports whether a column reference belongs to
// the FROM term named table/alias (or carries no qualifier at all).
func vtabRefQualifierMatchesName(cr *sql.ColumnRef, table, alias string) bool {
	if cr.Table == "" {
		return true
	}
	return strings.EqualFold(cr.Table, table) || (alias != "" && strings.EqualFold(cr.Table, alias))
}

// selectStarCoversQualifier reports whether the select list projects a
// wildcard for the FROM term named table/alias: a bare `*` or a `t.*` whose
// qualifier matches (both parse to ColumnRef{Name:"*"} — parse rules
// 103/104).
func selectStarCoversQualifier(s *sql.SelectStmt, table, alias string) bool {
	for _, col := range s.Columns {
		cr, ok := col.Expr.(*sql.ColumnRef)
		if ok && cr.Name == "*" && vtabRefQualifierMatchesName(cr, table, alias) {
			return true
		}
	}
	return false
}
