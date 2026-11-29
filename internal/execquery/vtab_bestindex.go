package execquery

import (
	"strings"

	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/vtab"
)

// This file ports the virtual-table PLANNING side of SQLite's xBestIndex
// contract (where.c allocateIndexInfo + whereexpr.c isAuxiliaryVtabOperator /
// sqlite3WhereAddLimit) for frigolite's single-table vtab scan. It builds the
// vtab.IndexInfo handed to a module's BestIndexPlan and the parallel WHERE
// conjunct slice the engine uses to recover each constraint's source term
// (HiddenIndexInfo.aRhs / iTermOffset parity).

// BuildVtabIndexInfo ports where.c allocateIndexInfo for frigolite's
// single-table vtab scan: it enumerates the top-level AND conjuncts of
// opts.Where that constrain a column of the vtab named by columnNames
// (index = declared column number), maps operators to vtab.IndexConstraintOp,
// appends LIMIT/OFFSET auxiliary constraints per sqlite3WhereAddLimit, and
// fills the ORDER BY + Distinct + ColUsed outputs.
//
// Returns (ii, conjuncts, err) where conjuncts[c.TermOffset] is the WHERE
// conjunct constraint c came from (LIMIT/OFFSET aux constraints get
// dedicated synthetic entries appended too — the LIMIT/OFFSET expression
// itself, matching VtabConjunctValue; the caller must still check Op before
// treating an entry as a WHERE term). ii is never nil; Usage is zeroed; err
// is non-nil only on internal failures.
func BuildVtabIndexInfo(opts *VtabScanOptions, columnNames []string) (*vtab.IndexInfo, []sql.Expr, error) {
	return BuildVtabIndexInfoWithInstance(opts, "", columnNames, nil)
}

// BuildVtabIndexInfoWithInstance is BuildVtabIndexInfo with the module
// hooks a caller holding the virtual-table instance can supply: tableName
// (the name the statement's column qualifiers use — the FROM alias when one
// was written, else the vtab's table name) gates qualified column
// references, and overloader ports xFindFunction so two-argument function
// calls of the form OVERLOADED(vtab_column, expr) can become auxiliary
// constraints. Both may be zero ("", nil) for the plain enumeration.
func BuildVtabIndexInfoWithInstance(opts *VtabScanOptions, tableName string, columnNames []string, overloader vtab.FunctionOverloader) (*vtab.IndexInfo, []sql.Expr, error) {
	ii := vtab.NewIndexInfo()
	if opts == nil {
		return ii, nil, nil
	}
	fillVtabColsUsed(ii, opts, columnNames)
	ii.Distinct = vtabDistinctHint(opts)
	ii.OrderBy = vtabOrderByTerms(opts, tableName, columnNames)

	cols := newVtabColumnIndex(columnNames)
	whereConjuncts := vtabWhereConjuncts(opts.Where)
	if opts.LeftJoinInner {
		// The LEFT JOIN's null-row match tests on the scan's own table are
		// not offered to xBestIndex (where.c:1453's TERM_VNULL skip): the
		// term stays in the residual WHERE so the row matching is
		// unchanged, and the offered list keeps C's shape (the oracle on
		// bestindex6-1.2/1.3: the clist holds only the ON constraint, so
		// the proc's %iCons% placeholder indexes line up with the compact
		// xFilter argv).
		filtered := whereConjuncts[:0]
		for _, conjunct := range whereConjuncts {
			if vtabLeftJoinNullMatch(conjunct, tableName, cols) {
				continue
			}
			filtered = append(filtered, conjunct)
		}
		whereConjuncts = filtered
	}
	joinConjuncts := vtabWhereConjuncts(opts.JoinOn)
	conjuncts := append(append([]sql.Expr(nil), whereConjuncts...), joinConjuncts...)
	b := newVtabPlanBuilder(ii, len(conjuncts), opts)
	for _, conjunct := range conjuncts {
		b.beginConjunct()
		classifyVtabConjunct(b, conjunct, tableName, cols, overloader)
		b.endConjunct()
	}
	addVtabLimitConstraints(b, opts, cols, tableName)
	ii.Usage = make([]vtab.ConstraintUsage, len(ii.Constraints)) // zeroed
	opts.SyntheticOrigins = b.origins
	return ii, b.conjuncts, nil
}

