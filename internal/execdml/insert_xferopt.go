// SPDX-License-Identifier: GPL-3.0-or-later
package execdml

import (
	"strings"

	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/value"
)

// xferOptimizationApplies mirrors insert.c's xferOptimization DECISION (the
// function's full contract as far as the corpus sees it: insert4.test
// asserts sqlite3_xferopt_count, which SQLite increments right after these
// checks pass — insert.c:3235). The btree-transfer fast path itself changes
// no observable result, only speed; it is the queued F-lane lever.
//
// The rules, in the C's order:
//
//	no WITH anywhere; dest not virtual; exactly one FROM term, no subquery;
//	no WHERE/ORDER BY/GROUP BY/HAVING/LIMIT; not a compound SELECT; not
//	DISTINCT; the result set is exactly "*"; src resolves to an ordinary
//	table (not a view/vtab) and a different one; both have (or lack) a
//	rowid; same column count; same IPK ordinal; STRICT cannot feed STRICT;
//	per column: equal affinity, equal collation, dest NOT NULL implies src
//	NOT NULL, equal defaults (from the second column on), equal
//	generated-column parity (and expressions); every dest index has a
//	compatible src index (xferCompatibleIndex); equal CHECK constraints;
//	dest has no FK constraints (when FK enforcement is on).
func (e *DMLExecutor) xferOptimizationApplies(tableEntry *schema.Entry, colDefs []sql.ColumnDef, s *sql.InsertStmt) bool {
	if s == nil || s.Select == nil {
		return false
	}
	sel := s.Select
	if !xferSelectShapeOK(tableEntry, s, sel) {
		return false
	}
	srcEntry, srcTable, ok := e.xferSourceTable(tableEntry, sel)
	if !ok {
		return false
	}
	destTable := parseCreateTableForConstraints(tableEntry.SQL)
	if destTable == nil {
		return false
	}
	if !xferTableParityOK(tableEntry, srcEntry, destTable, srcTable, colDefs) {
		return false
	}
	if !e.xferColumnsCompatible(colDefs, srcTable.Columns) {
		return false
	}
	if !e.destIndexesCompatible(tableEntry.Name, srcEntry.Name, colDefs, srcTable.Columns) {
		return false
	}
	if !e.xferChecksCompatible(destTable, srcTable) {
		return false
	}
	// Destination FK constraints only block the transfer when FK
	// enforcement is ON (insert.c: `db->flags & SQLITE_ForeignKeys`).
	if e.ctx.ForeignKeys() && !xferFKConstraintsOK(destTable, colDefs) {
		return false
	}
	return true
}

// xferSelectShapeOK reports whether the INSERT's SELECT has the shape
// xferOptimization accepts: no CTEs, no virtual destination, one plain FROM
// term, no filtering/clause, one bare "*" result column and no RETURNING.
func xferSelectShapeOK(tableEntry *schema.Entry, s *sql.InsertStmt, sel *sql.SelectStmt) bool {
	return xferCTEsOK(s, sel) &&
		xferSelectFromOK(tableEntry, sel) &&
		xferNoClausesOK(sel) &&
		xferNoCompoundsOK(s, sel) &&
		xferStarResultOK(sel)
}

// xferCTEsOK rejects a WITH clause on either the INSERT or its SELECT.
func xferCTEsOK(s *sql.InsertStmt, sel *sql.SelectStmt) bool {
	return len(s.CTEs) == 0 && len(sel.CTEs) == 0
}

// xferSelectFromOK requires a virtual-table-free destination and one plain
// FROM term with no subquery or join.
func xferSelectFromOK(tableEntry *schema.Entry, sel *sql.SelectStmt) bool {
	if strings.Contains(strings.ToUpper(tableEntry.SQL), " USING ") {
		return false
	}
	return sel.From.Name != "" && sel.From.Subquery == nil && len(sel.Joins) == 0
}

// xferNoClausesOK rejects filtering, grouping, ordering and slicing clauses.
func xferNoClausesOK(sel *sql.SelectStmt) bool {
	return sel.Where == nil && sel.OrderBy == nil && sel.GroupBy == nil &&
		sel.Having == nil && sel.Limit == nil && sel.Offset == nil
}

// xferNoCompoundsOK rejects compound/distinct/VALUES selects and RETURNING.
func xferNoCompoundsOK(s *sql.InsertStmt, sel *sql.SelectStmt) bool {
	return sel.Union == nil && sel.SetOp == 0 && !sel.Distinct &&
		!sel.ValuesChain && !s.HasReturning
}

// xferStarResultOK requires the result set to be exactly one bare "*".
func xferStarResultOK(sel *sql.SelectStmt) bool {
	if len(sel.Columns) != 1 {
		return false
	}
	star, ok := sel.Columns[0].Expr.(*sql.ColumnRef)
	return ok && star.Name == "*" && star.Table == ""
}

