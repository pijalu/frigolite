// Package execquery: join-loop constraint prerequisites.
package execquery

import (
	"strings"

	"github.com/pijalu/frigolite/internal/sql"
)

// joinSatisfiedRefFilter drops the refs whose bound reads a column of a FROM
// table that has not been planned yet. Such a bound has no value when the
// loop starts, so it cannot drive the loop's index choice even though the
// constraint exists in the WHERE clause: where.c only considers constraints
// whose prerequisites are already satisfied. tpch01: part's
// p_partkey=l_partkey equality must not beat bootleg_pti's stat1-priced
// p_type= constant on the driving loop.
func (e *SelectEngine) joinSatisfiedRefFilter(planned []string, from []queryTable) func([]indexedRef) []indexedRef {
	return func(refs []indexedRef) []indexedRef {
		kept := refs[:0]
		for _, ref := range refs {
			if !e.refBoundNeedsUnplanned(ref, planned, from) {
				kept = append(kept, ref)
			}
		}
		return kept
	}
}

// refBoundNeedsUnplanned reports whether the ref's bound expression reads a
// column of a FROM table that is not yet planned (see joinSatisfiedRefFilter).
func (e *SelectEngine) refBoundNeedsUnplanned(ref indexedRef, planned []string, from []queryTable) bool {
	if ref.constantExpr == nil || len(from) == 0 {
		return false
	}
	needs := false
	_ = walkExpr(ref.constantExpr, func(x sql.Expr) {
		if needs {
			return
		}
		col, ok := x.(*sql.ColumnRef)
		if !ok {
			return
		}
		i := e.resolveJoinTable(from, col)
		if i < 0 {
			return // outer-query/unresolvable column: a runtime constant
		}
		if !plannedHasTable(planned, from[i]) {
			needs = true
		}
	})
	return needs
}

// plannedHasTable reports whether the join table is already in the plan.
func plannedHasTable(planned []string, t queryTable) bool {
	for _, name := range planned {
		if strings.EqualFold(name, t.display) {
			return true
		}
	}
	return false
}