// vtabPlanBuilder accumulates the xBestIndex constraint rows and the
// parallel conjunct slice while the WHERE clause is classified.
type vtabPlanBuilder struct {
	ii        *vtab.IndexInfo
	conjuncts []sql.Expr
	// allQualify stays true while every enumerated WHERE conjunct produced
	// at least one constraint — sqlite3WhereAddLimit's condition (4) that no
	// WHERE term will be withheld from xBestIndex.
	allQualify bool
	outerRow   RowMap
	// selfTable is the scan's own table/alias name ("" for single-table
	// FROM materializations); joinOperand reports the scan is a nested-loop
	// JOIN operand whose ON terms bind values from the already-materialized
	// left side (where.c prereqRight — those terms are usable even at the
	// prepare-time call when no outer row is at hand).
	selfTable   string
	joinOperand bool
	// currentQualifies tracks the conjunct being classified.
	currentQualifies bool
	// origins maps synthetic split terms to their original conjuncts.
	origins map[sql.Expr]sql.Expr
}

// rememberOrigin records that synthetic was carved out of original (the
// row-value split's residual bookkeeping).
func (b *vtabPlanBuilder) rememberOrigin(synthetic, original sql.Expr) {
	if b.origins == nil {
		b.origins = make(map[sql.Expr]sql.Expr)
	}
	b.origins[synthetic] = original
}

// newVtabPlanBuilder pre-sizes the constraint and conjunct slices.
func newVtabPlanBuilder(ii *vtab.IndexInfo, n int, opts *VtabScanOptions) *vtabPlanBuilder {
	ii.Constraints = make([]vtab.IndexConstraint, 0, n)
	outerRow := RowMap(nil)
	joinOperand := false
	if opts != nil {
		outerRow = opts.OuterRow
		joinOperand = opts.JoinOn != nil
	}
	return &vtabPlanBuilder{
		ii:          ii,
		conjuncts:   make([]sql.Expr, 0, n),
		outerRow:    outerRow,
		allQualify:  true,
		selfTable:   opts.TableName,
		joinOperand: joinOperand,
	}
}

// beginConjunct starts classification of the next WHERE conjunct.
func (b *vtabPlanBuilder) beginConjunct() { b.currentQualifies = false }

// endConjunct closes classification of the current conjunct, updating the
// sqlite3WhereAddLimit condition-(4) flag.
func (b *vtabPlanBuilder) endConjunct() {
	if !b.currentQualifies {
		b.allQualify = false
	}
}

// usable reports whether a constraint's value is available at this scan.
// Ordinary scans accept only constant RHS expressions; correlated JOIN scans
// may also bind every RHS column from the already-materialized outer row —
// and, for a JOIN operand, from the nested loop's outer side generally
// (where.c prereqRight: the term is usable when its value side references
// only EARLIER join tables — the prepare-time call marks those usable even
// before any outer row exists; bestindexE-2.1.2's `oid=?`).
func (b *vtabPlanBuilder) usable(exprs ...sql.Expr) bool {
	if vtabUsable(exprs...) {
		return true
	}
	if b.outerRow == nil {
		return b.joinOperand && b.valueBindsFromOtherTables(exprs...)
	}
	usable := true
	for _, expr := range exprs {
		WalkExprFull(expr, func(node sql.Expr) {
			ref, ok := node.(*sql.ColumnRef)
			if !ok || !usable {
				return
			}
			if !vtabOuterRowHasRef(b.outerRow, ref) {
				usable = false
			}
		})
	}
	return usable
}

func vtabOuterRowHasRef(row RowMap, ref *sql.ColumnRef) bool {
	key := ref.Name
	if ref.Table != "" {
		key = ref.Table + "." + ref.Name
	}
	for candidate := range row {
		if strings.EqualFold(candidate, key) {
			return true
		}
	}
	return false
}

// valueBindsFromOtherTables reports whether every column reference in the
// expressions is qualified with a table other than this scan's own — the
// shape of a JOIN ON term's value side (`Delivery.Customer` against the
// Customer scan). Such values bind from the nested loop's outer side, so the
// prepare-time xBestIndex call marks the constraint usable (where.c offers a
// term usable when its other-side tables are already in the join prefix).
func (b *vtabPlanBuilder) valueBindsFromOtherTables(exprs ...sql.Expr) bool {
	bindable := true
	for _, expr := range exprs {
		WalkExprFull(expr, func(node sql.Expr) {
			ref, ok := node.(*sql.ColumnRef)
			if !ok || !bindable {
				return
			}
			if ref.Table == "" || strings.EqualFold(ref.Table, b.selfTable) {
				bindable = false
			}
		})
	}
	return bindable
}

