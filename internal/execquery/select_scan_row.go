package execquery

import (
	"github.com/pijalu/frigolite/internal/schema"
	"github.com/pijalu/frigolite/internal/sql"
	"github.com/pijalu/frigolite/internal/storage"
	"github.com/pijalu/frigolite/internal/util"
)

// Table-scan row materialization, split out of select_scan.go for the
// file-size gate: the per-row decode -> WHERE -> output pipeline shared by
// the page-batch walker and the cursor loop.

func (st *scanState) scanRow(payload []byte, rowID int64, tableOffset int64, tableOffsetOK bool) error {
	st.rowsVisited++
	// sqlite_offset's OP_Offset source: this scan's table b-tree cursor
	// position (the row's cell payload start). Cleared state survives — the
	// scan entry saved and restores the outer scan's values. Statements
	// without sqlite_offset() have no reader for the capture: skip it.
	if st.offsetsNeeded {
		st.e.ctx.SetScanRowOffsets(tableOffset, tableOffsetOK, 0, false, nil)
	}
	if st.barePassthrough {
		return st.scanRowBarePassthrough(payload, rowID)
	}
	if st.typed != nil {
		return st.scanRowTyped(payload, rowID)
	}
	return st.scanRowDecoded(payload, rowID)
}

// scanRowTyped feeds a whole scanned cell straight into the compiled simple
// aggregate lane: parse the record header once into reusable buffers, then
// step every call from its value bytes without boxing any interface value.
// A corrupt header falls back to the decoded feed path, which reproduces the
// historical silent-truncation semantics exactly.
func (st *scanState) scanRowTyped(payload []byte, rowID int64) error {
	if st.typed.fusedSlot >= -1 {
		return st.stepTypedFused(payload, rowID)
	}
	types, offs, dataStart, err := parseRecordSerialTypesOffsetsInto(payload, st.typedSerial[:0], st.typedOffs[:0])
	if err != nil {
		return st.scanRowDecoded(payload, rowID)
	}
	st.typedSerial, st.typedOffs = types, offs
	return st.typed.stepDirect(payload, dataStart, types, offs, rowID)
}

// stepTypedFused is the single-call lane's fused per-row chain: the record
// header is walked only to the call's slot (a single serial-type read for
// the common first-slot aggregate, skipping every later type's varint and
// span bookkeeping), and the resolve + feed frames are inlined — the whole
// per-row pipeline in one frame where the generic path spent five.
//
// Every branch mirrors stepCall's semantics exactly: corrupt or truncated
// records leave the slot NULL (a silent skip), a record shorter than the
// slot takes the ADD COLUMN default, a stored NULL on the INTEGER PRIMARY
// KEY alias substitutes the rowid, and a malformed header falls back to the
// decoded path with the parse's own verdict.
func (st *scanState) stepTypedFused(payload []byte, rowID int64) error {
	c := &st.typed.calls[0]
	if c.countStar {
		c.counter.CountRow()
		return nil
	}
	if c.diskSlot < 0 {
		// The rowid pseudo-column: a plain int64 input to the feed.
		return c.feedInt(rowID)
	}
	payloadLen := len(payload)
	if payloadLen > 1<<31-1 {
		// The generic span-table path's own >2GB refusal: rare enough to
		// keep the fused walker 32-bit-clean.
		types, offs, dataStart, err := parseRecordSerialTypesOffsetsInto(payload, st.typedSerial[:0], st.typedOffs[:0])
		if err != nil {
			return st.scanRowDecoded(payload, rowID)
		}
		st.typedSerial, st.typedOffs = types, offs
		return st.typed.stepDirect(payload, dataStart, types, offs, rowID)
	}
	pos := 0
	hdrSize, n := recordHeaderVarint(payload)
	pos += n
	hdrEnd := int(hdrSize)
	if hdrEnd < pos || hdrEnd > payloadLen {
		// The generic parse's malformed verdict.
		return st.scanRowDecoded(payload, rowID)
	}
	rel := int32(0)
	for i := 0; i <= c.diskSlot; i++ {
		if pos >= hdrEnd {
			// The record ends before slot k: the ADD COLUMN default (or
			// nothing) — stepCall's short-record branch.
			return c.feedDefault()
		}
		var s uint64
		var sn int
		if b := payload[pos]; b < 0x80 {
			s, sn = uint64(b), 1
		} else {
			s, sn = util.GetVarint(payload[pos:])
		}
		pos += sn
		if i == c.diskSlot {
			if rel < 0 {
				return nil // a corrupt type upstream poisoned the span
			}
			length, lerr := storage.SerialTypeLength(s)
			if lerr != nil {
				return nil // corrupt type: the slot reads NULL
			}
			ve := rel + int32(length)
			if ve < rel || int(hdrEnd)+int(ve) > payloadLen {
				return nil // truncated body: the slot reads NULL
			}
			fld := payload[hdrEnd+int(rel) : hdrEnd+int(ve)]
			switch {
			case s == storage.SerialNull:
				if c.ipkAlias {
					return c.feedInt(rowID)
				}
				return nil // stored NULL: skipped by the accumulator
			case s >= storage.SerialInt8 && s <= storage.SerialInt64:
				v, _ := storage.DecodeSerialInt64(s, fld)
				return c.feedInt(v)
			case s == storage.SerialFloat:
				return c.feedFloat(storage.DecodeSerialFloat64(fld))
			default:
				return c.feedBoxed(storage.DecodeRecordValue(s, fld))
			}
		}
		// Span bookkeeping for a preceding slot.
		if rel >= 0 {
			rel = recordSerialSpan(s, rel)
		}
	}
	// Unreachable: the loop returns at i == diskSlot.
	return nil
}

