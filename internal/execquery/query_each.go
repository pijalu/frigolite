package execquery

import (
	"strings"

	"github.com/pijalu/frigolite/internal/btree"
	"github.com/pijalu/frigolite/internal/pager"
	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/storage"
)

// queryEachLiveJoin streams the supported real-table JOIN subset directly from
// the outer table cursor. Other statement shapes remain on the materialized
// SELECT path. The live cursor's existing save/reseek contract permits nested
// callback writes to update the outer table safely.
func (e *SelectEngine) queryEachLiveJoin(s *sql.SelectStmt, outer *schema.Entry, db *DatabaseContext, defs []sql.ColumnDef) (*Result, bool) {
	if outer == nil || !queryEachLiveJoinEligible(s, outer) || !e.queryEachLiveJoinModeOK(s, outer) {
		return nil, false
	}
	right, _, rightErr := e.ctx.FindTable(s.Joins[0].Table.Name)
	if rightErr != nil || right == nil || right.RootPage == 0 {
		return nil, false
	}
	if len(s.OrderBy) > 0 && !e.queryEachOrderByOuterOnly(s, outer, db.Pager) {
		return nil, false
	}
	tree := e.ctx.TableBTreePg(db.Pager, outer.Name, outer.RootPage, !e.ctx.TableIsWithoutRowidEntry(outer))
	defer tree.Close()
	cursor, err := tree.OpenCursor()
	if err != nil {
		return &Result{Error: err}, true
	}
	_, joinedDefs, joinErr := e.execJoins(s, nil, defs)
	if joinErr != nil {
		return &Result{Error: joinErr}, true
	}
	columns := e.buildColumnNames(s.Columns, joinedDefs, s)
	return e.queryEachScanLiveJoin(s, cursor, columns, defs), true
}

// queryEachLiveJoinModeOK rejects engine modes and statement features that
// need the materialized SELECT path.
func (e *SelectEngine) queryEachLiveJoinModeOK(s *sql.SelectStmt, outer *schema.Entry) bool {
	return !e.ctx.TableIsWithoutRowidEntry(outer) &&
		!(e.ctx.ReverseUnordered() && len(s.OrderBy) == 0) &&
		!e.hasAggregatesCachedStmt(s) && !e.selectHasWindowFuncs(s.Columns) &&
		!selectHasSubqueryOperand(s)
}

// queryEachCursorCell reads the next outer cell, retrying once across a
// nested-write invalidation. A nil result with stop=true means exhaustion.
func queryEachCursorCell(cursor *btree.Cursor, columns []string) ([]byte, int64, *Result, bool) {
	payload, rowID, err := cursor.ReadCellData()
	if err == nil {
		return payload, rowID, nil, false
	}
	more, nextErr := cursor.Next()
	if nextErr != nil {
		return nil, 0, &Result{Columns: columns, Error: nextErr}, true
	}
	if more {
		return nil, 0, &Result{Columns: columns, Error: err}, true
	}
	return nil, 0, nil, true
}

// queryEachRestoreCursor re-reads the outer cell after a callback. A move to
// another row means the callback wrote to the outer table; the cursor now sits
// on the next scan row, so the caller must skip its own Next.
func queryEachRestoreCursor(cursor *btree.Cursor, columns []string, rowID int64) (advanced, stop bool, result *Result) {
	_, restoredRowID, err := cursor.ReadCellData()
	if err != nil {
		more, nextErr := cursor.Next()
		if nextErr != nil {
			return false, true, &Result{Columns: columns, Error: nextErr}
		}
		if !more {
			return false, true, &Result{Columns: columns}
		}
		return false, true, &Result{Columns: columns, Error: err}
	}
	if restoredRowID != rowID {
		more, nextErr := cursor.Next()
		if nextErr != nil {
			return false, true, &Result{Columns: columns, Error: nextErr}
		}
		if !more {
			return false, true, &Result{Columns: columns}
		}
		return true, false, nil
	}
	return false, false, nil
}

// queryEachEmitJoinedRows filters and emits the joined rows for one outer row.
func (e *SelectEngine) queryEachEmitJoinedRows(s *sql.SelectStmt, cursor *btree.Cursor, columns []string, joined []RowMap, joinedDefs []sql.ColumnDef, rowID int64) (advanced, stop bool, result *Result) {
	for _, rowMap := range joined {
		pass, whereErr := e.rowPassesWhere(s.Where, rowMap, nil)
		if whereErr != nil {
			return false, true, &Result{Columns: columns, Error: whereErr}
		}
		if !pass {
			continue
		}
		row, outputErr := e.buildOutputRow(s.Columns, joinedDefs, rowMap)
		if outputErr != nil {
			return false, true, &Result{Columns: columns, Error: outputErr}
		}
		keepGoing, callbackErr := e.rowCallback(row)
		if callbackErr != nil {
			return false, true, &Result{Columns: columns, Error: callbackErr}
		}
		if !keepGoing {
			return false, true, &Result{Columns: columns}
		}
		advanced, stop, result := queryEachRestoreCursor(cursor, columns, rowID)
		if stop {
			return false, true, result
		}
		if advanced {
			return true, false, nil
		}
	}
	return false, false, nil
}