// add records one offered constraint. The conjunct (its value source for
// VtabConjunctValue) is appended to the parallel slice so TermOffset keeps
// the two aligned; LIMIT/OFFSET aux constraints append the LIMIT/OFFSET
// expression itself.
func (b *vtabPlanBuilder) add(conjunct sql.Expr, column int, op vtab.IndexConstraintOp, usable, isIn bool) {
	b.ii.Constraints = append(b.ii.Constraints, vtab.IndexConstraint{
		Column:     column,
		Op:         op,
		Usable:     usable,
		IsIn:       isIn,
		TermOffset: len(b.conjuncts),
	})
	b.conjuncts = append(b.conjuncts, conjunct)
	b.currentQualifies = true
}

// classifyVtabConjunct offers the xBestIndex constraints of one top-level
// WHERE conjunct. Negated forms (NOT IN, NOT BETWEEN, NOT LIKE family) offer
// nothing: SQLite keeps them out of the constraint set (whereexpr.c
// exprAnalyze only adds WO_AUX terms via isAuxiliaryVtabOperator, and WO_NOT
// terms are not indexable).
func classifyVtabConjunct(b *vtabPlanBuilder, conjunct sql.Expr, tableName string, cols vtabColumnIndex, overloader vtab.FunctionOverloader) {
	switch e := conjunct.(type) {
	case *sql.BinaryOp:
		classifyVtabBinaryOp(b, conjunct, e, tableName, cols)
	default:
		classifyVtabOperandConjunct(b, conjunct, e, tableName, cols, overloader)
	}
}

// classifyVtabOperandConjunct classifies the non-binary conjunct forms:
// IS NULL / IS NOT NULL, IS DISTINCT FROM, IN, BETWEEN, and function calls.
func classifyVtabOperandConjunct(b *vtabPlanBuilder, conjunct sql.Expr, e sql.Expr, tableName string, cols vtabColumnIndex, overloader vtab.FunctionOverloader) {
	switch t := e.(type) {
	case *sql.IsNull, *sql.IsNotNull, *sql.IsDistinctFrom, *sql.IsNotDistinctFrom:
		classifyVtabNullForm(b, conjunct, e, tableName, cols)
	case *sql.InList:
		classifyVtabInList(b, conjunct, t, tableName, cols)
	case *sql.Between:
		classifyVtabBetween(b, conjunct, t, tableName, cols)
	case *sql.FuncCall:
		classifyVtabFuncCall(b, conjunct, t, tableName, cols, overloader)
	}
}

// classifyVtabNullForm classifies the IS NULL / IS NOT NULL predicates and
// the IS [NOT] DISTINCT FROM spellings (which carry no value side).
func classifyVtabNullForm(b *vtabPlanBuilder, conjunct sql.Expr, e sql.Expr, tableName string, cols vtabColumnIndex) {
	switch t := e.(type) {
	case *sql.IsNull:
		if col, ok := cols.resolve(t.Operand, tableName); ok {
			b.add(conjunct, col, vtab.IndexConstraintIsNull, true, false)
		}
	case *sql.IsNotNull:
		if col, ok := cols.resolve(t.Operand, tableName); ok {
			b.add(conjunct, col, vtab.IndexConstraintIsNotNull, true, false)
		}
	case *sql.IsDistinctFrom:
		// SQLite parses IS DISTINCT FROM as IS NOT (whereexpr.c TK_ISNOT aux
		// form).
		classifyVtabEitherSide(b, conjunct, t.Left, t.Right, vtab.IndexConstraintIsNot, tableName, cols)
	case *sql.IsNotDistinctFrom:
		classifyVtabEitherSide(b, conjunct, t.Left, t.Right, vtab.IndexConstraintIs, tableName, cols)
	}
}