// scanRowDecoded runs the general decode → WHERE → feed/output pipeline for
// one scanned cell.

func (st *scanState) scanRowDecoded(payload []byte, rowID int64) error {
	passesWhere, filtered, err := st.decodeAndFilterRow(payload, rowID)
	if err != nil {
		return err
	}
	if filtered {
		return nil
	}
	if st.hasJoins || passesWhere {
		if st.feed != nil {
			// Simple-aggregate feed: step from the decoded values; no output
			// rows or row maps (execSelectPostScan builds the result).
			if err := st.feed.step(st.reuseSRow.Values, rowID, st.reuseSRow); err != nil {
				return err
			}
		} else if err := st.appendRowOutput(); err != nil {
			return err
		}
	}
	return nil
}

// scanState holds the per-scan configuration and output accumulators for
// scanTableRows, keeping the scan loop body small and low-complexity.
type scanState struct {
	e        *SelectEngine
	s        *sql.SelectStmt
	colDefs  []sql.ColumnDef
	hasJoins bool
	// offsetsNeeded gates the per-row payload-offset capture: both the batch
	// path's PayloadOffset decode and SetScanRowOffsets exist solely for
	// sqlite_offset() (see select_offset_gate.go).
	offsetsNeeded bool
	// rowsVisited counts the rows this scan stepped (SQLite's
	// SQLITE_STMTSTATUS_FULLSCAN_STEP counts the rows advanced past, i.e.
	// one less than the rows visited).
	rowsVisited  int64
	affinityCols map[string]bool
	// affPlan precomputes the per-column affinity/collation wrapping for the
	// scan (nil exactly when affinityCols is nil, preserving the old gate).
	affPlan *affinityPlan
	// ipkFillIdx holds the INTEGER PRIMARY KEY rowid-alias column indices
	// (always computed; drives the phase-2 rowid refill in lazy decode).
	ipkFillIdx []int
	reuseSRow  *StructRow
	// wrOrder permutes PK-first index-leaf records back to declared order
	// (nil for rowid tables and legacy table-leaf WR roots). Set by
	// execSelectScanPhase via initWROrder; decodeRowFull applies it.
	wrOrder []int
	// whereExpr is the WHERE clause this scan evaluates: s.Where with
	// index-usable LIKE/GLOB terms decorated with their synthesized prefix
	// range (select_like_opt.go). Identical to s.Where when no term qualifies.
	whereExpr     sql.Expr
	useLazyDecode bool
	// whereDecodeIndices/remainingDecodeIndices are the phase-1/phase-2
	// decode sets (the map plan's sets materialized by position — the decode
	// loop's per-column test is a slice index).
	whereDecodeIndices     []bool
	remainingDecodeIndices []bool
	isSelectStar           bool
	activeColCount         int
	needMaps               bool
	// bareOutIdx, when non-nil, lists the StructRow slot of every output
	// column of an all-bare-refs SELECT ("SELECT a, b FROM t"): the output
	// row is built by peeling the reused StructRow's slots directly,
	// skipping the per-column EvalExpr dispatch (appendRowOutput).
	bareOutIdx []int
	// feed, when non-nil, is the statement's simple-aggregate feed: surviving
	// rows step it (phase-1 decoded values only) and no output rows or row
	// maps are materialized; execSelectPostScan builds the aggregate result.
	feed *simpleAggFeed
	// aggConsumesRows marks statements whose output is rebuilt from the
	// scanned row maps by the aggregate / GROUP BY / window passes, so a
	// per-row output row built during the scan would be discarded work.
	aggConsumesRows bool
	// posAgg marks scans running in positional-aggregate mode: surviving rows
	// are retained as StructRow clones in aggRows (index-addressed, shared
	// column index) instead of per-row RowMaps. The aggregate passes read
	// them through the Row interface; the consumers that demand name-keyed
	// maps (window pass, nested aggregates, correlated outer sets) materialize
	// them lazily. Gated to exactly the shapes whose scan output only the
	// aggregate passes consume (see allowPositionalAggRows).
	posAgg bool
	// aggRows accumulates the positional rows of a posAgg scan; aggArena
	// chunks the per-row value slices (cloneReuseSRow) so retention costs one
	// small allocation per row.
	aggRows  []Row
	aggArena []interface{}
	// serialTypesBuf is the scan's reusable record-header type buffer
	// (parseRecordSerialTypesInto), reused across all rows of the scan.
	serialTypesBuf []uint64
	// directCols, when non-nil, selects the direct column-read decode
	// (decodeRowDirect): the sorted declared slots whose values the scan's
	// consumers read, decoded straight from the cell payload each row via
	// storage.DecodeRecordColumns. Eligibility in select_scan_direct.go.
	directCols    []int
	directScratch []interface{}
	// directWrap/directIPK are the affinity plan's application restricted to
	// the direct slots: every consumer of the reused StructRow reads a DIRECT
	// slot (the eligibility contract), so plan entries for undecoded slots are
	// dead work — an INTEGER PRIMARY KEY rowid-alias fill for a slot nobody
	// reads allocated a wrapper per row. Semantics match affinityPlan.apply on
	// the slots that survive the restriction (wrap skips NULL, fill replaces a
	// stored NULL with the rowid).
	directWrapIdx  []int
	directWrapAff  []rune
	directWrapColl []string
	directIPKIdx   []int
	directIPKAff   []rune
	directIPKColl  []string
	// directSlotCeil is max(directCols)+1: the prefix header walk's returned
	// count is exact exactly when it is below this ceiling; at or above it
	// every requested slot is present in the record.
	directSlotCeil int
	// typed owns the whole per-row path for a simple aggregate whose scan has
	// no row predicate: it feeds every call straight from the record bytes
	// (no decode, no boxing), the table-scan counterpart of the covered
	// rowid-range typed lane in rowid_range.go. nil keeps the decoded feed.
	typed         *typedAggLane
	typedSerial   []uint64
	typedOffs     []int32
	// barePassthrough marks the pure all-bare-refs scan (initBarePassthrough):
	// decode lands straight in the flat output buffer, skipping the reused
	// row's slot round-trip and the output unwrap.
	barePassthrough   bool
	ipkPassthroughPos []int
	// output accumulators
	outValues    []interface{}
	outRowStarts []int
	// flatStride is the per-row slot count of the flat output buffer: the
	// star column count for SELECT * scans, the bare-ref count for
	// all-bare-refs scans (a statement is one or the other — a star column
	// never qualifies as a bare ref); 0 leaves the rows to buildResultRows'
	// active-column default (star scans).
	flatStride  int
	nonStarRows [][]interface{}
	allRowMaps  []RowMap
}

// allowPositionalAggRows reports whether the caller (execSelectScanPhase)
// permits positional-aggregate retention for this scan: no WITHOUT ROWID PK
// reorder (it sorts the scan's row maps), no schema-table post-filter (it
// consumes the maps), no join (the join pass rebuilds maps), and no
// outer/correlated aggregate context (execSelectOuterAgg /
// execSelectCorrelatedAgg consume the maps first).
func (e *SelectEngine) allowPositionalAggRows(s *sql.SelectStmt, tableEntry *schema.Entry, withoutRowidPKCols []string) bool {
	if len(withoutRowidPKCols) > 0 || IsSchemaTable(tableEntry.Name) {
		return false
	}
	if len(s.Joins) > 0 || s.From.Subquery != nil {
		return false
	}
	return e.outerRow == nil && len(e.OuterRows()) == 0
}

// newScanState builds the scan configuration and reusable buffers for a table
// scan. The StructRow and flat output buffers are reused across all rows to
// avoid per-row allocation. allowPosAgg is the caller's positional-retention
// permission (allowPositionalAggRows); the scan adds its own statement-shape
// gates on top.
