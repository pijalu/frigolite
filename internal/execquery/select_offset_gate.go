// Per-row payload-offset capture gating: the scan's SetScanRowOffsets and
// the batch path's PayloadOffset decode exist solely for sqlite_offset()'s
// OP_Offset (func6.test). A statement that never references the function
// has no reader for the captured offsets, so both per-row costs are skipped
// (the offsets are answered NULL either way — ScanRowOffsets' ok=false
// contract).

package execquery

import (
	"strings"

	"github.com/pijalu/frigolite/internal/sql"
)

// statementUsesOffsetFunc reports whether s references sqlite_offset() in
// any evaluated expression (output columns, WHERE, GROUP BY, HAVING, ORDER
// BY, LIMIT/OFFSET). Subqueries count as uses without descending: their
// rows are evaluated by their own scan, and a correlated scalar subquery in
// a hot scan shape is rare enough to give up the skip for.
func statementUsesOffsetFunc(s *sql.SelectStmt) bool {
	if s == nil {
		return false
	}
	for _, col := range s.Columns {
		if exprHasOffsetFunc(col.Expr) {
			return true
		}
	}
	if exprHasOffsetFunc(s.Where) {
		return true
	}
	for _, g := range s.GroupBy {
		if exprHasOffsetFunc(g) {
			return true
		}
	}
	if s.Having != nil && exprHasOffsetFunc(s.Having) {
		return true
	}
	for _, ob := range s.OrderBy {
		if exprHasOffsetFunc(ob.Expr) {
			return true
		}
	}
	if exprHasOffsetFunc(s.Limit) || exprHasOffsetFunc(s.Offset) {
		return true
	}
	return false
}

// exprHasOffsetFunc walks one expression for a sqlite_offset() call. The
// walk covers every sql.Expr node shape; subqueries and EXISTS count as
// uses without descending.
func exprHasOffsetFunc(expr sql.Expr) bool {
	switch v := expr.(type) {
	case nil:
		return false
	case *sql.FuncCall:
		if strings.EqualFold(v.Name, "sqlite_offset") {
			return true
		}
		for _, a := range v.Args {
			if exprHasOffsetFunc(a) {
				return true
			}
		}
		return false
	case *sql.BinaryOp:
		return exprHasOffsetFunc(v.Left) || exprHasOffsetFunc(v.Right)
	case *sql.UnaryOp:
		return exprHasOffsetFunc(v.Operand)
	case *sql.ParenExpr:
		return exprHasOffsetFunc(v.Expr)
	case *sql.InList:
		if exprHasOffsetFunc(v.Operand) {
			return true
		}
		for _, item := range v.List {
			if exprHasOffsetFunc(item) {
				return true
			}
		}
		return false
	case *sql.Between:
		return exprHasOffsetFunc(v.Operand) || exprHasOffsetFunc(v.Low) || exprHasOffsetFunc(v.High)
	case *sql.CaseExpr:
		if exprHasOffsetFunc(v.Operand) || exprHasOffsetFunc(v.Else) {
			return true
		}
		for _, w := range v.Whens {
			if exprHasOffsetFunc(w.When) || exprHasOffsetFunc(w.Then) {
				return true
			}
		}
		return false
	case *sql.CastExpr:
		return exprHasOffsetFunc(v.Operand)
	case *sql.IsNull:
		return exprHasOffsetFunc(v.Operand)
	case *sql.IsNotNull:
		return exprHasOffsetFunc(v.Operand)
	case *sql.IsTrue:
		return exprHasOffsetFunc(v.Operand)
	case *sql.IsFalse:
		return exprHasOffsetFunc(v.Operand)
	case *sql.IsDistinctFrom:
		return exprHasOffsetFunc(v.Left) || exprHasOffsetFunc(v.Right)
	case *sql.IsNotDistinctFrom:
		return exprHasOffsetFunc(v.Left) || exprHasOffsetFunc(v.Right)
	case *sql.RowValue:
		for _, item := range v.Values {
			if exprHasOffsetFunc(item) {
				return true
			}
		}
		return false
	case *sql.RaiseExpr:
		return exprHasOffsetFunc(v.Message)
	case *sql.Subquery, *sql.ExistsExpr:
		return true
	default:
		return false
	}
}