// classifyVtabInList offers the IN-list constraint: IN maps to EQ with the
// IsIn flag (allocateIndexInfo: op==WO_IN → op = WO_EQ, mIn bit); the engine
// runs one xFilter per element. Negated IN is not offered.
func classifyVtabInList(b *vtabPlanBuilder, conjunct sql.Expr, t *sql.InList, tableName string, cols vtabColumnIndex) {
	if t.Negated {
		return
	}
	// A ROW-VALUE operand splits into per-column EQ terms (wherecode.c's
	// row-value IN split): `(a, b) IN (SELECT x, y)` offers one EQ per
	// row-value column, each binding that column's element of the value
	// side (rowvalue5-1.11/1.12).
	if lRow, ok := unwrapParenExpr(t.Operand).(*sql.RowValue); ok && len(lRow.Values) > 0 {
		classifyVtabRowValueIn(b, conjunct, lRow, t, tableName, cols)
		return
	}
	if col, ok := cols.resolve(t.Operand, tableName); ok {
		b.add(conjunct, col, vtab.IndexConstraintEq, b.usable(t.List...), true)
	}
}

// classifyVtabRowValueIn splits a row-value IN conjunct: each row-value
// column offers one EQ/IsIn term whose value side is that column's element
// of the value row (a paren'd row value) or of the subquery (narrowed to
// that column). Omitting the split terms omits the whole IN conjunct.
func classifyVtabRowValueIn(b *vtabPlanBuilder, conjunct sql.Expr, lRow *sql.RowValue, t *sql.InList, tableName string, cols vtabColumnIndex) {
	var rElems []sql.Expr
	var rSub *sql.Subquery
	if len(t.List) == 1 {
		if rRow, ok := unwrapParenExpr(t.List[0]).(*sql.RowValue); ok {
			rElems = rRow.Values
		} else if sub, ok := unwrapParenExpr(t.List[0]).(*sql.Subquery); ok {
			rSub = sub
		}
	}
	if rSub == nil && rElems == nil {
		return
	}
	if rSub != nil && len(rSub.Select.Columns) != len(lRow.Values) {
		return
	}
	for i, operand := range lRow.Values {
		col, ok := cols.resolve(operand, tableName)
		if !ok {
			continue
		}
		var value sql.Expr
		if rSub != nil {
			narrowed := *rSub.Select
			narrowed.Columns = []sql.SelectColumn{rSub.Select.Columns[i]}
			value = &sql.Subquery{Select: &narrowed}
		} else {
			value = rElems[i]
		}
		if !b.usable(value) {
			continue
		}
		synthetic := &sql.InList{Operand: operand, List: []sql.Expr{value}}
		b.rememberOrigin(synthetic, conjunct)
		b.add(synthetic, col, vtab.IndexConstraintEq, b.usable(value), true)
	}
}

// classifyVtabBetween offers the BETWEEN constraints: BETWEEN splits into
// >= AND <= virtual terms sharing the conjunct (where.c exprAnalyze
// TK_BETWEEN decomposition); NOT BETWEEN is not offered.
func classifyVtabBetween(b *vtabPlanBuilder, conjunct sql.Expr, t *sql.Between, tableName string, cols vtabColumnIndex) {
	if t.Negated {
		return
	}
	if col, ok := cols.resolve(t.Operand, tableName); ok {
		b.add(conjunct, col, vtab.IndexConstraintGe, b.usable(t.Low), false)
		b.add(conjunct, col, vtab.IndexConstraintLe, b.usable(t.High), false)
	}
}

// classifyVtabBinaryOp maps one binary comparison conjunct. Operators are
// the parser's forms: "=", "<>" (plus the tokenizer aliases "==" and "!="),
// the four range operators, "IS"/"IS NOT", and the infix MATCH/LIKE/GLOB/
// REGEXP family.
func classifyVtabBinaryOp(b *vtabPlanBuilder, conjunct sql.Expr, bo *sql.BinaryOp, tableName string, cols vtabColumnIndex) {
	if classifyVtabRowValue(b, conjunct, bo, tableName, cols) {
		return
	}
	switch op := strings.ToUpper(bo.Operator); op {
	case "=", "==":
		classifyVtabEitherSide(b, conjunct, bo.Left, bo.Right, vtab.IndexConstraintEq, tableName, cols)
	case "<>", "!=":
		// <> / != become the NE auxiliary constraint (whereexpr.c
		// isAuxiliaryVtabOperator TK_NE path); the value side may be on
		// either side.
		classifyVtabEitherSide(b, conjunct, bo.Left, bo.Right, vtab.IndexConstraintNe, tableName, cols)
	case "<", "<=", ">", ">=":
		classifyVtabRange(b, conjunct, op, bo.Left, bo.Right, tableName, cols)
	case "IS", "IS NOT":
		op2 := vtab.IndexConstraintIs
		if op == "IS NOT" {
			op2 = vtab.IndexConstraintIsNot
		}
		classifyVtabEitherSide(b, conjunct, bo.Left, bo.Right, op2, tableName, cols)
	case "MATCH", "LIKE", "GLOB", "REGEXP":
		// Infix MATCH/LIKE/GLOB/REGEXP: SQLite's parser rewrites these into
		// the two-argument function form op(left, right) (parse.y likeop
		// rule), which attaches on the vtab-column argument with the other
		// operand as the value — so both operand orders offer a constraint.
		// "NOT <op>" (rule 209) never reaches here and is not offered.
		if aux, ok := vtabAuxOpForName(op); ok {
			classifyVtabEitherSide(b, conjunct, bo.Left, bo.Right, aux, tableName, cols)
		}
	}
}

