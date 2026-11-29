// This file holds the core expression evaluation engine: literal, column,
// function, CAST, IN, BETWEEN, LIKE, and arithmetic evaluation. It is the
// evaluation half of the former expression.go, split out so that each file
// stays within the repository's complexity and size budgets. Row-value and
// binary-operator evaluation lives in expression_rowvalue.go.
package execexpr

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/pijalu/frigolite/internal/function"
	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/util"
)

func validateFuncArgs(fn *function.Func, f *sql.FuncCall, args []interface{}) error {
	if len(args) < fn.MinArgs || (fn.MaxArgs > 0 && len(args) > fn.MaxArgs) {
		// C's sqlite3WrongNumArgs emits this for EVERY built-in; the name
		// is echoed exactly as written in the SQL (func2-1.2.1 "SUBSTR()",
		// limit-12.1 "replace()").
		return fmt.Errorf("wrong number of arguments to function %s()", f.Name)
	}
	return validateLikelihoodArg(f)
}

// validateLikelihoodArg enforces SQLite's prepare-time likelihood() probability
// check before its argument expression is evaluated.
func validateLikelihoodArg(f *sql.FuncCall) error {
	if strings.EqualFold(f.Name, "LIKELIHOOD") && len(f.Args) == 2 {
		if v, ok := likelihoodConstProb(f.Args[1]); !ok || v < 0.0 || v > 1.0 {
			return fmt.Errorf("second argument to likelihood() must be a constant between 0.0 and 1.0")
		}
	}
	return nil
}

// likelihoodConstProb reports whether expr is a compile-time numeric
// constant (sqlite3ExprIsConstant for the likelihood() check: literal or
// parenthesized literal) and returns its float value.
func likelihoodConstProb(expr sql.Expr) (float64, bool) {
	switch e := expr.(type) {
	case *sql.NumericLit:
		f, err := strconv.ParseFloat(e.Value, 64)
		return f, err == nil
	case *sql.ParenExpr:
		return likelihoodConstProb(e.Expr)
	default:
		return 0, false
	}
}

// evalRenameQuotefix routes sqlite_rename_quotefix through the engine for
// schema access (it resolves double-quoted tokens against table columns).
func (ev *Evaluator) evalRenameQuotefix(args []interface{}) (interface{}, error) {
	if sqlStr, ok := args[1].(string); ok {
		schemaName := ""
		if len(args) >= 1 && args[0] != nil {
			schemaName, _ = args[0].(string)
		}
		return ev.ctx.QuoteFixWithSchema(schemaName, sqlStr), nil
	}
	return "", nil
}

// evalBaseX evaluates base64/base85 with the engine's SQLITE_LIMIT_LENGTH
// check (basexx.c base64()/base85()). The implementation lives in the
// function package; the evaluator supplies the current limit from the engine.
func (ev *Evaluator) evalBaseX(name string, args []interface{}) (interface{}, error) {
	return function.EvalBaseX(name, args[0], ev.ctx.LengthLimit())
}

// evalSQLFunc implements eval(SQL[,SEP]) — run SQL text and return the joined
// result cells (ext/misc/eval.c sqlEvalFunc). NULL SQL returns NULL; the
// default separator is a single space.
func (ev *Evaluator) evalSQLFunc(args []interface{}) (interface{}, error) {
	if len(args) == 0 || args[0] == nil {
		return nil, nil
	}
	sqlStr := function.ValueText(args[0])
	if sqlStr == "" {
		return "", nil
	}
	sep := " "
	if len(args) >= 2 && args[1] != nil {
		sep = function.ValueText(args[1])
	}
	return ev.ctx.EvalExecSQL(sqlStr, sep)
}

