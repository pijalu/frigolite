// Package exec — JOIN execution functions extracted from select.go (file-level SRP).
// All functions remain methods on *SelectEngine in package internal/exec.
package execquery

import (
	"fmt"
	"strings"

	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/storage"
	"github.com/pijalu/frigolite/internal/util"
)

// execJoins — top-level orchestrator

// execJoins processes all JOIN clauses in a SELECT statement, returning the
// combined row maps and column definitions after all joins are applied.
func (e *SelectEngine) execJoins(s *sql.SelectStmt, baseMaps []RowMap, baseDefs []sql.ColumnDef) ([]RowMap, []sql.ColumnDef, error) {
	if err := e.validateJoinOnClauses(s); err != nil {
		return nil, nil, err
	}
	// SQLite allows output column aliases (e.g., "SELECT (+a)b ... ON z=b")
	// to be referenced in ON clauses. Collect them so validation passes.
	plainNames := collectJoinPlainNames(s, baseDefs)
	leftName := aliasOrName(s.From.Name, s.From.As)
	currentMaps, currentDefs := baseMaps, baseDefs
	lastTableName := leftName // immediate left table of the next join

	// Empty-table short-circuit (SQLite query planner).
	maps, defs, done, shortErr := e.emptyJoinShortCircuit(s, baseMaps, baseDefs)
	if shortErr != nil {
		return nil, nil, shortErr
	}
	if done {
		return maps, defs, nil
	}

	for i := range s.Joins {
		// The delivery pick for this operand drives its materialization
		// order (the permutation inside materializeTableJoin); nil when
		// the ORDER BY claim is absent or this operand keeps table order.
		if e.joinDelivery != nil && e.joinDelivery.delivered {
			e.joinInnerPick = e.joinDelivery.picks[i]
		} else {
			e.joinInnerPick = nil
		}
		maps, defs, name, err := e.applyJoin(
			s, s.Joins[i], currentMaps, currentDefs, leftName, lastTableName, plainNames)
		e.joinInnerPick = nil
		if err != nil {
			return nil, nil, err
		}
		currentMaps = maps
		currentDefs = defs
		lastTableName = name
	}
	return currentMaps, currentDefs, nil
}

// applyJoin processes a single JOIN clause, returning the combined maps,
// combined defs, and the (possibly aliased) right table name.
func (e *SelectEngine) applyJoin(
	s *sql.SelectStmt, join sql.JoinClause,
	currentMaps []RowMap, currentDefs []sql.ColumnDef,
	leftName, lastTableName string, plainNames map[string]bool,
) ([]RowMap, []sql.ColumnDef, string, error) {
	rightMaps, rightDefs, tableName, corrLeftIdx, err := e.prepareJoinRight(s, join, currentMaps)
	if err != nil {
		return nil, nil, "", err
	}
	effectiveOn, naturalCols := e.setupJoinEffectiveOn(join, currentDefs, rightDefs, lastTableName, tableName)
	if err := e.validateJoinOnAndEcho(join, effectiveOn, rightDefs, lastTableName, tableName, plainNames); err != nil {
		return nil, nil, "", err
	}
	autoIndex := e.buildJoinAutoIndex(effectiveOn, rightMaps, rightDefs, lastTableName, tableName)
	e.usingAutoIndex = autoIndex != nil
	if corrLeftIdx == nil {
		rightMaps, effectiveOn = e.maybePrefilterJoinRight(join, effectiveOn, rightMaps, tableName)
	}
	combinedDefs, rightDefsNamed, filteredRightIndices, mergedUsingCols := e.buildJoinColumnDefs(
		currentDefs, rightDefs, join, effectiveOn, naturalCols, tableName)
	isRightOrFull := joinTypeHas(join.JoinType, "RIGHT") || joinTypeHas(join.JoinType, "FULL")
	matchedRight := make([]bool, len(rightMaps))
	combinedMaps := e.runJoinNestedLoop(
		s, join, currentMaps, rightMaps, corrLeftIdx,
		lastTableName, tableName, leftName, effectiveOn,
		autoIndex, currentDefs, rightDefs, isRightOrFull, matchedRight)
	combinedMaps = e.finishJoinRows(combinedMaps, rightMaps, matchedRight,
		currentMaps, currentDefs, rightDefs, rightDefsNamed, filteredRightIndices, mergedUsingCols,
		join, naturalCols, tableName, leftName, lastTableName, isRightOrFull)
	return combinedMaps, combinedDefs, tableName, nil
}

// prepareJoinRight materializes and normalizes the right operand's rows.
func (e *SelectEngine) prepareJoinRight(
	s *sql.SelectStmt, join sql.JoinClause, currentMaps []RowMap,
) ([]RowMap, []sql.ColumnDef, string, []int, error) {
	rightMaps, rightDefs, tableName, corrLeftIdx, err := e.materializeJoinRight(s, join, currentMaps)
	if err != nil {
		return nil, nil, "", nil, err
	}
	// Correlated right rows stay paired positionally with corrLeftIdx. Filtering
	// or reordering only rightMaps would corrupt that provenance. A delivery
	// pick already fixed this operand's order (C's index walk) — the
	// automatic-index reordering must not overwrite it.
	if plainInnerJoin(join) && corrLeftIdx == nil && e.joinInnerPick == nil {
		rightMaps = e.orderJoinRightByAutomaticIndex(s.Where, rightMaps, rightDefs, tableName)
	}
	normalizeJoinRightRows(rightMaps)
	if join.Table.JoinGroup {
		markJoinGroupRows(rightMaps, rightDefs)
	}
	return rightMaps, rightDefs, tableName, corrLeftIdx, nil
}

// normalizeJoinRightRows moves the positional marker onto the join-group key.
func normalizeJoinRightRows(rightMaps []RowMap) {
	for _, row := range rightMaps {
		if positional, ok := row[positionalRowKey]; ok {
			row["__frigolite_join_group_values__"] = positional
			delete(row, positionalRowKey)
		}
	}
}

// markJoinGroupRows marks right rows when a join group exposes a rowid alias.
func markJoinGroupRows(rightMaps []RowMap, rightDefs []sql.ColumnDef) {
	for _, def := range rightDefs {
		if IsRowIDName(def.Name) {
			for _, row := range rightMaps {
				row[joinGroupRowidAliasKey] = true
			}
			return
		}
	}
}

// validateJoinOnAndEcho runs the echo-module handshake and ON validation.
func (e *SelectEngine) validateJoinOnAndEcho(
	join sql.JoinClause, effectiveOn sql.Expr, rightDefs []sql.ColumnDef,
	lastTableName, tableName string, plainNames map[string]bool,
) error {
	if err := e.echoJoinBestIndex(lastTableName, effectiveOn); err != nil {
		return err
	}
	if err := e.echoJoinBestIndex(tableName, effectiveOn); err != nil {
		return err
	}
	addRightDefNames(rightDefs, plainNames)
	if jt := join.JoinType; joinTypeHas(jt, "LEFT") || joinTypeHas(jt, "RIGHT") {
		return validateOnColumnRefs(effectiveOn, plainNames)
	}
	return nil
}

