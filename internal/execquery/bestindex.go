// Package exec implements query execution.
//
// This file holds best-index selection for a single table's WHERE clause:
// the seekable-constraint prefix rule (where.c whereLoopAddBtreeIndex),
// candidate scoring, and the SEARCH constraint list rendered by EQP.
package execquery

import (
	"sort"
	"strings"

	"github.com/pijalu/frigolite/internal/sql"
)

// bestIndexForQuerySatisfied examines the constraint set available to one loop
// and returns the best index name with its rendered conditions. Constraints
// whose bound depends on a not-yet-planned join table cannot drive the loop
// (see joinSatisfiedRefFilter), while constraints derived transitively through
// a join equality are added (transitiveConstantRefs). The conditions are
// always rendered: the caller is EXPLAIN QUERY PLAN.
func (e *SelectEngine) bestIndexForQuerySatisfied(tableName string, where sql.Expr, estimate *float64, planned []string, from []queryTable) (string, string) {
	var filter func([]indexedRef) []indexedRef
	if len(from) > 0 {
		dropUnplanned := e.joinSatisfiedRefFilter(planned, from)
		// A loop may also use a transitive constraint derived through an
		// equality to a table whose own column is compared with a constant
		// (rowvalue 34.5: t2.id>999 reaches t1.id through USING(id)).
		filter = func(refs []indexedRef) []indexedRef {
			kept := dropUnplanned(refs)
			return append(kept, e.transitiveConstantRefs(tableName, where, from)...)
		}
	}
	name, conditions, _ := e.bestIndexForRowCountFiltered(tableName, where, estimate, e.tableRowCount(tableName), true, filter)
	return name, conditions
}

// bestIndexForRowCount is bestIndexForQuery with a caller-supplied row count:
// every ref's estimate is its selectivity times that count, so a scaled count
// selects the same index, tie-breaks the same way and applies the same
// selectivity threshold while skipping the planner's per-statement b-tree
// page walk (the seek path re-derives the index choice per statement).
//
// wantConditions=false skips building the EQP constraint list: the seek
// executor decides on the index name and reads its bound values from the WHERE
// AST itself, so the rendered "(b=?)" text is EXPLAIN-only. Collecting the
// best index's refs and formatting them cost ~10% of an indexed SELECT's
// allocations (alloc profile: refsForBestIndex's where walk plus
// formatConditions' strings.Builder/Sprintf/error chain), so on that path the
// second return value is the empty string.
func (e *SelectEngine) bestIndexForRowCount(tableName string, where sql.Expr, estimate *float64, rowCount int64, wantConditions bool) (string, string, error) {
	return e.bestIndexForRowCountFiltered(tableName, where, estimate, rowCount, wantConditions, nil)
}

// bestIndexForRowCountFiltered is bestIndexForRowCount with a ref filter
// applied to the seek-eligible constraints before scoring. EXPLAIN uses it to
// drop refs whose bound depends on a join table that has not been planned yet
// (where.c only considers constraints whose prerequisites are satisfied).
func (e *SelectEngine) bestIndexForRowCountFiltered(tableName string, where sql.Expr, estimate *float64, rowCount int64, wantConditions bool, refFilter func([]indexedRef) []indexedRef) (string, string, error) {
	refs, sk, cached := e.bestIndexCollectFilteredRefs(where, tableName)
	if len(refs) == 0 {
		return "", "", nil
	}
	refs = e.bestIndexSeekRefs(refs, tableName, sk, cached)
	if refFilter != nil {
		refs = refFilter(refs)
	}
	if len(refs) == 0 {
		return "", "", nil
	}
	bestName, bestEst, err := e.bestIndexScoreRefs(refs, tableName, rowCount, *estimate)
	if err != nil {
		return "", "", err
	}
	var bestRefs []indexedRef
	if bestName != "" && wantConditions {
		bestRefs = e.refsForBestIndex(refs, where, tableName, bestName)
	}
	*estimate = bestEst
	return bestName, formatConditions(bestRefs), nil
}

// bestIndexCollectFilteredRefs collects WHERE refs from the statement-shape
// memo (or the uncached walk) and drops refs that cannot use unordered
// indexes except for equality seeks.
func (e *SelectEngine) bestIndexCollectFilteredRefs(where sql.Expr, tableName string) ([]indexedRef, *whererefSkeleton, bool) {
	refs, sk, cached := e.whererefCollect(where, tableName)
	if !cached {
		refs = collectIndexedRefs(where, tableName, e)
	}
	if len(refs) == 0 {
		return refs, sk, cached
	}
	eligible := refs[:0]
	for _, ref := range refs {
		if isEqualitySeekOp(ref.op) || !e.indexIsUnordered(ref.indexName) {
			eligible = append(eligible, ref)
		}
	}
	return eligible, sk, cached
}

