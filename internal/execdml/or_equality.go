package execdml

import "github.com/pijalu/frigolite/internal/sql"

// extractNullEquality recognises `col IS NULL` in either AST form as an index
// equality on NULL (no affinity applies, SQLite serves it with an index seek).
func extractNullEquality(expr sql.Expr) (string, bool) {
	if isNull, ok := expr.(*sql.IsNull); ok {
		return columnRefName(isNull.Operand)
	}
	b, ok := expr.(*sql.BinaryOp)
	if !ok || b.Operator != "IS" {
		return "", false
	}
	if _, isNull := b.Right.(*sql.NullLit); !isNull {
		return "", false
	}
	return columnRefName(b.Left)
}

// equalityWithColumn evaluates the constant side of a `col=value` term. A NULL
// constant ("col = NULL") is never true in SQL, so it stays residual rather
// than becoming an index constraint (the prefix matcher's nil Val means
// "col IS NULL", which has different semantics).
func (e *DMLExecutor) equalityWithColumn(col string, valueExpr sql.Expr, aff bool, outerCols map[string]bool) (string, interface{}, bool, bool) {
	val, ok := e.evalConstExpr(valueExpr, outerCols)
	if !ok || val == nil {
		return "", nil, false, false
	}
	return col, val, aff, true
}