// buildJoinColumnDefs merges USING/NATURAL columns and returns the indices
// needed to render the right side's positional values.
func (e *SelectEngine) buildJoinColumnDefs(
	currentDefs, rightDefs []sql.ColumnDef, join sql.JoinClause,
	effectiveOn sql.Expr, naturalCols map[string]bool, tableName string,
) ([]sql.ColumnDef, []sql.ColumnDef, []int, map[string]bool) {
	usingJoin := len(join.Using) > 0 || len(naturalCols) > 0
	filteredRightDefs := e.filterUsingColumns(rightDefs, effectiveOn, naturalCols, usingJoin)
	filteredRightIndices := filteredUsingColumnIndices(rightDefs, join, naturalCols, usingJoin)
	mergedUsingCols := make(map[string]bool, len(join.Using)+len(naturalCols))
	for _, col := range join.Using {
		mergedUsingCols[strings.ToLower(col)] = true
	}
	for col := range naturalCols {
		mergedUsingCols[strings.ToLower(col)] = true
	}
	rightDefsNamed := e.prefixRightColDefs(filteredRightDefs, currentDefs, tableName)
	combinedDefs := append(append([]sql.ColumnDef{}, currentDefs...), rightDefsNamed...)
	return combinedDefs, rightDefsNamed, filteredRightIndices, mergedUsingCols
}

// finishJoinRows adds unmatched RIGHT/FULL rows and stamps positional values.
func (e *SelectEngine) finishJoinRows(
	combinedMaps, rightMaps []RowMap, matchedRight []bool,
	currentMaps []RowMap, currentDefs, rightDefs, rightDefsNamed []sql.ColumnDef, filteredRightIndices []int,
	mergedUsingCols map[string]bool, join sql.JoinClause, naturalCols map[string]bool,
	tableName, leftName, lastTableName string, isRightOrFull bool,
) []RowMap {
	if isRightOrFull {
		for ri, rm := range rightMaps {
			if !matchedRight[ri] {
				combinedMaps = append(combinedMaps, e.buildRightJoinUnmatched(rm, currentMaps, currentDefs, rightDefsNamed, mergedUsingCols, tableName, leftName))
			}
		}
	}
	for _, row := range combinedMaps {
		leftValues := append([]interface{}(nil), joinSideValues(row, positionalRowKey, currentDefs, lastTableName)...)
		if isRightOrFull {
			mergeRightUsingValues(leftValues, row, currentDefs, rightDefs, join, naturalCols, lastTableName)
		}
		rightValues := joinSideValuesByIndices(row, "__frigolite_join_group_values__", rightDefs, filteredRightIndices, tableName)
		row[positionalRowKey] = append(leftValues, rightValues...)
	}
	return combinedMaps
}

// echoJoinBestIndex offers the join's effective ON terms to an echo module
// operand's xBestIndex (test8.c echoBestIndex via the engine): a constraint
// the module claims despite usable==0 is a malfunction naming the vtab
// (vtab6-11.4.x). Non-echo operands are skipped.
func (e *SelectEngine) echoJoinBestIndex(tableName string, effectiveOn sql.Expr) error {
	err, ok := e.ctx.EchoJoinBestIndexPlan(tableName, effectiveOn)
	if ok && err != nil {
		return err
	}
	return nil
}

// setupJoinEffectiveOn returns the effective ON expression and the set of
// NATURAL-join common columns (nil for non-NATURAL joins). For NATURAL JOIN it
// auto-generates USING conditions; for a USING clause it generates equality
// conditions when no ON was already produced (NATURAL + USING).
func (e *SelectEngine) setupJoinEffectiveOn(join sql.JoinClause, currentDefs, rightDefs []sql.ColumnDef, leftName, tableName string) (sql.Expr, map[string]bool) {
	effectiveOn := join.On
	var naturalCols map[string]bool
	if isNaturalJoinType(join.JoinType) {
		naturalCols = naturalJoinCommonCols(currentDefs, rightDefs)
		effectiveOn = e.generateNaturalJoinOn(currentDefs, rightDefs, leftName, tableName)
	}
	if len(join.Using) > 0 && effectiveOn == nil {
		effectiveOn = e.generateUsingJoinOn(join.Using, leftName, tableName)
	}
	return effectiveOn, naturalCols
}

// maybePrefilterJoinRight pre-filters the right table rows when the ON clause
// references only right-table columns (the condition is independent of the left
// row). RIGHT/FULL joins keep all right rows for unmatched tracking. Returns the
// (possibly filtered) right maps and the (possibly nil-ed) ON expression.
func (e *SelectEngine) maybePrefilterJoinRight(join sql.JoinClause, effectiveOn sql.Expr, rightMaps []RowMap, tableName string) ([]RowMap, sql.Expr) {
	if joinTypeHas(join.JoinType, "RIGHT") || joinTypeHas(join.JoinType, "FULL") {
		return rightMaps, effectiveOn
	}
	if filtered, ok := e.prefilterJoinRightOnly(effectiveOn, rightMaps, tableName); ok {
		return filtered, nil
	}
	return rightMaps, effectiveOn
}

// runJoinNestedLoop performs the nested-loop join of currentMaps (left) against
// rightMaps (right), appending combined rows to the result. When the planner
// determines a comma/cross join should swap its scan order, iterates right-outer
// / left-inner to match SQLite's preferred scan order.
func (e *SelectEngine) runJoinNestedLoop(
	s *sql.SelectStmt, join sql.JoinClause,
	currentMaps, rightMaps []RowMap, corrLeftIdx []int,
	lastTableName, tableName, leftName string, effectiveOn sql.Expr,
	autoIndex map[interface{}][]joinIndexEntry, currentDefs, rightDefs []sql.ColumnDef,
	isRightOrFull bool, matchedRight []bool,
) []RowMap {
	var combinedMaps []RowMap
	swapJoin := corrLeftIdx == nil && e.shouldSwapCommaJoin(s, join, lastTableName, tableName)
	if swapJoin && e.joinDelivery != nil && e.joinDelivery.delivered {
		swapJoin = false
	}
	if swapJoin {
		return e.swappedJoinMaps(currentMaps, rightMaps, tableName, lastTableName)
	}
	orArms := e.joinInnerOrArms(s, join, currentDefs, rightDefs, lastTableName, tableName)
	for leftIdx, leftMap := range currentMaps {
		e.runJoinNestedLeftRow(leftIdx, leftMap, rightMaps, corrLeftIdx, orArms, join, effectiveOn,
			autoIndex, rightDefs, isRightOrFull, matchedRight, lastTableName, tableName, leftName, &combinedMaps)
	}
	return combinedMaps
}

// swappedJoinMaps emits a comma join with the right operand as the outer loop.
func (e *SelectEngine) swappedJoinMaps(currentMaps, rightMaps []RowMap, tableName, lastTableName string) []RowMap {
	var combined []RowMap
	for _, rightMap := range rightMaps {
		for _, leftMap := range currentMaps {
			combined = append(combined, e.buildCombinedRowMap(leftMap, rightMap, tableName, lastTableName))
		}
	}
	return combined
}