// queryEachScanLiveJoin streams outer cells through the join and callback.
func (e *SelectEngine) queryEachScanLiveJoin(s *sql.SelectStmt, cursor *btree.Cursor, columns []string, defs []sql.ColumnDef) *Result {
	for {
		_, stop, res := e.queryEachScanStep(s, cursor, columns, defs)
		if stop {
			if res != nil {
				return res
			}
			break
		}
	}
	return &Result{Columns: columns}
}

// queryEachAdvance moves the cursor to the next outer cell.
func queryEachAdvance(cursor *btree.Cursor, columns []string) (bool, *Result) {
	more, err := cursor.Next()
	if err != nil {
		return false, &Result{Columns: columns, Error: err}
	}
	return more, nil
}

// queryEachScanStep processes one outer cell. A stop with a nil result is a
// clean end of scan; the caller returns its accumulated columns.
func (e *SelectEngine) queryEachScanStep(s *sql.SelectStmt, cursor *btree.Cursor, columns []string, defs []sql.ColumnDef) (advanceNext, stop bool, result *Result) {
	payload, rowID, res, exhausted := queryEachCursorCell(cursor, columns)
	if exhausted {
		return false, true, res
	}
	advanced, stop, result := e.queryEachScanRow(s, cursor, payload, rowID, columns, defs)
	if stop {
		return false, true, result
	}
	if advanced {
		return false, false, nil
	}
	more, res := queryEachAdvance(cursor, columns)
	if res != nil {
		return false, true, res
	}
	if !more {
		return false, true, nil
	}
	return true, false, nil
}

// queryEachScanRow decodes one outer cell and emits its joined rows.
func (e *SelectEngine) queryEachScanRow(s *sql.SelectStmt, cursor *btree.Cursor, payload []byte, rowID int64, columns []string, defs []sql.ColumnDef) (advanced, stop bool, result *Result) {
	record, decodeErr := storage.DecodeRecord(payload)
	if decodeErr != nil {
		return false, true, &Result{Columns: columns, Error: decodeErr}
	}
	outerMap := e.buildRowMap(record, defs, rowID)
	joined, joinedDefs, joinErr := e.execJoins(s, []RowMap{outerMap}, defs)
	if joinErr != nil {
		return false, true, &Result{Columns: columns, Error: joinErr}
	}
	return e.queryEachEmitJoinedRows(s, cursor, columns, joined, joinedDefs, rowID)
}

func (e *SelectEngine) queryEachOrderByOuterOnly(s *sql.SelectStmt, outer *schema.Entry, pg *pager.Pager) bool {
	entry, _, err := e.ctx.FindTable(s.Joins[0].Table.Name)
	if err != nil || entry == nil {
		return false
	}
	outerDefs := e.ctx.ParseColumnDefs(outer.Name, outer.SQL)
	rightDefs := e.ctx.ParseColumnDefs(entry.Name, entry.SQL)
	for _, term := range s.OrderBy {
		ref, ok := term.Expr.(*sql.ColumnRef)
		if !ok || (ref.Table != "" && !strings.EqualFold(ref.Table, s.From.Name) && !strings.EqualFold(ref.Table, s.From.As)) {
			return false
		}
		found := false
		for _, left := range outerDefs {
			if !strings.EqualFold(left.Name, ref.Name) {
				continue
			}
			for _, right := range rightDefs {
				if strings.EqualFold(right.Name, ref.Name) {
					return false
				}
			}
			found = true
		}
		if !found {
			return false
		}
	}
	// ORDER BY on an outer-only value is stable during inner iteration, but
	// cursor order is not necessarily sorted between multiple outer rows.
	return e.queryEachTableHasAtMostOneRow(outer, pg)
}

func (e *SelectEngine) queryEachTableHasAtMostOneRow(entry *schema.Entry, pg *pager.Pager) bool {
	tree := e.ctx.TableBTreePg(pg, entry.Name, entry.RootPage, !e.ctx.TableIsWithoutRowidEntry(entry))
	defer tree.Close()
	cursor, err := tree.OpenCursor()
	if err != nil {
		return false
	}
	if _, _, err := cursor.ReadCellData(); err != nil {
		return true
	}
	more, err := cursor.Next()
	return err == nil && !more
}

func queryEachLiveJoinEligible(s *sql.SelectStmt, outer *schema.Entry) bool {
	return outer != nil && outer.RootPage != 0 &&
		queryEachLiveJoinSelectOK(s) && queryEachLiveJoinJoinOK(s.Joins[0])
}

// queryEachLiveJoinSelectOK rejects SELECT features that need the
// materialized path (subquery FROM, grouping, clauses, CTEs, compounds).
func queryEachLiveJoinSelectOK(s *sql.SelectStmt) bool {
	return s.From.Subquery == nil && len(s.Joins) == 1 &&
		!s.Distinct && len(s.GroupBy) == 0 && s.Having == nil &&
		s.Limit == nil && s.Offset == nil && len(s.CTEs) == 0 &&
		len(s.Windows) == 0 && s.Union == nil
}

// queryEachLiveJoinJoinOK requires one ordinary real-table inner join.
func queryEachLiveJoinJoinOK(join sql.JoinClause) bool {
	return join.Table.Subquery == nil && len(join.Table.Args) == 0 &&
		!joinTypeHas(join.JoinType, "LEFT") &&
		!joinTypeHas(join.JoinType, "RIGHT") &&
		!joinTypeHas(join.JoinType, "FULL")
}