// bestIndexSeekRefs applies the leading-prefix seek rule. A fully replayed
// memoized shape carries the recorded order; other shapes re-run the filter.
func (e *SelectEngine) bestIndexSeekRefs(refs []indexedRef, tableName string, sk *whererefSkeleton, cached bool) []indexedRef {
	if cached && sk.likeFree && len(refs) == sk.refCount {
		return whererefSeekOrdered(refs, sk)
	}
	return e.seekableRefs(refs, tableName)
}

// bestIndexScoreRefs picks the lowest-estimate index, applying stat1 equality
// selectivity, stat4 range selectivity and the schema tie-break on equal costs.
func (e *SelectEngine) bestIndexScoreRefs(refs []indexedRef, tableName string, rowCount int64, initial float64) (string, float64, error) {
	bestName := ""
	bestEst := initial
	for _, ref := range refs {
		if ref.op == "=" || ref.op == "==" {
			if selectivity, ok := e.stat1EqualitySelectivity(ref); ok {
				ref.selectivity = selectivity
			} else if ref.selectivity <= 0 {
				// No sqlite_stat1 row for this index: fall back to SQLite's
				// "10 rows per key value over a 1000-row-minimum table"
				// assumption (build.c sqlite3DefaultRowEst), which is what
				// makes an ANALYZEd index
				// (sqlite_stat1 rows-per-value) actually win the comparison.
				ref.selectivity = defaultEqualitySelectivity(rowCount)
			}
		}
		if selectivity, ok, err := e.stat4RangeSelectivity(ref, refs, tableName); err != nil {
			return "", bestEst, err
		} else if ok {
			ref.selectivity = selectivity
		}
		est := refEstimate(ref, rowCount)
		if est < bestEst {
			bestEst = est
			bestName = ref.indexName
		} else if est == bestEst && ref.indexName != bestName {
			bestName = e.tiebreakIndex(refs, bestName, ref.indexName)
		}
	}
	return bestName, bestEst, nil
}

// seekableRefs filters refs to those that can drive an index seek under the
// leading-prefix rule: for each candidate index, only refs on columns before
// the seek prefix's end survive (index-14.3). Refs on columns the position
// model cannot place (expression-index keys matched by findIndexOnExpr) are
// kept unchanged.
func (e *SelectEngine) seekableRefs(refs []indexedRef, tableName string) []indexedRef {
	order := e.seekableRefOrder(refs, tableName)
	if len(order) == 0 {
		return nil
	}
	out := make([]indexedRef, 0, len(order))
	for _, i := range order {
		out = append(out, refs[i])
	}
	return out
}

// seekableRefOrder is seekableRefs in index space: the surviving input
// positions in output order. whereref_cache.go records the outcome once per
// statement shape and replays it, so both paths stay on one algorithm.
func (e *SelectEngine) seekableRefOrder(refs []indexedRef, tableName string) []int32 {
	type indexGroup struct {
		cols    []string
		refIdxs []int32
	}
	groups := map[string]*indexGroup{}
	var order []string
	for i, ref := range refs {
		g, ok := groups[ref.indexName]
		if !ok {
			g = &indexGroup{cols: e.seekRefColumns(tableName, ref.indexName)}
			groups[ref.indexName] = g
			order = append(order, ref.indexName)
		}
		g.refIdxs = append(g.refIdxs, int32(i))
	}
	var out []int32
	for _, name := range order {
		g := groups[name]
		end, ok := seekPrefixEnd(g.cols, refsAt(g.refIdxs, refs))
		for _, i := range g.refIdxs {
			if pos, known := refColumnPos(g.cols, refs[i]); ok && known && pos >= end {
				continue // filter term, not a search constraint
			}
			out = append(out, i)
		}
	}
	return out
}

// seekRefColumns returns the ordered key columns of a planner index token.
func (e *SelectEngine) seekRefColumns(tableName, idx string) []string {
	if idx == "PRIMARY KEY" {
		return e.withoutRowidPKCols(tableName)
	}
	return e.indexColumns(idx)
}

// refsAt gathers the refs named by idxs, in idxs order.
func refsAt(idxs []int32, refs []indexedRef) []indexedRef {
	out := make([]indexedRef, len(idxs))
	for k, i := range idxs {
		out[k] = refs[i]
	}
	return out
}

// refColumnPos returns the position of the ref's column in the index's key
// columns. known is false for refs the position model cannot place
// (expression-index keys).
func refColumnPos(cols []string, ref indexedRef) (int, bool) {
	pos := indexColPos(cols, ref.colName)
	if pos >= len(cols) {
		return 0, false
	}
	return pos, true
}

// seekPrefixEnd returns the length of the leading-columns prefix the refs can
// drive: the number of leading columns each bound by an equality ref, plus
// one when the next position carries a range-class ref (where.c: equality
// extends the prefix; a single range term at position nEq ends it). ok is
// false when cols is empty (unknown column list — callers keep the refs
// unchanged).
func seekPrefixEnd(cols []string, idxRefs []indexedRef) (int, bool) {
	if len(cols) == 0 {
		return 0, false
	}
	end := 0
	for end < len(cols) {
		if hasSeekRefAt(cols, idxRefs, end, isEqualitySeekOp) {
			end++
			continue
		}
		if hasSeekRefAt(cols, idxRefs, end, isRangeSeekOp) {
			end++
		}
		break
	}
	return end, true
}