// runJoinNestedLeftRow joins one left row, using the OR-arm pass only when it
// can replace the full right sweep (RIGHT/FULL tracking needs that sweep).
func (e *SelectEngine) runJoinNestedLeftRow(
	leftIdx int, leftMap RowMap, rightMaps []RowMap, corrLeftIdx []int, orArms []sql.Expr,
	join sql.JoinClause, effectiveOn sql.Expr, autoIndex map[interface{}][]joinIndexEntry,
	rightDefs []sql.ColumnDef, isRightOrFull bool, matchedRight []bool,
	lastTableName, tableName, leftName string, combinedMaps *[]RowMap,
) {
	effectiveJoin := join
	if effectiveOn != join.On {
		effectiveJoin.On = effectiveOn
	}
	rowRightMaps, rowCorrLeft := selectCorrelatedRightMaps(rightMaps, corrLeftIdx, leftIdx)
	if orArms != nil && rowCorrLeft == nil && !isRightOrFull {
		matched := e.orArmJoinRows(leftMap, rightMaps, orArms, effectiveOn, combinedMaps, lastTableName, tableName)
		e.appendUnmatchedLeftJoin(matched, join.JoinType, leftMap, rightDefs, tableName, leftName, combinedMaps)
		return
	}
	matched := e.processJoinRowTrackingRight(
		leftMap, rowRightMaps, combinedMaps, lastTableName, tableName, effectiveJoin,
		rightDefs, autoIndex, isRightOrFull, matchedRight, leftIdx, rowCorrLeft)
	e.appendUnmatchedLeftJoin(matched, join.JoinType, leftMap, rightDefs, tableName, leftName, combinedMaps)
}

// appendUnmatchedLeftJoin NULL-pads an unmatched left row for LEFT/FULL joins.
func (e *SelectEngine) appendUnmatchedLeftJoin(matched bool, joinType string, leftMap RowMap, rightDefs []sql.ColumnDef, tableName, leftName string, combinedMaps *[]RowMap) {
	if !matched && (joinTypeHas(joinType, "LEFT") || joinTypeHas(joinType, "FULL")) {
		*combinedMaps = append(*combinedMaps, e.buildLeftJoinRow(leftMap, rightDefs, tableName, leftName))
	}
}

// emptyJoinShortCircuit

// emptyJoinShortCircuit implements the SQLite query-planner empty-table
// short-circuit: when the FROM table has zero rows, every join result is empty
// (a LEFT JOIN with an empty left side yields no rows either); when a
// non-LEFT join operand is a plain table with zero rows, the
// INNER/CROSS/comma join result is empty. Returns done=true when the caller
// should return the given maps immediately.
func (e *SelectEngine) emptyJoinShortCircuit(s *sql.SelectStmt, baseMaps []RowMap, baseDefs []sql.ColumnDef) ([]RowMap, []sql.ColumnDef, bool, error) {
	if len(s.Joins) == 0 {
		return baseMaps, baseDefs, false, nil
	}
	// A RIGHT/FULL JOIN with an empty left side still returns the right
	// rows NULL-padded. The empty-base short-circuit below must not swallow those.
	if len(baseMaps) == 0 && !joinsHaveRightOrFull(s.Joins) {
		// The result is empty (no rows), but the output COLUMN definitions
		// must still reflect every joined table (a bare * over an empty
		// cross join reports all source columns). Merge the right-side
		// column defs before returning the empty base.
		merged := baseDefs
		for _, join := range s.Joins {
			rightMaps, rightDefs, _, _, err := e.materializeJoinRight(s, join, nil)
			if err != nil {
				// Materialization errors (no such table/column, TVF argument
				// scope violations) must surface even when the left side is
				// empty: SQLite reports prepare-time errors regardless of the
				// join cardinality.
				return nil, nil, false, err
			}
			_ = rightMaps
			// NATURAL JOIN / USING merge common columns into the left; the
			// empty-base column set must reflect that merge too.
			effectiveOn, naturalCols := e.setupJoinEffectiveOn(join, baseDefs, rightDefs, s.From.Name, join.Table.Name)
			usingJoin := len(join.Using) > 0 || len(naturalCols) > 0
			filteredRightDefs := e.filterUsingColumns(rightDefs, effectiveOn, naturalCols, usingJoin)
			merged = append(merged, filteredRightDefs...)
		}
		return baseMaps, merged, true, nil
	}
	for i, join := range s.Joins {
		// An empty non-LEFT join empties the running result — UNLESS a later
		// RIGHT/FULL join would still emit its unmatched right rows NULL-padded
		// (e.g. t1 JOIN t3 ON ... RIGHT JOIN t2 ON TRUE with t3 empty).
		if joinIsEmptyNonLeft(e, join) && !joinsHaveRightOrFull(s.Joins[i+1:]) {
			return baseMaps[:0], baseDefs, true, nil
		}
	}
	return baseMaps, baseDefs, false, nil
}

// joinsHaveRightOrFull reports whether any join in the list is RIGHT or FULL.
func joinsHaveRightOrFull(joins []sql.JoinClause) bool {
	for _, join := range joins {
		if joinTypeHas(join.JoinType, "RIGHT") || joinTypeHas(join.JoinType, "FULL") {
			return true
		}
	}
	return false
}

// joinIsEmptyNonLeft reports whether a non-LEFT join's plain-table right operand
// has zero rows (which empties the INNER/CROSS/comma result).
func joinIsEmptyNonLeft(e *SelectEngine, join sql.JoinClause) bool {
	if joinTypeHas(join.JoinType, "LEFT") || joinTypeHas(join.JoinType, "FULL") {
		return false
	}
	if join.Table.Subquery != nil || join.Table.Name == "" {
		return false
	}
	// A table-valued function operand (pragma_xxx(...) or a vtab function)
	// is not a plain table: its row count depends on its arguments and on
	// correlation with the left rows. FindTable's synthetic PRAGMA_*
	// fallback entry (schema.go) would report zero rows and wrongly empty
	// the join (pragma4-6.0: FROM pragma_table_list() JOIN
	// pragma_foreign_key_list(t.name, t.schema)).
	if join.Table.IsTabFunc || len(join.Table.Args) > 0 || isPragmaTableFunc(join.Table.Name) {
		return false
	}
	entry, _, err := e.ctx.FindTable(join.Table.Name)
	if err != nil || entry.RootPage <= 0 {
		return false
	}
	return e.tableRowCount(entry.Name) == 0
}

// materializeSubqueryJoin

// hasOuterRows reports whether the engine is executing inside an enclosing
// query with rows on the outer-resolution stack (a correlated subquery).
func (e *SelectEngine) hasOuterRows() bool {
	return e.outerRow != nil || len(e.OuterRows()) > 0
}