// evalScalarMinMax evaluates scalar MIN()/MAX() with two or more arguments:
// NULL propagates (unlike the aggregate forms, which ignore NULLs). String
// comparisons use the function's collating sequence — the FIRST (leftmost)
// argument that yields one, mirroring expr.c's SQLITE_FUNC_NEEDCOLL argument
// scan feeding OP_CollSeq (collate4-4.9/4.10: max(b,a) with b COLLATE NUMERIC
// compares numerically even though a COLLATE TEXT follows it).
func (ev *Evaluator) evalScalarMinMax(upper string, f *sql.FuncCall, args []interface{}) interface{} {
	for _, a := range args {
		if a == nil {
			return nil
		}
	}
	collation := minMaxFuncCollation(f, args)
	best := args[0]
	for _, a := range args[1:] {
		var c int
		if collation != "" {
			c = ev.ctx.CompareValuesCollate(
				util.UnwrapColumnValue(unwrapCollatedValue(a)),
				util.UnwrapColumnValue(unwrapCollatedValue(best)),
				collation)
		} else {
			c = util.CompareValues(a, best)
		}
		if (upper == "MIN" && c < 0) || (upper == "MAX" && c > 0) {
			best = a
		}
	}
	// The result is a plain function value: strip the collation marker the
	// argument evaluation kept for collation resolution.
	return unwrapCollatedValue(best)
}

// minMaxFuncCollation resolves the collating sequence for a scalar MIN()/MAX()
// call: walking the argument list left to right, the first argument with a
// defined collation wins — an explicit COLLATE operator (compile-time,
// sqlite3ExprCollSeq) or a column reference's declared collation (runtime,
// carried on the evaluated value as a CollatedValue marker).
func minMaxFuncCollation(f *sql.FuncCall, args []interface{}) string {
	for i, arg := range f.Args {
		if c, _ := exprCollation(arg); c != "" {
			return c
		}
		if i < len(args) {
			if _, c := extractValue(args[i]); c != "" {
				return c
			}
		}
	}
	return ""
}

func (ev *Evaluator) evalBetween(v *sql.Between, row Row) (interface{}, error) {
	operand, err := ev.evalExpr(v.Operand, row)
	if err != nil {
		return nil, err
	}
	if isSQLNull(operand) {
		return nil, nil
	}
	low, err := ev.evalExpr(v.Low, row)
	if err != nil {
		return nil, err
	}
	high, err := ev.evalExpr(v.High, row)
	if err != nil {
		return nil, err
	}
	// Row-value BETWEEN: (a,b) BETWEEN (x,y) AND (u,v) compares lexicographically
	// element-wise. A row value mixed with a scalar operand (or row values of
	// different arity) is "row value misused" (SQLite).
	opRow, opIsRow := operand.([]interface{})
	loRow, loIsRow := low.([]interface{})
	hiRow, hiIsRow := high.([]interface{})
	// A subquery operand in a row-value BETWEEN evaluates to its full first
	// row (evalExpr reduced it to the first column) ONLY when it is a
	// genuinely multi-column (row-value) subquery, or a sibling operand is
	// already a row value. A scalar subquery between scalar bounds stays a
	// scalar (SQLite: (select min(d) from t1) between f and t1.c is a
	// scalar BETWEEN — randexpr regression).
	var err2 error
	opRow, opIsRow, loRow, loIsRow, hiRow, hiIsRow, err2 = ev.betweenResolveRows(v, row, opRow, opIsRow, loRow, loIsRow, hiRow, hiIsRow)
	if err2 != nil {
		return nil, err2
	}
	if opIsRow || loIsRow || hiIsRow {
		return ev.evalBetweenRowValue(v, opRow, loRow, hiRow, opIsRow, loIsRow, hiIsRow)
	}
	return ev.evalBetweenScalar(v, operand, low, high), nil
}

