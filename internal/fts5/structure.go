package fts5

import (
	"bytes"
	"encoding/hex"
	"fmt"
)

// The index structure record (%_data id=10) and its per-segment metadata,
// ported from fts5_index.c fts5StructureDecode/fts5StructureWrite. A structure
// record is:
//
//	config-cookie (4 bytes, big endian) [FTS5_STRUCTURE_V2 marker (4 bytes)]
//	  varint nLevel, varint nSegment (total), varint nWriteCounter
//	  per level:  varint nMerge, varint nSeg
//	  per segment: varint segid, pgnoFirst, pgnoLast
//	    [V2 only: varint origin1, origin2, nPgTombstone, nEntryTombstone, nEntry]
//
// The V2 form is used by contentless_delete=1 tables and carries the per-
// segment origin ranges and tombstone counters. nOriginCntr is NOT stored: it
// is recovered as (largest segment origin2)+1 on decode, exactly like C.
//
// The mirror-model segment additionally tracks (in memory only) the rowids of
// the documents flushed into it, so merges and optimize can rebuild a
// segment's persisted blob without a C-format leaf reader.

// structureV2Marker is C's FTS5_STRUCTURE_V2 ("\xFF\x00\x00\x01") prefix that
// distinguishes contentless_delete structure records.
var structureV2Marker = []byte{0xFF, 0x00, 0x00, 0x01}

// Segment is one index segment (Fts5StructureSegment).
type Segment struct {
	Segid           int64
	PgnoFirst       int64
	PgnoLast        int64
	Origin1         uint64 // V2 only
	Origin2         uint64 // V2 only
	NPgTombstone    int64  // V2 only
	NEntryTombstone int64  // V2 only
	NEntry          int64  // V2 only

	// Mirror-model state (not part of C's record): the rowids of the
	// documents persisted in this segment's blob, and their tombstoned
	// subset. Tombstones mirror C's per-segment tombstone hash pages.
	Rowids []int64
	Tombs  map[int64]bool
}

// size returns the segment's leaf-page footprint (fts5SegmentSize).
func (s *Segment) size() int64 {
	if s.PgnoLast < s.PgnoFirst {
		return 1
	}
	return 1 + s.PgnoLast - s.PgnoFirst
}

// StructRec is the decoded index structure (Fts5Structure).
type StructRec struct {
	V2            bool // contentless_delete=1 structure record
	NWriteCounter int64
	NOriginCntr   uint64 // V2 only: origin for the next level-0 segment
	Levels        [][]*Segment
}

// newStructRec builds the initial (empty) structure for a table.
func newStructRec(v2 bool) *StructRec {
	return &StructRec{V2: v2}
}

// totalSegments counts the segments across all levels (pStruct->nSegment).
func (sr *StructRec) totalSegments() int {
	n := 0
	for _, lvl := range sr.Levels {
		n += len(lvl)
	}
	return n
}

// allSegments lists every segment oldest-level-first.
func (sr *StructRec) allSegments() []*Segment {
	var out []*Segment
	for _, lvl := range sr.Levels {
		out = append(out, lvl...)
	}
	return out
}

// encode serializes the record (fts5StructureWrite).
func (sr *StructRec) encode() []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0, 0, 0, 0}) // config cookie (C: iCookie<0 stores 0)
	if sr.V2 {
		buf.Write(structureV2Marker)
	}
	buf.Write(putVarint(nil, uint64(len(sr.Levels))))
	buf.Write(putVarint(nil, uint64(sr.totalSegments())))
	buf.Write(putVarint(nil, uint64(sr.NWriteCounter)))
	for _, lvl := range sr.Levels {
		nMerge := 0
		buf.Write(putVarint(nil, uint64(nMerge)))
		buf.Write(putVarint(nil, uint64(len(lvl))))
		for _, seg := range lvl {
			buf.Write(putVarint(nil, uint64(seg.Segid)))
			buf.Write(putVarint(nil, uint64(seg.PgnoFirst)))
			buf.Write(putVarint(nil, uint64(seg.PgnoLast)))
			if sr.V2 {
				buf.Write(putVarint(nil, seg.Origin1))
				buf.Write(putVarint(nil, seg.Origin2))
				buf.Write(putVarint(nil, uint64(seg.NPgTombstone)))
				buf.Write(putVarint(nil, uint64(seg.NEntryTombstone)))
				buf.Write(putVarint(nil, uint64(seg.NEntry)))
			}
		}
	}
	return buf.Bytes()
}