// materializeSubqueryJoin builds the right-side row maps and column defs for a
// derived-table subquery join operand.
func (e *SelectEngine) materializeSubqueryJoin(s *sql.SelectStmt, join sql.JoinClause) ([]RowMap, []sql.ColumnDef, string, []int, error) {
	// A derived table's refs must resolve within its own scope. When the
	// subquery runs inside an enclosing query whose rows are on the stack
	// (a correlated scalar/EXISTS subquery), SQLite allows the derived table
	// to reference the enclosing tables (tkt-54844eea3f: FROM t1 JOIN
	// (SELECT DISTINCT t3.c AS p FROM t2) AS x): the whole join re-
	// materializes once per outer row because the enclosing subquery is
	// re-executed per row. Without outer rows the reference is a true error.
	if bad := derivedTableBadColumnRef(join.Table.Subquery); bad != "" && !e.hasOuterRows() {
		return nil, nil, "", nil, fmt.Errorf("no such column: %s", bad)
	}
	// A parenthesized JOIN group is a non-lateral subquery: its expressions
	// (including TVF arguments) cannot reference the enclosing FROM tables.
	// A correlated derived table keeps normal outer visibility (its refs are
	// resolved against the enclosing rows, not the enclosing FROM scope).
	correlated := false
	if bad := derivedTableBadColumnRef(join.Table.Subquery); bad != "" {
		correlated = e.hasOuterRows()
	}
	savedDerived := e.derivedScope
	e.derivedScope = !correlated
	// The materialization scan is not a loop of the outer statement: C
	// flattens a derived "SELECT * FROM t" into the outer query's own loop,
	// so the outer statement's counters see no separate scan here. The
	// outer WHERE's single-table conjuncts push into the subquery first
	// (select.c pushDownWhereTerms).
	savedSuppress := e.suppressFullScanCounter
	e.suppressFullScanCounter = true
	subqResult := e.execSelect(e.pushDownWhereTermsIntoSub(join.Table, joinOperandRefs(s, &join.Table), s, join.Table.Subquery))
	e.suppressFullScanCounter = savedSuppress
	e.derivedScope = savedDerived
	if subqResult.Error != nil {
		return nil, nil, "", nil, subqResult.Error
	}
	// The derived table's column names are made unique
	// (sqlite3ColumnsFromExprList ":N" suffixing) so duplicate output names
	// (joined t1.*/t2.* stars) cannot collide in the row maps.
	rightDefs := resultColumnDefs(dedupDerivedColumnNames(subqResult.Columns))
	// C's sqlite3SubqueryColumnTypes copies each SELECT-list expression's
	// collation onto the derived table's Column (select.c:2427-2432). Without
	// this, `SELECT a COLLATE nocase ...` loses NOCASE in an outer join ON.
	if subqColls := e.selectOutputCollations(join.Table.Subquery); len(subqColls) == len(rightDefs) {
		for i, coll := range subqColls {
			if coll != "" {
				rightDefs[i].Collate = coll
			}
		}
	}
	tableName := joinTableName(join)
	synthetic := tableName == ""
	if synthetic {
		e.subqSeq++
		tableName = fmt.Sprintf("_subq%d", e.subqSeq)
	}
	// Build row maps from subquery result rows. When the subquery itself
	// joined tables (a parenthesized group), reuse its qualified row maps so
	// outer references like t4.a resolve; otherwise build plain maps.
	rightMaps := e.buildSubqueryRowMaps(subqResult, rightDefs, join.Table.Subquery, tableName, synthetic)
	if join.Table.JoinGroup {
		for _, def := range rightDefs {
			if IsRowIDName(def.Name) {
				for _, row := range rightMaps {
					row[joinGroupRowidAliasKey] = true
				}
				break
			}
		}
	}
	return rightMaps, rightDefs, tableName, nil, nil
}

// materializeViewJoin

// materializeViewJoin builds the right-side row maps and column defs for a
// view join operand.
func (e *SelectEngine) materializeViewJoin(join sql.JoinClause) ([]RowMap, []sql.ColumnDef, string, []int, error) {
	viewEntry, viewCtx, viewErr := e.ctx.FindView(join.Table.Name)
	if viewErr != nil {
		// Match the original behavior: a name that is neither a table nor a
		// view returns the table lookup error.
		_, _, tableErr := e.ctx.FindTable(join.Table.Name)
		return nil, nil, "", nil, tableErr
	}
	// Pin the view's schema while executing its body so unqualified table
	// references resolve in the view's own schema (with1 24.2: aux.v2's
	// body "SELECT * FROM v3" must resolve aux.v3, not main.v3).
	savedPin := e.schemaPin
	if viewCtx != nil && !viewCtx.IsTemp {
		e.schemaPin = viewCtx
	}
	viewResult := e.execSelectView(viewEntry)
	e.schemaPin = savedPin
	if viewResult.Error != nil {
		return nil, nil, "", nil, viewResult.Error
	}
	rightDefs, err := e.buildViewRightDefs(viewEntry, viewResult)
	if err != nil {
		return nil, nil, "", nil, err
	}
	tableName := joinTableName(join)
	rightMaps := buildViewRowMaps(viewResult, rightDefs, tableName)
	return rightMaps, rightDefs, tableName, nil, nil
}

// buildViewRightDefs builds the right-side column defs for a view join: declared
// column names override, then computed typed defs, then result column names.
func (e *SelectEngine) buildViewRightDefs(viewEntry *schema.Entry, viewResult *Result) ([]sql.ColumnDef, error) {
	viewDefs, err := e.ctx.ViewColumnDefs(viewEntry)
	if err != nil {
		return nil, err
	}
	declared := ViewDeclaredColumns(viewEntry.SQL)
	if len(declared) > 0 {
		return rebuildViewDefsWithNames(declared, viewDefs), nil
	}
	if len(viewDefs) > 0 {
		return viewDefs, nil
	}
	return resultColumnDefs(dedupDerivedColumnNames(viewResult.Columns)), nil
}

// rebuildViewDefsWithNames rebuilds view defs with explicitly declared column
// names, preserving the computed types/collations.
func rebuildViewDefsWithNames(declared []string, viewDefs []sql.ColumnDef) []sql.ColumnDef {
	named := make([]sql.ColumnDef, 0, len(declared))
	for i, colName := range declared {
		cd := sql.ColumnDef{Name: colName}
		if i < len(viewDefs) {
			cd.Type = viewDefs[i].Type
			cd.Collate = viewDefs[i].Collate
		}
		named = append(named, cd)
	}
	return named
}

// buildViewRowMaps builds right-side RowMaps from a view result, wrapping each
// value with its column affinity and adding table-qualified keys.
func buildViewRowMaps(viewResult *Result, rightDefs []sql.ColumnDef, tableName string) []RowMap {
	var rightMaps []RowMap
	for _, row := range viewResult.Rows {
		rightRowMap := make(RowMap)
		for i, val := range row {
			if i >= len(rightDefs) {
				continue
			}
			cd := rightDefs[i]
			cv := &util.ColumnValue{Value: val, Affinity: util.Affinity(cd.Type)}
			var mapped interface{} = cv
			if coll := cd.Collate; coll != "" && !strings.EqualFold(coll, "BINARY") {
				mapped = &CollatedValue{Value: cv, Collation: strings.ToUpper(coll)}
			}
			rightRowMap[cd.Name] = mapped
			rightRowMap[tableName+"."+cd.Name] = mapped
		}
		rightMaps = append(rightMaps, rightRowMap)
	}
	return rightMaps
}

// materializeTableJoin