// evalBetweenScalar evaluates a scalar BETWEEN as SQLite lowers it
// (expr.c's TK_BETWEEN case): `x >= low AND x <= high`. Each comparison is
// NULL when either side is NULL, and the AND is Kleene — FALSE dominates
// NULL, so a provably-false side makes the whole BETWEEN false even when the
// other bound is NULL (`” BETWEEN NULL AND 1` is false, not NULL; the
// indexexpr2 8.x oracle probes). NOT BETWEEN negates the Kleene result.
func (ev *Evaluator) evalBetweenScalar(v *sql.Between, operand, low, high interface{}) interface{} {
	var cmpLow, cmpHigh interface{}
	if !isSQLNull(operand) && !isSQLNull(low) {
		cmpLow = boolToInt(ev.ctx.CompareValuesWithCollate(operand, low) >= 0)
	}
	if !isSQLNull(operand) && !isSQLNull(high) {
		cmpHigh = boolToInt(ev.ctx.CompareValuesWithCollate(operand, high) <= 0)
	}
	result := kleeneAnd(cmpLow, cmpHigh)
	if v.Negated && result != nil {
		result = boolToInt(result != int64(1))
	}
	return result
}

// betweenResolveRows resolves subquery operands/bounds of a BETWEEN to their
// full first rows (row-value semantics) when they are genuinely multi-column
// subqueries or a sibling operand is already a row value. Non-subquery row
// values (from the initial type assertions) are preserved unchanged.
func (ev *Evaluator) betweenResolveRows(v *sql.Between, row Row, opRow []interface{}, opIsRow bool, loRow []interface{}, loIsRow bool, hiRow []interface{}, hiIsRow bool) ([]interface{}, bool, []interface{}, bool, []interface{}, bool, error) {
	var err error
	opRow, opIsRow, err = ev.betweenSubqueryRow(v.Operand, opRow, row, opIsRow, loIsRow, hiIsRow)
	if err != nil {
		return nil, false, nil, false, nil, false, err
	}
	loRow, loIsRow, err = ev.betweenSubqueryRow(v.Low, loRow, row, loIsRow, opIsRow, hiIsRow)
	if err != nil {
		return nil, false, nil, false, nil, false, err
	}
	hiRow, hiIsRow, err = ev.betweenSubqueryRow(v.High, hiRow, row, hiIsRow, opIsRow, loIsRow)
	if err != nil {
		return nil, false, nil, false, nil, false, err
	}
	return opRow, opIsRow, loRow, loIsRow, hiRow, hiIsRow, nil
}

// evalBetweenRowValue evaluates a row-value BETWEEN: (a,b) BETWEEN (x,y) AND
// (u,v) compares lexicographically element-wise. A row value mixed with a
// scalar operand (or row values of different arity) is "row value misused".
func (ev *Evaluator) evalBetweenRowValue(v *sql.Between, opRow, loRow, hiRow []interface{}, opIsRow, loIsRow, hiIsRow bool) (interface{}, error) {
	if !opIsRow || !loIsRow || !hiIsRow {
		return nil, fmt.Errorf("row value misused")
	}
	if len(opRow) != len(loRow) || len(opRow) != len(hiRow) {
		return nil, fmt.Errorf("row value misused")
	}
	// Compare element-wise: result is the lexicographic BETWEEN. A NULL
	// element leaves the comparison undecided unless a later element decides
	// it (SQLite row-value semantics).
	geLow, geLowNull := ev.rowValueGE(opRow, loRow)
	leHigh, leHighNull := ev.rowValueGE(hiRow, opRow)
	if geLowNull || leHighNull {
		return nil, nil
	}
	result := geLow && leHigh
	if v.Negated {
		result = !result
	}
	return boolToInt(result), nil
}