// decodeStructRec parses a structure record (fts5StructureDecode). It fails
// with an error on the malformed shapes C rejects (bad varints, level/segment
// count mismatch, pgnoLast<pgnoFirst).
func decodeStructRec(data []byte) (*StructRec, error) {
	// Minimum record: legacy 4-byte cookie + three 1-byte varints.
	if len(data) < 7 {
		return malformedStructRec()
	}
	sr := &StructRec{}
	pos := 4 // cookie
	nLevel, nSegment, ok := decodeStructHeader(data, sr, &pos)
	if !ok {
		return malformedStructRec()
	}
	remaining := nSegment
	maxOrigin := uint64(0)
	for lvl := 0; lvl < int(nLevel); lvl++ {
		segs, ok := decodeStructLevel(data, &pos, lvl, nLevel, &remaining, sr.V2, &maxOrigin)
		if !ok {
			return malformedStructRec()
		}
		sr.Levels = append(sr.Levels, segs)
	}
	if remaining != 0 {
		return malformedStructRec()
	}
	if sr.V2 {
		sr.NOriginCntr = maxOrigin + 1
	}
	return sr, nil
}

// malformedStructRec returns C's malformed-structure error.
func malformedStructRec() (*StructRec, error) {
	return nil, fmt.Errorf("database disk image is malformed")
}

// structVarint reads one varint and advances the decode position.
func structVarint(data []byte, pos *int) (uint64, bool) {
	v, n := getVarint(data[*pos:])
	if n <= 0 {
		return 0, false
	}
	*pos += n
	return v, true
}

// decodeStructHeader reads the V2 marker and the three header varints.
func decodeStructHeader(data []byte, sr *StructRec, pos *int) (uint64, uint64, bool) {
	if len(data) >= 8 && bytes.Equal(data[*pos:*pos+4], structureV2Marker) {
		sr.V2 = true
		*pos += 4
	}
	nLevel, ok := structVarint(data, pos)
	if !ok {
		return 0, 0, false
	}
	nSegment, ok := structVarint(data, pos)
	if !ok {
		return 0, 0, false
	}
	wc, ok := structVarint(data, pos)
	if !ok {
		return 0, 0, false
	}
	sr.NWriteCounter = int64(wc)
	if nLevel > 64 || nSegment > 65535 {
		return 0, 0, false
	}
	return nLevel, nSegment, true
}

// decodeStructLevel reads one level's merge counters and its segments.
func decodeStructLevel(data []byte, pos *int, lvl int, nLevel uint64, remaining *uint64, v2 bool, maxOrigin *uint64) ([]*Segment, bool) {
	if *pos >= len(data) {
		return nil, false
	}
	nMerge, ok := structVarint(data, pos)
	if !ok {
		return nil, false
	}
	nSeg, ok := structVarint(data, pos)
	if !ok {
		return nil, false
	}
	if nSeg > *remaining {
		return nil, false
	}
	*remaining -= nSeg
	segs := make([]*Segment, 0, nSeg)
	for i := uint64(0); i < nSeg; i++ {
		seg, ok := decodeStructSegment(data, pos, v2, maxOrigin)
		if !ok {
			return nil, false
		}
		if seg.PgnoLast < seg.PgnoFirst {
			return nil, false
		}
		segs = append(segs, seg)
	}
	if !structLevelShapeOK(lvl, nLevel, nMerge, nSeg) {
		return nil, false
	}
	return segs, true
}

// structLevelShapeOK rejects the merge-count shapes C rejects.
func structLevelShapeOK(lvl int, nLevel, nMerge, nSeg uint64) bool {
	if lvl > 0 && nMerge > 0 && nSeg == 0 {
		return false
	}
	if lvl == int(nLevel)-1 && nMerge > 0 {
		return false
	}
	return true
}