// classifyVtabEitherSide offers one constraint whose column operand may sit
// on either side of the term (whereexpr.c isAuxiliaryVtabOperator's SWAP
// loop): the first operand resolving to a vtab column anchors the
// constraint, the other operand is the value.
func classifyVtabEitherSide(b *vtabPlanBuilder, conjunct sql.Expr, left, right sql.Expr, op vtab.IndexConstraintOp, tableName string, cols vtabColumnIndex) {
	if col, ok := cols.resolve(left, tableName); ok {
		b.add(conjunct, col, op, b.usable(right), false)
		return
	}
	if col, ok := cols.resolve(right, tableName); ok {
		b.add(conjunct, col, op, b.usable(left), false)
	}
}

// classifyVtabRange offers the four range operators, mirroring the operator
// when the column is the RIGHT operand (5 < col ⇔ col > 5 — where.c
// exprAnalyze commutes the term so the column leads).
func classifyVtabRange(b *vtabPlanBuilder, conjunct sql.Expr, op string, left, right sql.Expr, tableName string, cols vtabColumnIndex) {
	if col, ok := cols.resolve(left, tableName); ok {
		b.add(conjunct, col, vtabRangeOp(op), b.usable(right), false)
		return
	}
	if col, ok := cols.resolve(right, tableName); ok {
		b.add(conjunct, col, vtabRangeOp(vtabMirrorRangeOp(op)), b.usable(left), false)
	}
}

// classifyVtabFuncCall ports isAuxiliaryVtabOperator's function-call forms
// (whereexpr.c:373): match/glob/like/regexp(expr, vtab_column) attach on the
// SECOND argument with the first as the value; any other two-argument
// function attaches on the FIRST argument when the module's xFindFunction
// (overloader) returns at least vtab.IndexConstraintFunction, with the
// second argument as the value.
func classifyVtabFuncCall(b *vtabPlanBuilder, conjunct sql.Expr, fn *sql.FuncCall, tableName string, cols vtabColumnIndex, overloader vtab.FunctionOverloader) {
	if len(fn.Args) != 2 {
		return
	}
	if col, ok := cols.resolve(fn.Args[1], tableName); ok {
		if aux, isAux := vtabAuxOpForName(fn.Name); isAux {
			b.add(conjunct, col, aux, b.usable(fn.Args[0]), false)
			return
		}
	}
	if overloader == nil {
		return
	}
	col, ok := cols.resolve(fn.Args[0], tableName)
	if !ok {
		return
	}
	if code := overloader.FindFunction(fn.Name, 2); code >= int(vtab.IndexConstraintFunction) {
		b.add(conjunct, col, vtab.IndexConstraintOp(code), b.usable(fn.Args[1]), false)
	}
}