// betweenSubqueryRow resolves a BETWEEN subquery bound to its full first row
// (row-value semantics) when it is a genuinely multi-column subquery or a
// sibling operand is already a row value. A scalar subquery between scalar
// bounds stays a scalar. Returns the (possibly resolved) row, whether it is
// now a row value, and any error. The current row value is preserved when no
// subquery resolution applies.
func (ev *Evaluator) betweenSubqueryRow(expr sql.Expr, curRow []interface{}, row Row, isRow bool, siblings ...bool) ([]interface{}, bool, error) {
	subq, ok := expr.(*sql.Subquery)
	if !ok || isRow {
		return curRow, isRow, nil
	}
	multi := false
	for _, s := range siblings {
		if s {
			multi = true
			break
		}
	}
	if ev.ctx.SubqueryColumnCount(subq.Select) <= 1 && !multi {
		return curRow, isRow, nil
	}
	rows, err := ev.evalSubqueryRows(subq, row)
	if err != nil {
		return curRow, isRow, err
	}
	if len(rows) > 0 {
		return rows[0], true, nil
	}
	return curRow, isRow, nil
}

// rowValueGE reports whether opRow is lexicographically >= boundRow (element-
// wise, SQLite row-value ordering), tracking whether a NULL at an undecided
// position left the result unknown.
func (ev *Evaluator) rowValueGE(opRow, boundRow []interface{}) (bool, bool) {
	ge := true
	geNull := false
	for i := range opRow {
		lv0, _ := extractValue(opRow[i])
		rv0, _ := extractValue(boundRow[i])
		if util.UnwrapColumnValue(lv0) == nil || util.UnwrapColumnValue(rv0) == nil {
			geNull = true
			continue
		}
		c := ev.ctx.CompareValuesWithCollate(opRow[i], boundRow[i])
		if c < 0 {
			ge = false
			geNull = false
			break
		}
		if c > 0 {
			geNull = false
			break
		}
	}
	return ge, geNull
}

// evalQualifiedColumnRef resolves a table-qualified column reference against
// the row, trigger NEW/OLD rows, and outer rows (correlated references).
func (ev *Evaluator) evalQualifiedColumnRef(v *sql.ColumnRef, row Row) (interface{}, error) {
	// Strip a schema prefix (main./temp./aux1.) from the qualifier so
	// "main.txx.a" resolves against the "txx.a" key in the row map, and
	// try both the full qualifier ("main.t4.a") and the stripped form
	// ("t4.a") since join row maps may store either.
	fullQual := v.Table
	tableQual := v.Table
	if dot := strings.Index(tableQual, "."); dot >= 0 {
		tableQual = tableQual[dot+1:]
	}
	// Try table-qualified key in the current row, then trigger NEW/OLD rows.
	if val, ok := ev.qualifiedRowLookup(v, row, fullQual, tableQual); ok {
		return val, nil
	}
	if val, ok := ev.triggerRowLookup(v); ok {
		return val, nil
	}
	// Fallback to outer rows for correlated references (qualified)
	for _, outer := range ev.ctx.OuterRowsForResolution() {
		if outer == nil {
			continue
		}
		// Try qualified name first (e.g., "t1.a"), then unqualified name
		// (the outer row may store column values without a table prefix).
		if val, ok := outer.Get(v.Table + "." + v.Name); ok {
			return val, nil
		}
		if val, ok := outer.Get(v.Name); ok {
			return val, nil
		}
	}
	// RETURNING evaluates expressions against the statement's row with strict
	// column resolution: unknown columns are errors ("no such column"), and a
	// qualifier must name the modified table. Inside a subquery scan
	// (currentScanTable != "") the scan's own row resolution already
	// succeeded or fell through, so strict mode only applies at the RETURNING
	// row level.
	if ev.ctx.ReturningStrict() && ev.ctx.CurrentScanTable() == "" {
		if val, ok := ev.strictReturningQualified(v, row); ok {
			return val, nil
		}
		return nil, fmt.Errorf("no such column: %s.%s", v.Table, v.Name)
	}
	return nil, nil
}