// xferSourceTable resolves the SELECT's FROM term to an ordinary table and
// returns its parsed definition. It rejects self-transfers.
func (e *DMLExecutor) xferSourceTable(tableEntry *schema.Entry, sel *sql.SelectStmt) (*schema.Entry, *sql.CreateTableStmt, bool) {
	srcEntry, err := e.ctx.Schema().FindTable(sel.From.Name)
	if err != nil || srcEntry == nil || srcEntry.Type != schema.TypeTable {
		return nil, nil, false
	}
	if srcEntry.RootPage == tableEntry.RootPage && srcEntry.Name == tableEntry.Name {
		return nil, nil, false
	}
	srcTable := parseCreateTableForConstraints(srcEntry.SQL)
	if srcTable == nil {
		return nil, nil, false
	}
	return srcEntry, srcTable, true
}

// xferTableParityOK checks column count, INTEGER PRIMARY KEY ordinal,
// rowid-ness and STRICT compatibility between destination and source.
func xferTableParityOK(tableEntry, srcEntry *schema.Entry, destTable, srcTable *sql.CreateTableStmt, colDefs []sql.ColumnDef) bool {
	return len(colDefs) == len(srcTable.Columns) &&
		integerPrimaryKeyOrdinal(colDefs) == integerPrimaryKeyOrdinal(srcTable.Columns) &&
		tableIsWithoutRowid(tableEntry.SQL) == tableIsWithoutRowid(srcEntry.SQL) &&
		!(destTable.Strict && !srcTable.Strict)
}

// integerPrimaryKeyOrdinal returns the ordinal of the INTEGER PRIMARY KEY
// column, or -1 when none exists. Multiple matches keep the last, matching
// the original scan.
func integerPrimaryKeyOrdinal(cols []sql.ColumnDef) int {
	ordinal := -1
	for i := range cols {
		c := cols[i]
		if c.PrimaryKey && !c.PKDesc && isIntegerDeclaredType(c.Type) {
			ordinal = i
		}
	}
	return ordinal
}

// xferColumnsCompatible checks the per-column transfer rules.
func (e *DMLExecutor) xferColumnsCompatible(destCols, srcCols []sql.ColumnDef) bool {
	for i := range destCols {
		if !e.xferColumnCompatible(destCols, srcCols, i, destCols[i], srcCols[i]) {
			return false
		}
	}
	return true
}

// xferColumnCompatible applies one column's transfer rules: affinity,
// collation, NOT NULL, generated parity/expressions and (except for the
// rowid alias) equal defaults.
func (e *DMLExecutor) xferColumnCompatible(destCols, srcCols []sql.ColumnDef, i int, d, sCol sql.ColumnDef) bool {
	if value.Affinity(d.Type) != value.Affinity(sCol.Type) {
		return false
	}
	if !strings.EqualFold(d.Collate, sCol.Collate) {
		return false
	}
	if d.NotNull && !sCol.NotNull {
		return false
	}
	if (d.Generated == nil) != (sCol.Generated == nil) {
		return false
	}
	if d.Generated != nil {
		return e.exprsStructurallyEqual(destCols, srcCols, d.Generated, sCol.Generated)
	}
	if i > 0 {
		if (d.Default == nil) != (sCol.Default == nil) {
			return false
		}
		if d.Default != nil {
			return e.exprsStructurallyEqual(destCols, srcCols, d.Default, sCol.Default)
		}
	}
	return true
}

// xferChecksCompatible requires every destination CHECK to have an equal
// source CHECK (ticket #2252); a destination without CHECKs accepts anything.
func (e *DMLExecutor) xferChecksCompatible(destTable, srcTable *sql.CreateTableStmt) bool {
	destChecks := tableChecks(destTable)
	srcChecks := tableChecks(srcTable)
	if len(destChecks) == 0 {
		return true
	}
	if len(destChecks) != len(srcChecks) {
		return false
	}
	for i := range destChecks {
		if !e.exprsStructurallyEqual(destTable.Columns, srcTable.Columns, destChecks[i], srcChecks[i]) {
			return false
		}
	}
	return true
}

// xferFKConstraintsOK reports whether the destination has no FK constraints,
// either table-level or per-column REFERENCES.
func xferFKConstraintsOK(destTable *sql.CreateTableStmt, colDefs []sql.ColumnDef) bool {
	for _, tc := range destTable.Constraints {
		if tc.Type == sql.ConstraintForeignKey {
			return false
		}
	}
	for i := range colDefs {
		if colDefs[i].References != "" {
			return false
		}
	}
	return true
}

// isIntegerDeclaredType reports whether the declared type makes the column
// an INTEGER PRIMARY KEY candidate (exact "INTEGER" per SQLite's rule).
func isIntegerDeclaredType(t string) bool {
	return strings.EqualFold(strings.TrimSpace(t), "INTEGER")
}