// addVtabLimitConstraints ports sqlite3WhereAddLimit (whereexpr.c:1652):
// LIMIT/OFFSET are offered as auxiliary constraints (OFFSET first, then
// LIMIT) only when
//
//	(1) the statement has a LIMIT clause, and
//	(2) it is not a GROUP BY / DISTINCT / aggregate query, and
//	(4) every WHERE conjunct qualified as a vtab constraint (SQLite: no
//	    WHERE term will be withheld from xBestIndex), and
//	(5) the ORDER BY clause, if any, is all plain column references of this
//	    vtab (SQLite checks TK_COLUMN strictly — COLLATE-wrapped terms
//	    disqualify here even when allocateIndexInfo accepted them).
//
// Condition (3) — exactly one FROM term holding the vtab — is the caller's
// contract (VtabScanOptions materializes one vtab). Compound members never
// reach this path in frigolite. The aux terms carry Column 0: SQLite inserts
// them with a zeroed WhereTerm (whereClauseInsert's memset), so iColumn is
// 0 and consumers dispatch on Op alone.
func addVtabLimitConstraints(b *vtabPlanBuilder, opts *VtabScanOptions, cols vtabColumnIndex, tableName string) {
	if opts.Limit == nil || opts.GroupBy != nil || opts.Distinct || opts.HasAggregate {
		return
	}
	if !b.allQualify || !vtabPlainOrderBy(opts, cols, tableName) {
		return
	}
	if opts.Offset != nil {
		b.add(opts.Offset, 0, vtab.IndexConstraintOffset, vtabConstIntOk(opts.Offset), false)
	}
	b.add(opts.Limit, 0, vtab.IndexConstraintLimit, vtabConstIntOk(opts.Limit), false)
}

// vtabPlainOrderBy implements sqlite3WhereAddLimit's condition (5): every
// ORDER BY term must be a plain (non-COLLATE-wrapped) column reference of
// this vtab (rowid included); any other expression disqualifies.
func vtabPlainOrderBy(opts *VtabScanOptions, cols vtabColumnIndex, tableName string) bool {
	for _, term := range opts.OrderBy {
		cr, ok := term.Expr.(*sql.ColumnRef)
		if !ok {
			return false
		}
		if _, isCol := cols.resolve(cr, tableName); !isCol {
			return false
		}
	}
	return true
}

// vtabOrderByTerms ports the ORDER BY eligibility loop of where.c
// allocateIndexInfo: constant terms are skipped; a term qualifies when it is
// a (possibly COLLATE-wrapped) plain column reference of this vtab, and a
// COLLATE wrapper must match the column's declared collation (frigolite vtab
// declared columns carry no COLLATE, so BINARY — where.c falls back to
// sqlite3StrBINARY when the column has no declared collation). The first
// non-qualifying term cancels aOrderBy entirely (SQLite breaks the loop); a
// NULLS-ordering override that makes NULL sort largest
// (KEYINFO_ORDER_BIGNULL: NULLS LAST under ASC, NULLS FIRST under DESC)
// does the same, because virtual tables cannot honor it. Returns nil when
// the terms do not qualify.
// vtabDistinctColumns returns the DISTINCT's select-list expressions (the
// WHERE_DISTINCTBY parity's ordering candidates).
func vtabDistinctColumns(s *sql.SelectStmt) []sql.Expr {
	if !s.Distinct {
		return nil
	}
	out := make([]sql.Expr, 0, len(s.Columns))
	for _, c := range s.Columns {
		if c.Expr != nil {
			out = append(out, c.Expr)
		}
	}
	return out
}

func vtabOrderByTerms(opts *VtabScanOptions, tableName string, columnNames []string) []vtab.IndexOrderBy {
	// WHERE_GROUPBY / WHERE_DISTINCTBY parity: GROUP BY and DISTINCT terms are
	// the ordering candidates when there is no statement ORDER BY.
	if len(opts.OrderBy) == 0 && opts.Distinct && len(opts.GroupBy) == 0 && len(opts.DistinctCols) > 0 {
		out, ok := vtabPlainOrderTerms(opts.DistinctCols, newVtabColumnIndex(columnNames), tableName)
		if !ok {
			return nil
		}
		return out
	}
	if len(opts.OrderBy) == 0 && len(opts.GroupBy) > 0 {
		out, ok := vtabPlainOrderTerms(opts.GroupBy, newVtabColumnIndex(columnNames), tableName)
		if !ok {
			return nil
		}
		return out
	}
	if len(opts.OrderBy) == 0 {
		return nil
	}
	out, ok := vtabOrderedOrderTerms(opts.OrderBy, newVtabColumnIndex(columnNames), tableName)
	if !ok {
		return nil
	}
	return out
}

// vtabPlainOrderTerms resolves DISTINCT/GROUP BY terms without direction flags.
func vtabPlainOrderTerms(terms []sql.Expr, cols vtabColumnIndex, tableName string) ([]vtab.IndexOrderBy, bool) {
	var out []vtab.IndexOrderBy
	for _, term := range terms {
		if isVtabConstExpr(term) {
			continue
		}
		col, ok := vtabOrderTermIndex(term, cols, tableName)
		if !ok {
			return nil, false
		}
		out = append(out, vtab.IndexOrderBy{Column: col})
	}
	return out, true
}