// materializeTableJoin builds the right-side row maps and column defs for a
// real-table join operand (scanning the b-tree, or materializing a virtual
// table when RootPage == 0). A delivery pick permutes the rows into the
// pick index's stored key order — C's index walk for this loop (the
// ORDER-BY-serving walk, or the unconstrained operand's covering walk); the
// nested loop then emits the operand's rows in exactly the order C's index
// loop would.
func (e *SelectEngine) materializeTableJoin(s *sql.SelectStmt, join sql.JoinClause, tableEntry *schema.Entry, currentMaps []RowMap) ([]RowMap, []sql.ColumnDef, string, []int, error) {
	tableName := joinTableName(join)
	if tableEntry.RootPage == 0 {
		return e.materializeVirtualTableJoin(s, join, tableEntry, tableName, currentMaps)
	}
	rightDefs := e.ctx.ParseColumnDefs(tableEntry.Name, tableEntry.SQL)
	rightMaps, err := e.scanRealTableJoinRows(join.Table.Name, tableEntry.RootPage, rightDefs, tableEntry.SQL, !e.ctx.TableIsWithoutRowidEntry(tableEntry))
	if err != nil {
		return nil, nil, "", nil, err
	}
	if e.joinInnerPick != nil {
		e.permuteJoinRightToIndexOrder(rightMaps, tableEntry.Name, e.joinInnerPick)
	}
	return rightMaps, rightDefs, tableName, nil, nil
}

// materializeVirtualTableJoin materializes a virtual-table join operand
// (RootPage == 0). FTS3/4 and FTS5 tables have no materializable module
// instance (createdVTabModuleKind skips them — their documents live in the
// in-memory FTS engines), so they materialize through the FTS join helpers
// like the FROM-side scan does (fts3join 2.x: FROM ft2, ft3 WHERE x MATCH y).
// Created virtual tables declare their columns in the module schema, not in
// the CREATE VIRTUAL TABLE SQL text; use that schema here — parsing the
// CREATE statement yields no usable column definitions and consequently loses
// qualified references such as a.name. Constraints the module consumed
// (xBestIndex omit=1 — unionvtab's rowid/IPK ranges) are NOT re-checked; the
// join must evaluate the residual clause left after they were omitted.
// Full-source scans would otherwise lose rows to a re-applied range filter.
// Native rowids back <table>.rowid references in the residual WHERE
// (unionvtab.test 5.3: cc.rowid>c4.rowid), like the eponymous path.
func (e *SelectEngine) materializeVirtualTableJoin(s *sql.SelectStmt, join sql.JoinClause, tableEntry *schema.Entry, tableName string, currentMaps []RowMap) ([]RowMap, []sql.ColumnDef, string, []int, error) {
	if maps, defs, handled, err := e.materializeFTSJoin(tableEntry, tableName); handled {
		if err != nil {
			return nil, nil, "", nil, err
		}
		return maps, defs, tableName, nil, nil
	}
	outerRows := currentMaps
	if join.On == nil || len(outerRows) == 0 {
		outerRows = []RowMap{nil}
	}
	return e.materializeCreatedVTabJoinRows(s, join, tableEntry, tableName, outerRows)
}

// materializeFTSJoin handles the FTS3/4 and FTS5 virtual-table fast paths.
func (e *SelectEngine) materializeFTSJoin(tableEntry *schema.Entry, tableName string) ([]RowMap, []sql.ColumnDef, bool, error) {
	if ftsTable, ok := e.ctx.FTSTables()[tableEntry.Name]; ok {
		rightDefs := e.ctx.ParseColumnDefs(tableEntry.Name, tableEntry.SQL)
		return e.ftsJoinRowMaps(ftsTable, rightDefs, tableName), rightDefs, true, nil
	}
	if t5, ok := e.ctx.FTS5Tables()[tableEntry.Name]; ok {
		rightDefs := e.ctx.ParseColumnDefs(tableEntry.Name, tableEntry.SQL)
		rowids, allRows, err := fts5ScanRows(t5, rightDefs, nil)
		if err != nil {
			return nil, nil, true, err
		}
		maps := buildMaterializedRowMaps(&sql.SelectStmt{From: sql.TableRef{Name: tableName}}, rightDefs, allRows, rowids)
		return maps, rightDefs, true, nil
	}
	return nil, nil, false, nil
}

// materializeCreatedVTabJoinRows scans a created vtab once per outer row.
func (e *SelectEngine) materializeCreatedVTabJoinRows(
	s *sql.SelectStmt, join sql.JoinClause, tableEntry *schema.Entry,
	tableName string, outerRows []RowMap,
) ([]RowMap, []sql.ColumnDef, string, []int, error) {
	var defs []sql.ColumnDef
	var rightMaps []RowMap
	var corrLeftIdx []int
	joinPlanAware := false
	for leftIndex, outer := range outerRows {
		var residual sql.Expr
		callPlanAware := false
		curDefs, rows, rowids, err := e.materializeVTabJoinOuter(
			s, join, tableEntry.Name, tableName, outer, &residual, &callPlanAware)
		if err != nil {
			return nil, nil, "", nil, err
		}
		if defs == nil {
			defs = curDefs
		}
		joinPlanAware, corrLeftIdx = updateVTabJoinPlan(
			join.On != nil, leftIndex, callPlanAware, joinPlanAware, corrLeftIdx)
		if residual != nil {
			s.Where = residual
		}
		rightMaps, corrLeftIdx = appendVTabJoinRows(rightMaps, corrLeftIdx, rows, rowids, curDefs, tableName, joinPlanAware, leftIndex)
		if join.On != nil && !joinPlanAware {
			break
		}
	}
	return rightMaps, defs, tableName, corrLeftIdx, nil
}

