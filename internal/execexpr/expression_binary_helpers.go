package execexpr

import (
	"strings"

	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/util"
)

// isBooleanLiteralOp handles `expr IS TRUE/FALSE` where the name resolves no
// column: the bare literal is the comparison's right side (SQLite's IS-TRUE
// idiom). A resolving column keeps the ordinary IS semantics.
func (ev *Evaluator) isBooleanLiteralOp(v *sql.BinaryOp, row Row) (interface{}, bool, error) {
	if v.Operator != "IS" && v.Operator != "IS NOT" {
		return nil, false, nil
	}
	truth, ok := v.Right.(*sql.ColumnRef)
	if !ok || truth.Table != "" || !isBooleanLiteralName(truth.Name) {
		return nil, false, nil
	}
	if _, resolvesColumn := ev.rowLookupUnqualified(truth.Name, row); resolvesColumn {
		return nil, false, nil
	}
	left, err := ev.evalExprWithCollation(v.Left, row)
	if err != nil {
		return nil, true, err
	}
	matches := ToBool(util.UnwrapColumnValue(left)) == strings.EqualFold(truth.Name, "TRUE")
	if v.Operator == "IS NOT" {
		matches = !matches
	}
	return boolToInt(matches), true, nil
}

// binaryOperands evaluates both sides of a binary operator.
func (ev *Evaluator) binaryOperands(v *sql.BinaryOp, row Row) (left, right interface{}, err error) {
	left, err = ev.evalExprWithCollation(v.Left, row)
	if err != nil {
		return nil, nil, err
	}
	right, err = ev.evalExprWithCollation(v.Right, row)
	if err != nil {
		return nil, nil, err
	}
	return left, right, nil
}

// arithmeticFastPath computes bare-numeric + - * / % directly, bypassing the
// generic preamble stages that are provable no-ops for those operands.
func (ev *Evaluator) arithmeticFastPath(v *sql.BinaryOp, row Row) (interface{}, bool, error) {
	if !arithFastOps(v.Operator) {
		return nil, false, nil
	}
	left, right, err := ev.binaryOperands(v, row)
	if err != nil {
		return nil, true, err
	}
	if res, ok := fastNumericBinary(v.Operator, left, right); ok {
		return res, true, nil
	}
	res, err := ev.evalBinaryOpResolved(v, row, left, right)
	return res, true, err
}