// qualifiedRowLookup resolves a table-qualified column reference against the
// current row: the full qualifier ("main.t4.a"), the stripped qualifier
// ("t4.a"), qualified rowid aliases, and unqualified-name fallbacks for the
// table currently being scanned or a DML row.
func (ev *Evaluator) qualifiedRowLookup(v *sql.ColumnRef, row Row, fullQual, tableQual string) (interface{}, bool) {
	if row == nil {
		return nil, false
	}
	if val, ok := row.Get(fullQual + "." + v.Name); ok {
		return val, true
	}
	if val, ok := row.Get(tableQual + "." + v.Name); ok {
		return val, true
	}
	// Qualified rowid alias (t1.rowid, t1._rowid_, t1.oid) resolves against
	// the qualified rowid key stored for joined rows.
	if isRowIDName(v.Name) {
		if val, ok := row.Get(fullQual + ".rowid"); ok {
			return val, true
		}
		if val, ok := row.Get(tableQual + ".rowid"); ok {
			return val, true
		}
	}
	// If the qualified key is not found and the qualifier matches the table
	// currently being scanned or a DML row, resolve via unqualified name.
	if val, ok := ev.qualifiedUnqualifiedFallback(v, row, tableQual); ok {
		return val, true
	}
	return nil, false
}

// qualifiedUnqualifiedFallback resolves a table-qualified reference via the
// row's unqualified column keys when the qualifier names the table currently
// being scanned (not a join result) or the current DML row.
func (ev *Evaluator) qualifiedUnqualifiedFallback(v *sql.ColumnRef, row Row, tableQual string) (interface{}, bool) {
	// Row maps store unqualified column names, so "t1.a" in a query scanning
	// table t1 resolves to row["a"]. Join result maps store qualified keys
	// (t1.a), so the fallback must NOT apply there: t4.id in a joined row
	// must resolve exactly, not to the merged id column.
	if ev.ctx.CurrentScanTable() != "" && strings.EqualFold(tableQual, ev.ctx.CurrentScanTable()) && !ev.rowHasQualifiedKeys(row) {
		if val, ok := row.Get(v.Name); ok {
			return val, true
		}
	}
	// Same for DML (INSERT/UPDATE) rows: a table-qualified reference in a
	// CHECK/default expression resolves against the row's unqualified keys.
	if ev.ctx.CurrentDMLTable() != "" && strings.EqualFold(tableQual, ev.ctx.CurrentDMLTable()) {
		if val, ok := row.Get(v.Name); ok {
			return val, true
		}
	}
	return nil, false
}

// triggerRowLookup resolves a NEW/OLD trigger-row column reference.
func (ev *Evaluator) triggerRowLookup(v *sql.ColumnRef) (interface{}, bool) {
	if strings.EqualFold(v.Table, "new") && ev.ctx.TriggerNewRow() != nil {
		if val, ok := ev.ctx.TriggerNewRow().Get(v.Name); ok {
			return val, true
		}
	}
	if strings.EqualFold(v.Table, "old") && ev.ctx.TriggerOldRow() != nil {
		if val, ok := ev.ctx.TriggerOldRow().Get(v.Name); ok {
			return val, true
		}
	}
	return nil, false
}

// strictReturningQualified resolves a table-qualified column reference against
// the RETURNING row in strict mode: the qualifier must name the modified
// table and the column (or rowid alias) must be present.
func (ev *Evaluator) strictReturningQualified(v *sql.ColumnRef, row Row) (interface{}, bool) {
	if !strings.EqualFold(v.Table, ev.ctx.ReturningTable()) || row == nil {
		return nil, false
	}
	if val, ok := row.Get(v.Name); ok {
		return val, true
	}
	if isRowIDName(v.Name) {
		if val, ok := row.Get("rowid"); ok {
			return val, true
		}
	}
	return nil, false
}