// materializeVTabJoinOuter scans the created vtab for one join outer row.
func (e *SelectEngine) materializeVTabJoinOuter(
	s *sql.SelectStmt, join sql.JoinClause, name, tableName string, outer RowMap,
	residual *sql.Expr, callPlanAware *bool,
) ([]sql.ColumnDef, [][]interface{}, []int64, error) {
	opts := e.joinVtabScanOptions(s, join, tableName, outer, residual, callPlanAware)
	defs, rows, rowids, err, ok := e.ctx.MaterializeCreatedVTab(name, opts)
	if !ok {
		return nil, nil, nil, fmt.Errorf("no such table: %s", name)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	return defs, rows, rowids, nil
}

// updateVTabJoinPlan records the first outer row's plan-aware result.
func updateVTabJoinPlan(
	hasJoinOn bool, leftIndex int, callPlanAware, joinPlanAware bool, corrLeftIdx []int,
) (bool, []int) {
	if hasJoinOn && leftIndex == 0 {
		joinPlanAware = callPlanAware
		if joinPlanAware {
			corrLeftIdx = make([]int, 0)
		}
	}
	return joinPlanAware, corrLeftIdx
}

// joinVtabScanOptions configures a created-vtab scan for one join outer row.
func (e *SelectEngine) joinVtabScanOptions(
	s *sql.SelectStmt, join sql.JoinClause, tableName string, outer RowMap,
	residual *sql.Expr, callPlanAware *bool,
) VtabScanOptions {
	opts := e.vtabScanOptionsFor(s, join.Table.Name, join.Table.As)
	opts.JoinOn = join.On
	opts.TableName = tableName
	opts.OuterRow = outer
	opts.Residual = residual
	if strings.EqualFold(join.JoinType, "LEFT") {
		opts.LeftJoinInner = true
	}
	if join.On != nil {
		opts.JoinPlanAware = callPlanAware
	}
	return opts
}

// appendVTabJoinRows appends a created-vtab scan's rows and, when the instance
// is join-plan-aware, their outer-row provenance.
func appendVTabJoinRows(
	rightMaps []RowMap, corrLeftIdx []int, rows [][]interface{}, rowids []int64,
	defs []sql.ColumnDef, tableName string, joinPlanAware bool, leftIndex int,
) ([]RowMap, []int) {
	maps := buildScanRowMaps(rows, defs, tableName)
	for i := range maps {
		if i < len(rowids) {
			maps[i]["rowid"] = rowids[i]
		}
		rightMaps = append(rightMaps, maps[i])
		if joinPlanAware {
			corrLeftIdx = append(corrLeftIdx, leftIndex)
		}
	}
	return rightMaps, corrLeftIdx
}

// scanRealTableJoinRows scans all rows from a real table's b-tree into RowMaps
// for a join. createSQL is the table's CREATE statement: for a WITHOUT ROWID
// table the index-btree records are PK-first storage order, so each decoded
// record is remapped back to declared order before the row map is built (the
// b-tree root is index-typed while the table fits in one leaf and once it
// splits).
func (e *SelectEngine) scanRealTableJoinRows(tableQualifiedName string, rootPage uint32, rightDefs []sql.ColumnDef, createSQL string, isTable bool) ([]RowMap, error) {
	tree := e.ctx.TableBTreeForName(tableQualifiedName, rootPage, isTable)
	cursor, err := tree.OpenCursor()
	if err != nil {
		return nil, err
	}
	var wrOrder []int
	if createSQL != "" {
		switch tree.RootPageType() {
		case storage.PageTypeLeafIndex, storage.PageTypeInteriorIndex:
			wrOrder = wrStorageOrder(createSQL, rightDefs)
		}
	}
	var rightMaps []RowMap
	for {
		cell, err := cursor.ReadCell()
		if err != nil {
			break
		}
		rec, err := storage.DecodeRecord(cell.Payload)
		if err != nil {
			break
		}
		if len(wrOrder) > 0 {
			wrRemapToDeclared(rec.Values, wrOrder, rightDefs)
		}
		rightMaps = append(rightMaps, e.buildRowMap(rec, rightDefs, cell.RowID))
		ok, err := cursor.Next()
		if err != nil || !ok {
			break
		}
	}
	return rightMaps, nil
}

// buildScanRowMaps builds RowMaps from raw rows (e.g. from a virtual table),
// wrapping each value with its column affinity and adding qualified keys.
func buildScanRowMaps(rows [][]interface{}, rightDefs []sql.ColumnDef, tableName string) []RowMap {
	var rightMaps []RowMap
	for _, row := range rows {
		rightRowMap := make(RowMap)
		for i, val := range row {
			if i >= len(rightDefs) {
				continue
			}
			cv := &util.ColumnValue{Value: val, Affinity: util.Affinity(rightDefs[i].Type)}
			rightRowMap[rightDefs[i].Name] = cv
			rightRowMap[tableName+"."+rightDefs[i].Name] = cv
		}
		rightMaps = append(rightMaps, rightRowMap)
	}
	return rightMaps
}

// columnIndexed

// columnIndexed reports whether a column is backed by an index (PRIMARY KEY,
// UNIQUE constraint, or a unique index) usable by the join planner.
func (e *SelectEngine) columnIndexed(defs []sql.ColumnDef, col, tableName string) bool {
	return colDefIndexed(defs, col) ||
		e.tableConstraintIndexed(tableName, col) ||
		e.uniqueIndexHasColumn(tableName, col)
}

// colDefIndexed reports whether a column has a per-column PRIMARY KEY or UNIQUE
// constraint in the column definitions.
func colDefIndexed(defs []sql.ColumnDef, col string) bool {
	for _, cd := range defs {
		if strings.EqualFold(cd.Name, col) && (isIPKRowidAliasCol(cd) || cd.PrimaryKey || cd.Unique) {
			return true
		}
	}
	return false
}

// tableConstraintIndexed reports whether a column is part of a table-level
// PRIMARY KEY or UNIQUE constraint.
func (e *SelectEngine) tableConstraintIndexed(tableName, col string) bool {
	for _, tc := range e.ctx.TableConstraints(tableName, e.tableCreateSQL(tableName)) {
		if tc.Type != sql.ConstraintPrimaryKey && tc.Type != sql.ConstraintUnique {
			continue
		}
		for _, ic := range tc.Columns {
			if strings.EqualFold(ic.Name, col) {
				return true
			}
		}
	}
	return false
}

// uniqueIndexHasColumn reports whether a column is covered by a unique index.
func (e *SelectEngine) uniqueIndexHasColumn(tableName, col string) bool {
	for _, ui := range e.ctx.UniqueIndexColumns(tableName) {
		for _, c := range ui.Cols {
			if strings.EqualFold(c, col) {
				return true
			}
		}
	}
	return false
}

// processJoinRowTrackingRight

// processJoinRowTrackingRight processes a single left row against all right rows
// for a JOIN, optionally tracking which right rows were matched (for RIGHT/FULL JOIN).
// When trackMatchedRight is true, disables the autoIndex hash optimization so that
// right-row indices are available for tracking.
// Returns true if at least one match was found (for the ON condition).
func (e *SelectEngine) processJoinRowTrackingRight(
	leftMap RowMap, rightMaps []RowMap, combinedMaps *[]RowMap,
	leftTableName, tableName string, join sql.JoinClause,
	rightDefs []sql.ColumnDef, autoIndex map[interface{}][]joinIndexEntry,
	trackMatchedRight bool, matchedRight []bool, leftIdx int, corrLeftIdx []int,
) bool {
	matched := false
	if autoIndex != nil {
		hashMatched, leftOK := e.joinRowViaHashIndex(
			leftMap, autoIndex, leftTableName, tableName, join.On,
			combinedMaps, trackMatchedRight, matchedRight)
		if leftOK {
			return hashMatched
		}
		if !hashMatched {
			matched = e.nestedLoopJoinRight(
				leftMap, rightMaps, combinedMaps, leftTableName, tableName,
				join.On, trackMatchedRight, matchedRight)
		}
	} else {
		matched = e.nestedLoopJoinRight(
			leftMap, rightMaps, combinedMaps, leftTableName, tableName,
			join.On, trackMatchedRight, matchedRight)
	}
	// CROSS JOIN: always produces a match. A NATURAL CROSS JOIN still applies
	// its generated equality condition, so it must not take this fallback. A
	// comma join with an explicit ON clause (FROM a, b ON (...)) is an inner
	// join whose ON must filter rows — it must not fall back to the full
	// cross product either.
	if !matched && join.JoinType == "CROSS" && join.On == nil && len(join.Using) == 0 && !isNaturalJoinType(join.JoinType) {
		matched = e.crossJoinAllRight(
			leftMap, rightMaps, combinedMaps, tableName, leftTableName,
			trackMatchedRight, matchedRight)
	}
	return matched
}

// joinRowViaHashIndex looks up the left row's equi-join column in the ephemeral
// hash index and produces matches. Returns (matched, leftOK): leftOK is false
// when the extracted left column is absent and the caller should fall back to
// the nested loop.
func (e *SelectEngine) joinRowViaHashIndex(
	leftMap RowMap, autoIndex map[interface{}][]joinIndexEntry,
	leftTableName, tableName string, on sql.Expr,
	combinedMaps *[]RowMap, trackMatchedRight bool, matchedRight []bool,
) (bool, bool) {
	leftColName, _ := extractEquiJoinCols(on, leftTableName, tableName)
	// Prefer the QUALIFIED key: in a chained join the unqualified name
	// resolves to the first table's column, NOT the immediate-left table.
	// For a NATURAL/USING-generated ON the left ref is UNQUALIFIED and the
	// merged column lives under the plain key (the immediate-left table's
	// qualified key is NULL for rows that only matched a deeper table of a
	// chained FULL join), so look up the plain key first there.
	leftColVal, leftOK := leftMap[leftTableName+"."+leftColName]
	if equiJoinLeftUnqualified(on, leftTableName, tableName) {
		leftColVal, leftOK = leftMap[leftColName]
		if !leftOK {
			leftColVal, leftOK = leftMap[leftTableName+"."+leftColName]
		}
	} else if !leftOK {
		leftColVal, leftOK = leftMap[leftColName]
	}
	if !leftOK {
		return false, false
	}
	matched := false
	uv := joinIndexKey(leftColVal)
	if rightRows, ok := autoIndex[uv]; ok {
		for _, entry := range rightRows {
			combinedMap := e.buildCombinedRowMap(leftMap, entry.row, tableName, leftTableName)
			if e.evalOnCondition(on, combinedMap) {
				matched = true
				*combinedMaps = append(*combinedMaps, combinedMap)
				if trackMatchedRight {
					matchedRight[entry.idx] = true
				}
			}
		}
	}
	return matched, true
}

// nestedLoopJoinRight iterates all right rows for a single left row, evaluating
// the ON condition and appending combined rows. Returns true if any matched.
func (e *SelectEngine) nestedLoopJoinRight(
	leftMap RowMap, rightMaps []RowMap, combinedMaps *[]RowMap,
	leftTableName, tableName string, on sql.Expr,
	trackMatchedRight bool, matchedRight []bool,
) bool {
	matched := false
	for ri, rightMap := range rightMaps {
		combinedMap := e.buildCombinedRowMap(leftMap, rightMap, tableName, leftTableName)
		if e.evalOnCondition(on, combinedMap) {
			matched = true
			*combinedMaps = append(*combinedMaps, combinedMap)
			if trackMatchedRight {
				matchedRight[ri] = true
			}
		}
	}
	return matched
}

// crossJoinAllRight produces a Cartesian product of a single left row with all
// right rows (CROSS JOIN fallback). Always returns true.
func (e *SelectEngine) crossJoinAllRight(
	leftMap RowMap, rightMaps []RowMap, combinedMaps *[]RowMap,
	tableName, leftTableName string,
	trackMatchedRight bool, matchedRight []bool,
) bool {
	for ri, rightMap := range rightMaps {
		*combinedMaps = append(*combinedMaps, e.buildCombinedRowMap(leftMap, rightMap, tableName, leftTableName))
		if trackMatchedRight {
			matchedRight[ri] = true
		}
	}
	return true
}

// buildRightJoinUnmatched

// buildRightJoinUnmatched creates a combined row for an unmatched right row
// in a RIGHT or FULL JOIN. The left side columns are set to NULL.
func (e *SelectEngine) buildRightJoinUnmatched(rightMap RowMap, leftMaps []RowMap, leftDefs, rightDefs []sql.ColumnDef, mergedUsingCols map[string]bool, tableName, leftTableName string) RowMap {
	combined := make(RowMap)
	// Null out every left-side key from a sample left row. The left side may
	// be a compound of several tables whose qualified keys (t1.a, dual.dummy)
	// cannot be derived from a single table name; using a real left row's key
	// set preserves exactly the keys the left operands expose.
	if len(leftMaps) > 0 {
		leftMap := leftMaps[0]
		for k := range leftMap {
			combined[k] = nil
		}
		// A base-table scan stores columns unqualified. Preserve the table's
		// qualified NULL keys too, so later chained joins cannot resolve
		// t1.column through a merged USING column from the right side.
		if !leftMapHasForeignQualifiedKeys(leftMap, leftTableName) {
			for _, def := range leftDefs {
				if !strings.Contains(def.Name, ".") && def.Name != "rowid" {
					combined[leftTableName+"."+def.Name] = nil
				}
			}
		}
	} else {
		setLeftDefsNull(combined, leftDefs, leftTableName)
	}
	setRightDefsFromMap(combined, rightMap, rightDefs)
	if positional, ok := rightMap["__frigolite_join_group_values__"]; ok {
		combined["__frigolite_join_group_values__"] = positional
	}
	mergeUnmatchedUsingCols(combined, rightMap, mergedUsingCols)
	copyRightQualifiedKeys(combined, rightMap, tableName)
	return combined
}

// setLeftDefsNull sets all left-side column definitions to NULL (both qualified
// and unqualified).
func setLeftDefsNull(combined RowMap, leftDefs []sql.ColumnDef, leftTableName string) {
	for _, cd := range leftDefs {
		combined[cd.Name] = nil
		if leftTableName != "" {
			combined[leftTableName+"."+cd.Name] = nil
		}
	}
}

// setRightDefsFromMap copies right-side column values from the right row map
// into the combined map, handling prefixed (table.col) def names.
func setRightDefsFromMap(combined RowMap, rightMap RowMap, rightDefs []sql.ColumnDef) {
	for _, cd := range rightDefs {
		baseName := unprefixedColName(cd.Name)
		val, ok := rightMap[cd.Name]
		if !ok {
			val, ok = rightMap[baseName]
		}
		if ok {
			combined[cd.Name] = val
			if _, exists := combined[baseName]; !exists {
				combined[baseName] = val
			}
		}
	}
}

// mergeUnmatchedUsingCols overwrites merged USING/NATURAL columns that were
// filtered out of rightDefs with the right row's value (an unmatched right row
// of t1 FULL JOIN t2 USING(id) has a real id from t2).
func mergeUnmatchedUsingCols(combined RowMap, rightMap RowMap, mergedUsingCols map[string]bool) {
	for k, v := range rightMap {
		if mergedUsingCols[strings.ToLower(k)] {
			combined[k] = v
		}
	}
}

// copyRightQualifiedKeys copies the right row's qualified keys as-is (a derived
// table's row map carries keys like t3.a), and adds table-name prefixes for
// unqualified keys.
func copyRightQualifiedKeys(combined RowMap, rightMap RowMap, tableName string) {
	for k, v := range rightMap {
		if k == "rowid" {
			continue
		}
		if strings.Contains(k, ".") {
			if _, exists := combined[k]; !exists {
				combined[k] = v
			}
		} else if tableName != "" {
			combined[tableName+"."+k] = v
		}
	}
}

// extractEquiJoinCols

// extractEquiJoinCols examines a join ON expression looking for a simple
// equality comparison (col = col) where one column belongs to the left table
// and the other to the right table. Returns (leftCol, rightCol) or ("", "").
func extractEquiJoinCols(on sql.Expr, leftTableName, rightTableName string) (string, string) {
	if on == nil {
		return "", ""
	}
	// IS NOT DISTINCT FROM is a NULL-safe equality: usable as an equi-join
	// index key (NULL keys are handled by the index).
	if ndf, ok := on.(*sql.IsNotDistinctFrom); ok {
		return extractEquiJoinCols(
			&sql.BinaryOp{Left: ndf.Left, Right: ndf.Right, Operator: "="},
			leftTableName, rightTableName)
	}
	bop, ok := on.(*sql.BinaryOp)
	if !ok {
		return "", ""
	}
	if bop.Operator == "AND" {
		return extractEquiJoinAndChain(bop, leftTableName, rightTableName)
	}
	if !isEquiJoinOperator(bop.Operator) {
		return "", ""
	}
	leftCol, leftOK := bop.Left.(*sql.ColumnRef)
	rightCol, rightOK := bop.Right.(*sql.ColumnRef)
	if !leftOK || !rightOK {
		return "", ""
	}
	return matchEquiJoinColumns(leftCol, rightCol, leftTableName, rightTableName)
}

// extractEquiJoinAndChain searches an AND chain for a usable equality (e.g.
// ON t1.d=t4.d AND t4.z>0): the equality drives the hash index, the rest is
// still evaluated per row by evalOnCondition.
func extractEquiJoinAndChain(bop *sql.BinaryOp, leftTableName, rightTableName string) (string, string) {
	if l, r := extractEquiJoinCols(bop.Left, leftTableName, rightTableName); l != "" {
		return l, r
	}
	return extractEquiJoinCols(bop.Right, leftTableName, rightTableName)
}

// isEquiJoinOperator reports whether an operator is a usable equi-join equality.
func isEquiJoinOperator(op string) bool {
	return op == "=" || op == "IS NOT DISTINCT FROM" || op == "IS"
}

// matchEquiJoinColumns determines which column is left vs right in an equi-join
// equality, based on table qualifiers. Returns ("", "") when no side matches.
func matchEquiJoinColumns(leftCol, rightCol *sql.ColumnRef, leftTableName, rightTableName string) (string, string) {
	if colRefMatchesTable(leftCol, leftTableName) && strings.EqualFold(rightCol.Table, rightTableName) {
		return leftCol.Name, rightCol.Name
	}
	if colRefMatchesTable(rightCol, leftTableName) && strings.EqualFold(leftCol.Table, rightTableName) {
		return rightCol.Name, leftCol.Name
	}
	// If neither side has a table qualifier, assume first col is left, second right.
	if leftCol.Table == "" && rightCol.Table == "" {
		return leftCol.Name, rightCol.Name
	}
	return "", ""
}

// colRefMatchesTable reports whether a column reference belongs to the given
// table (unqualified columns match any table).
func colRefMatchesTable(col *sql.ColumnRef, tableName string) bool {
	return col.Table == "" || strings.EqualFold(col.Table, tableName)
}

// equiJoinLeftUnqualified reports whether the equi-join equality's LEFT column
// reference is unqualified (as in the ON generated for NATURAL/USING joins:
// "id = t3.id"). Such an ON reads the merged column from the unqualified row
// key, not from the immediate-left table's qualified key.
func equiJoinLeftUnqualified(on sql.Expr, leftTableName, rightTableName string) bool {
	if ndf, ok := on.(*sql.IsNotDistinctFrom); ok {
		return equiJoinLeftUnqualified(
			&sql.BinaryOp{Left: ndf.Left, Right: ndf.Right, Operator: "="},
			leftTableName, rightTableName)
	}
	bop, ok := on.(*sql.BinaryOp)
	if !ok {
		return false
	}
	if bop.Operator == "AND" {
		return equiJoinLeftUnqualified(bop.Left, leftTableName, rightTableName) ||
			equiJoinLeftUnqualified(bop.Right, leftTableName, rightTableName)
	}
	if !isEquiJoinOperator(bop.Operator) {
		return false
	}
	return equiJoinRefsHaveUnqualifiedLeft(bop, leftTableName, rightTableName)
}

// equiJoinRefsHaveUnqualifiedLeft inspects an equi-join equality's two column
// references and reports whether the side that belongs to the left table is
// unqualified (an unqualified ref matches any table; two unqualified refs treat
// the first as left).
func equiJoinRefsHaveUnqualifiedLeft(bop *sql.BinaryOp, leftTableName, rightTableName string) bool {
	leftCol, leftOK := bop.Left.(*sql.ColumnRef)
	rightCol, rightOK := bop.Right.(*sql.ColumnRef)
	if !leftOK || !rightOK {
		return false
	}
	if colRefMatchesTable(leftCol, leftTableName) && strings.EqualFold(rightCol.Table, rightTableName) {
		return leftCol.Table == ""
	}
	if colRefMatchesTable(rightCol, leftTableName) && strings.EqualFold(leftCol.Table, rightTableName) {
		return rightCol.Table == ""
	}
	// Neither side qualified: treat the first column as the left one.
	return leftCol.Table == "" && rightCol.Table == ""
}

// collectUsingColumns

// collectUsingColumns recursively walks a USING-generated ON expression and
// collects column names from equality comparisons (col = col).
// A USING clause is converted by the parser to "col = col" where both sides
// have the SAME name and NO table qualifier. Regular ON conditions like
// "t1.a = t2.c" have table qualifiers or different names, so they are excluded.
func collectUsingColumns(expr sql.Expr, cols map[string]bool) {
	switch v := expr.(type) {
	case *sql.ParenExpr:
		collectUsingColumns(v.Expr, cols)
	case *sql.BinaryOp:
		collectUsingBinaryOp(v, cols)
	}
}

// collectUsingBinaryOp dispatches a BinaryOp in a USING ON expression.
func collectUsingBinaryOp(v *sql.BinaryOp, cols map[string]bool) {
	switch v.Operator {
	case "=":
		collectUsingEquality(v, cols)
	case "AND":
		collectUsingColumns(v.Left, cols)
		collectUsingColumns(v.Right, cols)
	}
}

// collectUsingEquality records a column name when both sides of an equality
// reference the SAME column (USING semantics).
func collectUsingEquality(v *sql.BinaryOp, cols map[string]bool) {
	leftRef, leftOK := v.Left.(*sql.ColumnRef)
	rightRef, rightOK := v.Right.(*sql.ColumnRef)
	if !leftOK || !rightOK || leftRef.Name != rightRef.Name {
		return
	}
	if leftRef.Table == "" && rightRef.Table == "" {
		cols[leftRef.Name] = true
	} else if !strings.EqualFold(leftRef.Table, rightRef.Table) {
		cols[leftRef.Name] = true
	}
}

// collectJoinMergedColumns

// collectJoinMergedColumns records column names merged by USING/NATURAL joins
// into the merged set, so SELECT * expansion does not duplicate them.
