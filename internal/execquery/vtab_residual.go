package execquery

import "github.com/pijalu/frigolite/internal/sql"

// dropConsumedOperators removes the WHERE conjuncts a virtual table consumed
// (xBestIndex aConstraintUsage[].omit = 1) from the residual filter, so the
// core does not evaluate the operator a second time.
func dropConsumedOperators(where sql.Expr, consumed map[sql.Expr]bool) sql.Expr {
	if where == nil || len(consumed) == 0 {
		return where
	}
	kept := make([]sql.Expr, 0, len(consumed)+1)
	for _, conj := range splitAnd(where) {
		if !consumed[conj] {
			kept = append(kept, conj)
		}
	}
	return andChainExprs(kept)
}