func (ev *Evaluator) evalCastExpr(v *sql.CastExpr, row Row) (result interface{}, err error) {
	val, evalErr := ev.evalExpr(v.Operand, row)
	if evalErr != nil {
		return nil, evalErr
	}
	if val == nil {
		return nil, nil
	}
	// An r-tree geometry marker cannot be coerced to any storage class
	// (rtree9-4.3: CAST(cube(...) || X'...' AS blob) errors the statement).
	if isRtreeGeometry(val) {
		return nil, fmt.Errorf("SQL logic error")
	}
	// Unwrap ColumnValue affinity wrappers and CollatedValue collation markers
	// so the CAST operates on the raw value.
	val = unwrapCollatedValue(val)
	// The CAST result carries the affinity of its target type for comparison
	// purposes (sqlite3ExprAffinity): CAST(x AS NUMERIC) compares its other
	// operand with NUMERIC affinity, CAST(x AS TEXT) with TEXT affinity, etc.
	// Output paths unwrap the ColumnValue (unwrapCollatedValue), so the
	// wrapper only affects comparisons.
	defer func() {
		if result != nil {
			result = &util.ColumnValue{Value: result, Affinity: util.Affinity(v.AsType)}
		}
	}()
	// The cast arms switch on the declared type's AFFINITY, not the name:
	// sqlite3ExprAffinity's TK_CAST case derives the affinity with
	// sqlite3AffinityType's full substring rules (build.c:1650) —
	// CAST('def' AS shobblob_x) is BLOB, CAST('x' AS shint_x) is INTEGER,
	// CAST('x' AS clob) is TEXT (e_expr-27.3.x). util.Affinity is the
	// engine's single derivation of those rules.
	switch util.Affinity(v.AsType) {
	case 'I':
		return castToInteger(val)
	case 'R':
		return castToReal(val)
	case 'T':
		return castToText(val)
	case 'B':
		return castToBlob(val)
	case 'N':
		return castToNumeric(val)
	default:
		return val, nil
	}
}

// exprConstantForFactoring reports whether every argument is a compile-time
// constant under expr.c's sqlite3ExprIsConstant rule (expr.c's
// sqlite3ExprCodeTarget factoring of SQLITE_FUNC_CONSTANT calls): literals,
// arithmetic over constants, and deterministic scalar calls over constants.
// Column references, bound parameters, subqueries and non-deterministic
// calls are row-dependent; unknown node shapes are conservatively rejected
// so a constant factoring never changes results (it only loses one).
func exprConstantForFactoring(ev *Evaluator, args []sql.Expr) bool {
	for _, a := range args {
		if !exprNodeConstantForFactoring(ev, a) {
			return false
		}
	}
	return true
}

// exprNodeConstantForFactoring is exprConstantForFactoring over one node.
func exprNodeConstantForFactoring(ev *Evaluator, expr sql.Expr) bool {
	if expr == nil {
		return true
	}
	if exprIsFactoringLiteral(expr) {
		return true
	}
	if operand, ok := exprUnaryFactoringOperand(expr); ok {
		return exprNodeConstantForFactoring(ev, operand)
	}
	if left, right, ok := exprBinaryFactoringOperands(expr); ok {
		return exprNodeConstantForFactoring(ev, left) && exprNodeConstantForFactoring(ev, right)
	}
	if operand, low, high, ok := exprBetweenFactoringOperands(expr); ok {
		return exprNodeConstantForFactoring(ev, operand) &&
			exprNodeConstantForFactoring(ev, low) && exprNodeConstantForFactoring(ev, high)
	}
	if values, ok := exprFactoringRowValues(expr); ok {
		return exprRowValueConstantForFactoring(ev, values)
	}
	call, ok := expr.(*sql.FuncCall)
	return ok && exprFuncCallConstantForFactoring(ev, call)
}

// exprIsFactoringLiteral reports the literal leaf forms accepted by
// sqlite3ExprIsConstant: numbers, strings, NULL and blobs.
func exprIsFactoringLiteral(expr sql.Expr) bool {
	switch expr.(type) {
	case *sql.NumericLit, *sql.StringLit, *sql.NullLit, *sql.BlobLit:
		return true
	}
	return false
}