// vtabOrderedOrderTerms resolves statement ORDER BY terms with direction flags.
func vtabOrderedOrderTerms(terms []sql.OrderByTerm, cols vtabColumnIndex, tableName string) ([]vtab.IndexOrderBy, bool) {
	var out []vtab.IndexOrderBy
	for _, term := range terms {
		if isVtabConstExpr(term.Expr) {
			continue // constant ORDER BY terms are skipped in both loops
		}
		if vtabBigNullOrdering(term) {
			return nil, false
		}
		col, ok := vtabOrderTermIndex(term.Expr, cols, tableName)
		if !ok {
			return nil, false
		}
		out = append(out, vtab.IndexOrderBy{Column: col, Desc: term.Desc})
	}
	return out, true
}

// vtabOrderTermIndex resolves one ordering expression to a vtab column index.
func vtabOrderTermIndex(expr sql.Expr, cols vtabColumnIndex, tableName string) (int, bool) {
	colExpr, collateName, ok := vtabOrderColumn(expr)
	if !ok {
		return 0, false
	}
	col, ok := cols.resolve(colExpr, tableName)
	if !ok {
		return 0, false
	}
	if collateName != "" && col >= 0 && !strings.EqualFold(collateName, "BINARY") {
		return 0, false
	}
	return col, true
}

// vtabDistinctHint computes the sqlite3_vtab_distinct() hint (where.c
// allocateIndexInfo eDistinct): 2 for a DISTINCT scan, 1 for a GROUP BY
// scan. (SQLite's 2+WHERE_SORTBYGROUP state and the rowidUsed guard are not
// modeled.)
func vtabDistinctHint(opts *VtabScanOptions) int {
	// The empirical sqlite3_vtab_distinct mapping (bestindexF's baked wants:
	// the 2.3/2.4/2.5/2.8 cases):
	// - the GROUP BY's terms offered as the ordering candidates (the
	//   WHERE_GROUPBY parity) → 1 (the consumption only requires the groups
	//   contiguous);
	// - the DISTINCT without a statement ORDER BY → 2 (the WHERE_DISTINCTBY
	//   parity: the DISTINCT's own select-list columns are the offered
	//   ordering, the vacuous match for the empty ordering);
	// - the DISTINCT with a statement ORDER BY → 3 (the ordering + the
	//   DISTINCT's dedup both signaled);
	// - otherwise 0.
	if len(opts.GroupBy) > 0 {
		return 1
	}
	if opts.Distinct {
		if len(opts.OrderBy) > 0 {
			return 3
		}
		return 2
	}
	return 0
}

// fillVtabColsUsed computes the colUsed bitmask (where.c allocateIndexInfo:
// pIdxInfo->colUsed = pSrc->colUsed) as the OR of opts.ColUsed (when the
// caller computed it directly) and the RefColumnNames ∩ columnNames
// intersection. A rowid reference (rowid/_rowid_/oid) sets every declared
// column bit — a simplification of where.c's set-all-PK-bits rule for
// WITHOUT ROWID tables, mirroring the "rowid use may touch any column"
// contract. RefAllColumns (SELECT * / t.*) sets all bits. Bit 62 represents
// column >=62 (sqlite3 colUsed semantics; its bit 63 is unused).
func fillVtabColsUsed(ii *vtab.IndexInfo, opts *VtabScanOptions, columnNames []string) {
	ii.ColsUsed = opts.ColUsed
	all := opts.RefAllColumns
	for _, name := range opts.RefColumnNames {
		if isRowIDName(strings.ToLower(name)) {
			all = true
			continue
		}
		for i, cn := range columnNames {
			if strings.EqualFold(cn, name) {
				vtabSetColUsedBit(ii, i)
				break
			}
		}
	}
	if all {
		n := len(columnNames)
		if n > 63 {
			n = 63
		}
		for i := 0; i < n; i++ {
			vtabSetColUsedBit(ii, i)
		}
	}
}

// vtabSetColUsedBit sets colUsed bit col, clamping to bit 62.
func vtabSetColUsedBit(ii *vtab.IndexInfo, col int) {
	if col > 62 {
		col = 62
	}
	ii.ColsUsed |= uint64(1) << uint(col)
}