// hasSeekRefAt reports whether a ref sits on index position pos with an
// operator accepted by classify.
func hasSeekRefAt(cols []string, idxRefs []indexedRef, pos int, classify func(string) bool) bool {
	for _, ref := range idxRefs {
		if p, known := refColumnPos(cols, ref); known && p == pos && classify(ref.op) {
			return true
		}
	}
	return false
}

// isEqualitySeekOp reports whether op extends an index seek prefix
// (where.c WO_EQ; WO_IN list expansion is not modeled as a ref here).
func isEqualitySeekOp(op string) bool {
	return op == "=" || op == "=="
}

// isRangeSeekOp reports whether op is a range constraint class at the seek
// prefix's end (where.c WO_GT|WO_GE|WO_LT|WO_LE and the LIKE/GLOB-optimization
// / BETWEEN bounds derived from them).
func isRangeSeekOp(op string) bool {
	switch op {
	case "<", "<=", ">", ">=", "LIKE", "GLOB", "BETWEEN":
		return true
	}
	return false
}

// refEstimate computes the estimated row count for an indexed ref: its
// pre-computed selectivity when present, else the operator heuristic, times
// the table's row count.
func refEstimate(ref indexedRef, rowCount int64) float64 {
	sel := ref.selectivity
	if sel <= 0 {
		sel = estimateSelectivity(ref.constant, ref.op)
	}
	return sel * float64(rowCount)
}

// tiebreakIndex picks between two equally-estimated indexes: the one covering
// more WHERE conditions, then the simpler one (fewer columns). Returns the
// winning index name.
func (e *SelectEngine) tiebreakIndex(refs []indexedRef, bestName, candidateName string) string {
	covCur := e.countRefsForIndex(refs, bestName)
	covNew := e.countRefsForIndex(refs, candidateName)
	if covNew > covCur {
		return candidateName
	}
	if covNew == covCur && e.ctx.IndexColumnCount(indexSchemaName(candidateName)) < e.ctx.IndexColumnCount(indexSchemaName(bestName)) {
		return candidateName
	}
	return bestName
}

// refsForBestIndex returns every indexed ref matching the best index, plus
// column-to-constant predicates on the index's own columns so the plan lists
// the full set of search constraints for that index. For a WITHOUT ROWID
// PRIMARY KEY search, only PRIMARY KEY columns are listed: SQLite's plan for
// a PK lookup shows exactly the PK constraints, not unrelated WHERE
// predicates (see without_rowid1 14.2).
func (e *SelectEngine) refsForBestIndex(refs []indexedRef, where sql.Expr, tableName, bestName string) []indexedRef {
	var bestRefs []indexedRef
	for _, ref := range refs {
		if ref.indexName == bestName {
			bestRefs = append(bestRefs, ref)
		}
	}
	if bestName == "PRIMARY KEY" {
		return bestRefs
	}
	indexCols := e.indexColumns(bestName)
	end, ok := seekPrefixEnd(indexCols, bestRefs)
	for _, ar := range collectAllColumnRefs(where, tableName) {
		if !containsFold(indexCols, ar.colName) {
			continue
		}
		// wherecode.c renders the loop's LTerms — seek constraints only. A
		// predicate on a non-prefix index column is a filter, never listed
		// (index-14.3's sibling "WHERE a=1 AND b=2" over (a,b) with a range
		// a-term lists "(a>?)" alone).
		if pos, known := refColumnPos(indexCols, ar); ok && known && pos >= end {
			continue
		}
		if !bestRefsContain(bestRefs, ar) {
			bestRefs = append(bestRefs, ar)
		}
	}
	// explainIndexRange (wherecode.c) walks the index's columns in INDEX
	// order — a WHERE "a=? AND b=?" on index (b,a) renders "(b=? AND a=?)"
	// (e_fkey-26.4). Sort the refs into index column order, keeping the
	// relative order of same-column refs (multi-operator terms).
	sort.SliceStable(bestRefs, func(i, j int) bool {
		return indexColPos(indexCols, bestRefs[i].colName) < indexColPos(indexCols, bestRefs[j].colName)
	})
	return bestRefs
}

// indexColPos returns the position of colName in indexCols, or len(indexCols)
// when absent (unknown columns sort last; callers pre-filter to index cols).
func indexColPos(indexCols []string, colName string) int {
	for i, c := range indexCols {
		if strings.EqualFold(c, colName) {
			return i
		}
	}
	return len(indexCols)
}

// bestRefsContain reports whether bestRefs already has a ref with the same
// column and operator as ar.
func bestRefsContain(bestRefs []indexedRef, ar indexedRef) bool {
	for _, br := range bestRefs {
		if br.colName == ar.colName && br.op == ar.op {
			return true
		}
	}
	return false
}