// exprUnaryFactoringOperand extracts the single operand of the unary AST
// forms (parentheses, unary operators, CAST and the IS predicates).
func exprUnaryFactoringOperand(expr sql.Expr) (sql.Expr, bool) {
	switch v := expr.(type) {
	case *sql.ParenExpr:
		return v.Expr, true
	case *sql.UnaryOp:
		return v.Operand, true
	case *sql.CastExpr:
		return v.Operand, true
	case *sql.IsNull:
		return v.Operand, true
	case *sql.IsNotNull:
		return v.Operand, true
	case *sql.IsTrue:
		return v.Operand, true
	case *sql.IsFalse:
		return v.Operand, true
	}
	return nil, false
}

// exprBinaryFactoringOperands extracts both operands of the binary AST forms
// accepted for constant factoring.
func exprBinaryFactoringOperands(expr sql.Expr) (sql.Expr, sql.Expr, bool) {
	switch v := expr.(type) {
	case *sql.BinaryOp:
		return v.Left, v.Right, true
	case *sql.IsDistinctFrom:
		return v.Left, v.Right, true
	case *sql.IsNotDistinctFrom:
		return v.Left, v.Right, true
	}
	return nil, nil, false
}

// exprBetweenFactoringOperands extracts the operand and bounds of BETWEEN.
func exprBetweenFactoringOperands(expr sql.Expr) (sql.Expr, sql.Expr, sql.Expr, bool) {
	v, ok := expr.(*sql.Between)
	if !ok {
		return nil, nil, nil, false
	}
	return v.Operand, v.Low, v.High, true
}

// exprFactoringRowValues extracts the ROW value list; non-ROW nodes are not
// row-dependent by themselves but have no list to walk.
func exprFactoringRowValues(expr sql.Expr) ([]sql.Expr, bool) {
	v, ok := expr.(*sql.RowValue)
	if !ok {
		return nil, false
	}
	return v.Values, true
}

// exprRowValueConstantForFactoring applies the constant test to every ROW
// element, stopping at the first row-dependent one.
func exprRowValueConstantForFactoring(ev *Evaluator, values []sql.Expr) bool {
	for _, value := range values {
		if !exprNodeConstantForFactoring(ev, value) {
			return false
		}
	}
	return true
}

// exprFuncCallConstantForFactoring accepts only deterministic scalar functions
// whose arguments are all constants. A nil evaluator cannot resolve functions
// and is conservatively rejected.
func exprFuncCallConstantForFactoring(ev *Evaluator, call *sql.FuncCall) bool {
	if ev == nil {
		return false
	}
	fn, ok := ev.ctx.Functions().Find(call.Name)
	if !ok || fn.Type != function.TypeScalar || !fn.Deterministic {
		return false
	}
	return exprConstantForFactoring(ev, call.Args)
}

// engineSQLiteOffset is the sqlite_offset() INLINEFUNC (expr.c:4578,
// INLINEFUNC_sqlite_offset under SQLITE_ENABLE_OFFSET_SQL_FUNC; func6.test).
// The argument must be a plain column reference (expr.c: pArg->op==TK_COLUMN):
// OP_Offset reads the source cursor's current payload position — the driving
// index b-tree when the scan served the column from the index key (every
// rowid-table index key also carries the rowid; a WITHOUT ROWID table's PK
// b-tree IS the table), otherwise the table b-tree. Anything else — an
// expression like `+a`, an unknown column — is NULL (expr.c:4586 OP_Null).
func (ev *Evaluator) engineSQLiteOffset(f *sql.FuncCall, row Row) (interface{}, error) {
	if len(f.Args) != 1 {
		return nil, nil
	}
	col, ok := f.Args[0].(*sql.ColumnRef)
	if !ok {
		return nil, nil
	}
	table, tableOK, index, indexOK := ev.ctx.ScanRowOffsets()
	indexCols := ev.ctx.ScanIndexColumns()
	name := strings.ToLower(col.Name)
	isRowid := name == "rowid" || name == "oid" || name == "_rowid_"
	if indexOK && (isRowid || indexCols[name]) {
		return index, nil
	}
	if tableOK {
		return table, nil
	}
	return nil, nil
}