// classifyVtabRowValue handles row-value comparison conjuncts against a
// vtab (whereexpr.c's TK_ROW exprAnalyze): `(a, b) = (9, 10)` offers one EQ
// constraint per element with a synthetic per-element conjunct (the xFilter
// value resolves through VtabConjunctValue's binary path); an ordering
// comparison offers only the FIRST element's constraint (the row-value's
// first-difference rule — `(a, b) < ('d', 'e')` gives `a <= 'd'` and the
// rest stays residual). IN splits like EQ, with the value side narrowed to
// the matching subquery column.
func classifyVtabRowValue(b *vtabPlanBuilder, conjunct sql.Expr, bo *sql.BinaryOp, tableName string, cols vtabColumnIndex) bool {
	op := strings.ToUpper(bo.Operator)
	switch op {
	case "=", "==", "<", "<=", ">", ">=":
	default:
		return false
	}
	lRow, lOk := unwrapParenExpr(bo.Left).(*sql.RowValue)
	if !lOk || len(lRow.Values) == 0 {
		return false
	}
	// The value side is either a row value of constants or a subquery
	// whose projected columns are the elements.
	rElems, rSub, ok := vtabRowValueRightSide(bo.Right, len(lRow.Values))
	if !ok {
		return false
	}
	terms := len(lRow.Values)
	eqSplit := op == "=" || op == "=="
	if !eqSplit {
		terms = 1 // ordering: the first-difference prefix only
	}
	offered := 0
	for i := 0; i < terms; i++ {
		col, ok := cols.resolve(lRow.Values[i], tableName)
		if !ok {
			continue
		}
		var value sql.Expr
		if rSub != nil {
			narrowed := *rSub.Select
			narrowed.Columns = []sql.SelectColumn{rSub.Select.Columns[i]}
			value = &sql.Subquery{Select: &narrowed}
		} else {
			value = rElems[i]
		}
		if !b.usable(value) {
			continue
		}
		addVtabRowValueConstraint(b, conjunct, lRow.Values[i], value, op, col, eqSplit)
		offered++
	}
	return offered > 0
}

// vtabRowValueRightSide resolves the value side of a row-value comparison:
// a row value of constants or a subquery whose projections are the elements.
// A subquery with the wrong projection count cannot be split and is declined.
func vtabRowValueRightSide(right sql.Expr, leftLen int) ([]sql.Expr, *sql.Subquery, bool) {
	if rRow, ok := unwrapParenExpr(right).(*sql.RowValue); ok {
		return rRow.Values, nil, true
	}
	if sub, ok := unwrapParenExpr(right).(*sql.Subquery); ok {
		if len(sub.Select.Columns) != leftLen {
			return nil, nil, false
		}
		return nil, sub, true
	}
	return nil, nil, false
}

// addVtabRowValueConstraint offers one per-element constraint. EQ splits
// fully implement the comparison (so the original conjunct leaves the residual);
// ordering splits only offer the first-difference prefix and keep the full
// row-value comparison in the residual (rowvalue5-1.16).
func addVtabRowValueConstraint(b *vtabPlanBuilder, conjunct, expr, value sql.Expr, op string, col int, eqSplit bool) {
	synthetic := &sql.BinaryOp{Left: expr, Right: value, Operator: op}
	if eqSplit {
		b.rememberOrigin(synthetic, conjunct)
	}
	offeredOp := vtabRowValueOfferedOp(op, eqSplit)
	b.add(synthetic, col, vtabOpFor(offeredOp), b.usable(value), false)
}

// vtabRowValueOfferedOp widens strict ordering operators for the first-
// difference prefix: `(a, b) < (x, y)` offers `a <= x` (a < x OR (a = x AND
// b < y)). Equality splits keep the original operator.
func vtabRowValueOfferedOp(op string, eqSplit bool) string {
	if eqSplit {
		return op
	}
	switch op {
	case "<":
		return "<="
	case ">":
		return ">="
	}
	return op
}

// vtabOpFor maps the comparison operator to its constraint kind.
func vtabOpFor(op string) vtab.IndexConstraintOp {
	switch strings.ToUpper(op) {
	case "=", "==":
		return vtab.IndexConstraintEq
	case "<":
		return vtab.IndexConstraintLt
	case "<=":
		return vtab.IndexConstraintLe
	case ">":
		return vtab.IndexConstraintGt
	case ">=":
		return vtab.IndexConstraintGe
	}
	return vtab.IndexConstraintEq
}