// decodeStructSegment reads one segment's persisted varint fields.
func decodeStructSegment(data []byte, pos *int, v2 bool, maxOrigin *uint64) (*Segment, bool) {
	seg := &Segment{Tombs: map[int64]bool{}}
	var v uint64
	var ok bool
	if v, ok = structVarint(data, pos); !ok {
		return nil, false
	}
	seg.Segid = int64(v)
	if v, ok = structVarint(data, pos); !ok {
		return nil, false
	}
	seg.PgnoFirst = int64(v)
	if v, ok = structVarint(data, pos); !ok {
		return nil, false
	}
	seg.PgnoLast = int64(v)
	if v2 && !decodeStructSegmentV2(data, pos, seg, maxOrigin) {
		return nil, false
	}
	return seg, true
}

// decodeStructSegmentV2 reads the V2-only origin and tombstone fields.
func decodeStructSegmentV2(data []byte, pos *int, seg *Segment, maxOrigin *uint64) bool {
	var v uint64
	var ok bool
	if seg.Origin1, ok = structVarint(data, pos); !ok {
		return false
	}
	if seg.Origin2, ok = structVarint(data, pos); !ok {
		return false
	}
	if v, ok = structVarint(data, pos); !ok {
		return false
	}
	seg.NPgTombstone = int64(v)
	if v, ok = structVarint(data, pos); !ok {
		return false
	}
	seg.NEntryTombstone = int64(v)
	if v, ok = structVarint(data, pos); !ok {
		return false
	}
	seg.NEntry = int64(v)
	if seg.Origin2 > *maxOrigin {
		*maxOrigin = seg.Origin2
	}
	return true
}

// structureWrite persists the structure record (fts5StructureWrite's
// fts5DataWrite of %_data id=10 — direct blob I/O, untracked).
func (t *Table) structureWrite() error {
	qData := qual(t.dbName, t.cfg.Name+"_data")
	hexed := hexEncode(t.structRec.encode())
	_, err := t.execUntracked(fmt.Sprintf("DELETE FROM %s WHERE id=10; INSERT INTO %s(id, block) VALUES(10, X'%s');",
		qData, qData, hexed))
	return err
}

// structureRead loads the structure record from %_data (fts5StructureRead).
// A missing or unreadable record yields the initial empty structure — the
// caller decides whether that is an error for its context.
func (t *Table) structureRead() (*StructRec, error) {
	qData := qual(t.dbName, t.cfg.Name+"_data")
	rows, err := t.db.ExecSQL(fmt.Sprintf("SELECT block FROM %s WHERE id=10", qData))
	if err != nil || len(rows) == 0 || rows[0][0] == nil {
		return nil, fmt.Errorf("database disk image is malformed")
	}
	raw, ok := toBytes(rows[0][0])
	if !ok {
		return nil, fmt.Errorf("database disk image is malformed")
	}
	return decodeStructRec(raw)
}

// allocateSegid takes the next free segment id (fts5AllocateSegid: ids come
// from a bitmap; the mirror model uses a monotonic counter seeded past every
// existing id, C's fts5MaxSegment fallback when the bitmap is exhausted).
func (t *Table) allocateSegid() int64 {
	id := t.nextSegid
	if id < 1 {
		id = 1
	}
	for {
		used := false
		for _, seg := range t.structRec.allSegments() {
			if seg.Segid == id {
				used = true
				break
			}
		}
		if !used {
			break
		}
		id++
	}
	t.nextSegid = id + 1
	return id
}

// getVarint decodes one SQLite-format varint (fts5GetVarint64: 7-bit groups,
// most significant first, high bit of each byte but the last is the
// continuation flag; the 9th byte contributes a full 8 bits). It returns the
// value and the number of bytes consumed (n<=0 on truncation).
func getVarint(b []byte) (uint64, int) {
	var v uint64
	for i := 0; i < 8; i++ {
		if i >= len(b) {
			return 0, -1
		}
		c := b[i]
		v = v<<7 | uint64(c&0x7F)
		if c&0x80 == 0 {
			return v, i + 1
		}
	}
	if len(b) < 9 {
		return 0, -1
	}
	return v<<8 | uint64(b[8]), 9
}

// hexEncode renders bytes as a SQL blob hex literal body.
func hexEncode(b []byte) string { return hex.EncodeToString(b) }
