// Index-selectivity defaults: the cost model's no-sqlite_stat1 fallbacks.
package execquery

// defaultStat1RowCount is SQLite's floor for a table whose row count has not
// been measured: build.c sqlite3DefaultRowEst clamps the table's nRowLogEst to
// at least 99 (1000 rows) before deriving the default index ladder, and the
// comment there says the clamp exists precisely so "the indexes for which we
// do not have stat1 data" are not ignored by the query planner.
const defaultStat1RowCount = 1000

// defaultEqualitySelectivity returns the equality selectivity SQLite assumes
// for an index with no sqlite_stat1 data: 10 matching rows (build.c
// sqlite3DefaultRowEst's aVal[0]=33 is "10 rows per distinct key value"),
// measured against the table row count floored at defaultStat1RowCount.
// Capped at 1 so a table smaller than the assumption never reports more
// matching rows than it holds.
func defaultEqualitySelectivity(rowCount int64) float64 {
	rows := rowCount
	if rows < defaultStat1RowCount {
		rows = defaultStat1RowCount
	}
	if rows <= 10 {
		return 1
	}
	return 10 / float64(rows)
}
