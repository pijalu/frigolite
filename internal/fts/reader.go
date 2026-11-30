package fts

import (
	"errors"
	"fmt"
	"sort"
)

// SegmentBlockReader returns the %_segments block content for a block id, or
// an error if the block does not exist (a corrupt segment).
// ErrSegmentStructure marks a segment whose node structure (interior/leaf
// heights, block chain) is broken, as opposed to a block whose CONTENT is
// unreadable. A structural break defeats every term lookup, so all MATCH
// queries on the table fail; content damage only fails queries touching the
// damaged terms.
var ErrSegmentStructure = errors.New("corrupt segment structure")

type SegmentBlockReader func(blockID int) ([]byte, error)

// TermEntry is one term of a loaded segment: the term, the doc IDs it appears
// in, and the serialized size of appending its doclist (term header varints +
// term bytes + doclist length varint + doclist bytes). Used by the incremental
// merge to simulate SQLite's leaf-page flush accounting and to determine which
// doc IDs were merged from a partially-consumed segment.
type TermEntry struct {
	Term       string
	DocIDs     []int64
	AppendSize int
}

// TermEntries returns the index's (term, doc-ids, append-size) entries, sorted
// by term. The append size mirrors fts3IncrmergeAppend's nSpace: varint(prefix)
// + varint(suffix) + suffix + varint(doclist length) + doclist (the engine
// rebuilds full terms, so prefix=0).
func (idx *InvertedIndex) TermEntries() []TermEntry {
	terms := make([]string, 0, len(idx.index))
	for term := range idx.index {
		terms = append(terms, term)
	}
	sort.Strings(terms)
	out := make([]TermEntry, 0, len(terms))
	for _, term := range terms {
		postings := idx.index[term]
		doclist := buildDoclist(postings)
		size := FTS3VarintLen(0) + FTS3VarintLen(uint64(len(term))) + len(term) + FTS3VarintLen(uint64(len(doclist))) + len(doclist)
		ids := make([]int64, 0, len(postings))
		var last int64
		for _, p := range postings {
			if p.DocID != last {
				ids = append(ids, p.DocID)
				last = p.DocID
			}
		}
		out = append(out, TermEntry{Term: term, DocIDs: ids, AppendSize: size})
	}
	return out
}

// maxSegmentHeight bounds the segment b-tree descent (see LoadSegment).
const maxSegmentHeight uint64 = 32

// LoadSegmentTermEntries loads one segment (root + %_segments blocks) into a
// fresh index and returns its term entries. A corrupt segment returns an
// error.
func LoadSegmentTermEntries(root []byte, leavesEndBlock int, readBlock SegmentBlockReader) ([]TermEntry, error) {
	tmp := NewInvertedIndex()
	if err := tmp.LoadSegment(root, leavesEndBlock, readBlock); err != nil {
		return nil, err
	}
	return tmp.TermEntries(), nil
}

// FTS3VarintLen returns the number of bytes needed to encode v as an FTS3
// varint (sqlite3Fts3VarintLen: 1 byte for values < 0x80, 2 for < 0x4000,
// etc.). FTS3 stores its varints little-endian with a byte count in the low 3
// bits of the first byte (sqlite3Fts3PutVarint), so the length encoding differs
// from SQLite's record varints for values that need more than one byte.
func FTS3VarintLen(v uint64) int {
	n := 1
	for v >= 0x80 {
		v >>= 7
		n++
	}
	return n
}

// PrefixCompressedAppendSize returns the number of bytes SQLite's
// fts3IncrmergeAppend charges to the output node when appending term zTerm with
// a doclist of nDoclist bytes after the previous output term prevTerm:
//
//	nSpace = varint(nPrefix) + varint(nSuffix) + nSuffix
//	       + varint(nDoclist) + nDoclist
//
// where nPrefix is the length of the shared prefix of prevTerm and zTerm, and
// nSuffix = len(zTerm) - nPrefix (fts3_write.c fts3IncrmergeAppend). SQLite's
// incremental-merge OUTPUT nodes are prefix-compressed, so consecutive terms
// share their prefix bytes; the engine's term-flush simulation must charge the
// same per-term space or the simulated leaf boundary drifts from the oracle's
// (fts4merge 5.11: the oracle's merge=1,6 packs all 12 source segments' terms
// into one output node while the engine's full-term sizing flushed a leaf 5
// terms early, leaving a level-0 segment behind).
func PrefixCompressedAppendSize(prevTerm, zTerm string, nDoclist int) int {
	nPrefix := 0
	if len(prevTerm) < len(zTerm) {
		nPrefix = len(prevTerm)
	} else {
		nPrefix = len(zTerm)
	}
	for nPrefix > 0 && prevTerm[nPrefix-1] != zTerm[nPrefix-1] {
		nPrefix--
	}
	nSuffix := len(zTerm) - nPrefix
	return FTS3VarintLen(uint64(nPrefix)) + FTS3VarintLen(uint64(nSuffix)) +
		nSuffix + FTS3VarintLen(uint64(nDoclist)) + nDoclist
}

// LoadSegment populates the in-memory index from one real FTS3 segment: the
// %_segdir root blob and, for an interior root, its leaf blocks from
// %_segments. This lets the engine query databases whose FTS index was written
// by real SQLite (fts3corrupt4 crash-dump and deserialize tests).
//
// The reader is deliberately permissive about doclist *content* (SQLite's
// fts3SegReaderNext validates the doclist framing and only requires the last
// byte to be 0 when the doclist is consumed); the term framing
// postingCompare orders postings the way SQLite writes doclists — by docid,
// then column, then position (fts3_write.c fts3PutDeltaVarint; sortPostings
// applies the same order to a term's list). Delete markers carry column -1, so
// they precede the same document's real postings.
func postingCompare(a, b Posting) int {
	if a.DocID != b.DocID {
		if a.DocID < b.DocID {
			return -1
		}
		return 1
	}
	if a.Column != b.Column {
		if a.Column < b.Column {
			return -1
		}
		return 1
	}
	if a.Position != b.Position {
		if a.Position < b.Position {
			return -1
		}
		return 1
	}
	return 0
}

// MergeFrom additively merges another index's loaded postings into idx: every
// posting of other is re-registered (addPosting's exact-triple dedupe keeps
// shared postings single), documents referenced by any posting become visible,
// and corrupt-term / aux-corrupt flags propagate. Delete-marker tombstones are
// NOT replayed — other is expected to be an already-merged load result.
//
// The segment loader uses this to union per-language loads without letting one
// language's tombstones cancel another language's postings (see
// FTS3Table.LoadSegmentsPerLanguage).
func (idx *InvertedIndex) MergeFrom(other *InvertedIndex) {
	for term, postings := range other.index {
		idx.mergePostings(term, postings)
	}
	if other.corruptAfterTerm != "" &&
		(idx.corruptAfterTerm == "" || other.corruptAfterTerm < idx.corruptAfterTerm) {
		idx.corruptAfterTerm = other.corruptAfterTerm
	}
	for term := range other.corruptTerms {
		if idx.corruptTerms == nil {
			idx.corruptTerms = make(map[string]bool)
		}
		idx.corruptTerms[term] = true
	}
	if other.auxCorrupt {
		idx.auxCorrupt = true
	}
}

// mergePostings unions one term's posting list into idx's list for that term.
// Both lists are ordered by (docid, column, position), so a single walk skips
// the exact duplicates addPosting's per-posting scan would find. Calling
// addPosting once per posting made a segment merge quadratic in the
// posting-list length (fts3b: 10k docs sharing the same 109 terms, ~32s in
// addPosting alone). An incoming list that is not ordered — never produced by
// the writers below, but defensively tolerated — falls back to the scanning
// path so the dedupe stays exact.
func (idx *InvertedIndex) mergePostings(term string, incoming []Posting) {
	existing := idx.index[term]
	if len(existing) == 0 || !sort.SliceIsSorted(incoming, func(i, j int) bool {
		return postingCompare(incoming[i], incoming[j]) < 0
	}) {
		for _, p := range incoming {
			idx.addPosting(term, p.DocID, p.Column, p.Position)
		}
		return
	}
	merged := make([]Posting, 0, len(existing)+len(incoming))
	i, j := 0, 0
	for i < len(existing) && j < len(incoming) {
		switch cmp := postingCompare(existing[i], incoming[j]); {
		case cmp < 0:
			merged = append(merged, existing[i])
			i++
		case cmp > 0:
			merged = append(merged, incoming[j])
			j++
		default: // identical (docid, column, position): keep one
			merged = append(merged, existing[i])
			i++
			j++
		}
	}
	merged = append(merged, existing[i:]...)
	merged = append(merged, incoming[j:]...)
	idx.index[term] = merged
	for _, p := range incoming {
		idx.notePostingDoc(p.DocID)
	}
	idx.invalidateDeferredCaches()
}

// (prefix/suffix/doclist length) must be structurally valid or the segment is
// reported corrupt ("database disk image is malformed").
func (idx *InvertedIndex) LoadSegment(root []byte, leavesEndBlock int, readBlock SegmentBlockReader) error {
	if len(root) == 0 {
		return nil // an empty segment has no terms
	}
	height, n := getFTS3Varint(root)
	if n == 0 {
		return fmt.Errorf("corrupt segment root")
	}
	// A node height beyond any writable segment b-tree (fts3's layered
	// writer adds one level per ~nLeafEst leaves; real trees stay <= 4) is a
	// crafted chain — SQLite's seek descends it and fails regardless of the
	// queried term (fts3corrupt7 3.x: the 40000-deep interior chain).
	if height > maxSegmentHeight {
		return ErrSegmentStructure
	}
	pos := n
	if height == 0 {
		lastTerm, err := idx.loadLeaf(root, pos, nil)
		if err != nil {
			return err
		}
		// A leaf root is block 0 of the segment. If the segdir claims the
		// segment has more leaf blocks (leaves_end_block > 0), SQLite's
		// fts3SegReaderNext (fts3_write.c) reads blocks 1..leaves_end_block
		// from %_segments after the root is exhausted. A missing block is
		// SQLITE_CORRUPT (fts3corrupt4 31.1: leaves_end_block=1 but %_segments
		// is empty). An unreadable block does NOT abort the load: SQLite
		// reads each term's doclist lazily, so terms in intact blocks stay
		// queryable and only queries touching the damaged range fail
		// (fts3defer2 1.x: after zeroblob()ing the large blocks, MATCH on
		// small-document terms still works). The first error is returned so
		// the caller records the segment as damaged.
		return idx.loadLeafChainBlocks(lastTerm, leavesEndBlock, readBlock)
	}
	// Interior node: descend the b-tree. Children sit at consecutive block
	// ids and may themselves be interior nodes of height-1 (a layered
	// output: SQLite's fts3SegReader descends layer by layer — fts3fuzz001
	// 220: a nodesize=24 merge writes a height-2 root over two layer-1
	// interior blocks), so the walk recurses until it reaches leaves.
	_, err := idx.loadInterior(root, height, pos, nil, readBlock)
	return err
}

// loadLeafChainBlocks reads a leaf-root segment's remaining leaf blocks
// 1..leavesEndBlock from %_segments, continuing the leaf chain's term
// stream. An unreadable or non-leaf block records the first error and
// resets the chain term but does not abort the load; the first error is
// returned so the caller records the segment as damaged.
func (idx *InvertedIndex) loadLeafChainBlocks(lastTerm []byte, leavesEndBlock int, readBlock SegmentBlockReader) error {
	var firstErr error
	for i := 1; i <= leavesEndBlock; i++ {
		loaded, err := idx.loadLeafChainBlock(lastTerm, i, readBlock)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			lastTerm = nil
			continue
		}
		lastTerm = loaded
	}
	return firstErr
}

// loadLeafChainBlock loads one chained leaf block (id blockID): a missing or
// non-leaf block is a corrupt segment; a lower-level load failure propagates.
// An errored block resets the chain term (nil result).
func (idx *InvertedIndex) loadLeafChainBlock(lastTerm []byte, blockID int, readBlock SegmentBlockReader) ([]byte, error) {
	block, err := readBlock(blockID)
	if err != nil {
		return nil, err
	}
	bHeight, bn := getFTS3Varint(block)
	if bn == 0 || bHeight != 0 {
		return nil, fmt.Errorf("corrupt segment root")
	}
	term, err := idx.loadLeaf(block, bn, lastTerm)
	if err != nil {
		return nil, err
	}
	return term, nil
}

// loadInterior walks one interior node of a segment b-tree (height >= 1):
// the node blob is [height][firstChildBlock][boundary terms...]. There is
// one boundary term per child after the first (N children -> N-1
// boundaries), so nChildren = 1 + number of boundaries read. Children sit
// at consecutive block ids from firstBlock; the leaf chain is a continuous
// delta-encoded term stream, so lastTerm carries across the whole walk.
func (idx *InvertedIndex) loadInterior(blob []byte, height uint64, pos int, lastTerm []byte, readBlock SegmentBlockReader) ([]byte, error) {
	firstBlock, n := getFTS3Varint(blob[pos:])
	if n == 0 {
		return nil, fmt.Errorf("corrupt segment root")
	}
	pos += n
	// The boundary terms identify the first key of each child. When a child
	// block fails to load, its first term is the one SQLite would fail to
	// seek; record it so a query that reads it reports SQLITE_CORRUPT.
	boundaryTerms, _, err := collectInteriorBoundaryTerms(blob, pos)
	if err != nil {
		return nil, err
	}
	return idx.loadInteriorChildren(boundaryTerms, height, firstBlock, lastTerm, readBlock)
}

// loadInteriorChildren descends one interior node's children. boundaryTerms[i]
// is the first key of child i+1, so a failed child records that term as the
// key a SQLite segment seek would fail to read.
func (idx *InvertedIndex) loadInteriorChildren(boundaryTerms [][]byte, height uint64, firstBlock uint64, lastTerm []byte, readBlock SegmentBlockReader) ([]byte, error) {
	var firstErr error
	for i := 0; i <= len(boundaryTerms); i++ {
		block, err := readBlock(int(firstBlock) + i)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			lastTerm = nil
			continue
		}
		loaded, cerr := idx.loadInteriorChild(block, height, lastTerm, readBlock)
		if cerr != nil {
			if firstErr == nil {
				firstErr = cerr
			}
			if i > 0 {
				idx.recordCorruptTerm(string(boundaryTerms[i-1]))
			}
			lastTerm = nil
			continue
		}
		lastTerm = loaded
	}
	return lastTerm, firstErr
}

// loadInteriorChild loads one child block of an interior node: height 0 is a
// leaf; height-1 is a lower interior layer descended recursively. Any other
// height means the segment b-tree chain is structurally broken; SQLite's
// seek descends it and fails regardless of the queried term (fts3corrupt7
// 3.x: a 40000-deep interior chain).
func (idx *InvertedIndex) loadInteriorChild(block []byte, height uint64, lastTerm []byte, readBlock SegmentBlockReader) ([]byte, error) {
	bHeight, bn := getFTS3Varint(block)
	if bn == 0 {
		return nil, fmt.Errorf("corrupt segment root")
	}
	if bHeight == 0 {
		return idx.loadLeaf(block, bn, lastTerm)
	}
	if bHeight != height-1 {
		return nil, ErrSegmentStructure
	}
	return idx.loadInterior(block, bHeight, bn, lastTerm, readBlock)
}

// countInteriorChildren parses an interior node's boundary terms (the first
// length-prefixed, the rest delta-encoded) and returns the child count: one
// boundary per child after the first. A framing violation is a corrupt
// segment root.
func countInteriorChildren(blob []byte, pos int) (nChildren, next int, err error) {
	terms, next, err := collectInteriorBoundaryTerms(blob, pos)
	if err != nil {
		return 0, next, err
	}
	return len(terms) + 1, next, nil
}

// collectInteriorBoundaryTerms parses an interior node's boundary terms
// (the first length-prefixed, the rest delta-encoded). One boundary sits
// between each pair of children; boundary[i] starts child i+1.
func collectInteriorBoundaryTerms(blob []byte, pos int) ([][]byte, int, error) {
	var terms [][]byte
	var prevTerm []byte
	first := true
	for pos < len(blob) {
		var term []byte
		var ok bool
		if first {
			term, pos, ok = readValidatedPrefixedTerm(blob, pos)
		} else {
			term, pos, ok = readValidatedLeafDeltaTerm(blob, pos, prevTerm)
		}
		if !ok {
			return nil, pos, fmt.Errorf("corrupt segment root")
		}
		terms = append(terms, append([]byte(nil), term...))
		prevTerm = term
		first = false
	}
	return terms, pos, nil
}

// loadLeaf parses a leaf node's terms (delta-encoded after the first) and adds
// their postings to the index. Each leaf node is SELF-CONTAINED: its first
// term is length-prefixed (SQLite writes the first term of a new leaf with
// nPrefix=0 and the full term — fts3_write.c fts3SegWriterFlush; the
// engine's serializeLeafNode does the same), and subsequent terms are
// delta-encoded relative to the leaf's own previous term. prevTerm is only
// used for the return value (the last term of the leaf chain, needed by the
// caller for the next leaf's boundary tracking — SQLite's nodeReader keeps
// the term across nodes, but the leaf format does not delta from it).
func (idx *InvertedIndex) loadLeaf(leaf []byte, pos int, prevTerm []byte) ([]byte, error) {
	if pos >= len(leaf) {
		return prevTerm, nil
	}
	var prev []byte
	first := true
	for pos < len(leaf) {
		term, next, hard, ok := readLeafChainTerm(leaf, pos, prev, first)
		if !ok {
			if hard {
				return prev, fmt.Errorf("corrupt segment root")
			}
			// A term whose framing overruns the node ends the readable
			// prefix of this segment. SQLite serves phrase queries via
			// segment b-tree term lookup (fts3SegReaderNew bLookup), so
			// the damaged term never surfaces unless queried; keep the
			// terms loaded so far (fts3corrupt7 1.1). The damaged term's
			// name is unknowable, so nothing is added to corruptTerms; the
			// last readable term marks where a prefix scan that has to walk
			// past it must fail (fts4record 1.5.2).
			idx.recordCorruptAfter(string(prev))
			return prev, nil
		}
		pos = next
		first = false
		doclist, dnext, okDoc := readLeafDoclistBytes(leaf, pos)
		if !okDoc {
			idx.recordCorruptTerm(string(term))
			idx.recordCorruptAfter(string(prev))
			return prev, nil
		}
		// fts3_write.c fts3SegReaderNext: a non-empty doclist whose final byte
		// is not the 0x00 terminator is FTS_CORRUPT_VTAB (fts4record 1.3.2:
		// a segdir root whose second doclist ends 0x01). An EMPTY doclist is
		// still accepted: the era's reader yields no rows for it
		// (fts3corrupt7 1.1, see loadDoclist). Either way the remaining terms
		// of this node are unreadable, so the break is structural.
		if len(doclist) > 0 && doclist[len(doclist)-1] != 0 {
			idx.recordCorruptTerm(string(term))
			idx.recordCorruptAfter(string(prev))
			return prev, nil
		}
		// The node buffer beyond the declared doclist length is the C
		// reader's continuation: position parsing is sentinel-driven, so an
		// unterminated position list reads INTO those bytes (fts3corrupt6
		// 2.1) — see loadDoclist.
		idx.recordLeafTerm(string(term), doclist, leaf[dnext:])
		pos = dnext
		prev = term
	}
	return prev, nil
}

// readLeafDoclistBytes reads a leaf term's doclist length + bytes, comparing
// without addition: a near-2^64 doclist length would wrap the sum and pass
// the bounds check (fts3cov 17.x crafted root).
func readLeafDoclistBytes(leaf []byte, pos int) ([]byte, int, bool) {
	nDoclist, n := getFTS3Varint(leaf[pos:])
	if n == 0 {
		return nil, pos, false
	}
	pos += n
	if nDoclist > uint64(len(leaf)-pos) {
		return nil, pos, false
	}
	return leaf[pos : pos+int(nDoclist)], pos + int(nDoclist), true
}

// recordCorruptAfter records the last term a node could read before its term
// framing broke: a prefix scan that must advance past that term fails.
func (idx *InvertedIndex) recordCorruptAfter(term string) {
	if term == "" {
		return
	}
	if idx.corruptAfterTerm == "" || term < idx.corruptAfterTerm {
		idx.corruptAfterTerm = term
	}
}

// recordCorruptTerm marks a term whose doclist could not be loaded. A MATCH
// that reads the term must fail; deferred terms are excluded at query time.
func (idx *InvertedIndex) recordCorruptTerm(term string) {
	if term == "" {
		return
	}
	if idx.corruptTerms == nil {
		idx.corruptTerms = make(map[string]bool)
	}
	idx.corruptTerms[term] = true
}

// recordLeafTerm loads one term's doclist into the index, recording the term
// as corrupt (valid framing, damaged content) when the load fails. The
// recording keeps loading subsequent terms (their doclists are independent;
// fts3corrupt4 11.1 queries 'e*' which must fail, while 13.1's 'e*' on a
// segment with a corrupt unqueried term must succeed). tail is the node
// buffer beyond the doclist: the C reader hands phrase evaluation a pointer
// into the node, so a position list missing its end-of-doc sentinel parses
// those bytes as more positions of the current document.
func (idx *InvertedIndex) recordLeafTerm(term string, doclist, tail []byte) {
	if err := idx.loadDoclist(term, doclist, tail); err != nil {
		idx.recordCorruptTerm(term)
	}
}

// readLeafChainTerm reads one leaf term: the first is length-prefixed (a
// full term), subsequent terms delta-encode against prev. hard marks a fatal
// framing violation ("corrupt segment root"); a non-hard miss is the lenient
// delta overrun that ends the leaf's readable prefix.
func readLeafChainTerm(leaf []byte, pos int, prev []byte, first bool) (term []byte, next int, hard, ok bool) {
	if first {
		nLen, n := getFTS3Varint(leaf[pos:])
		if n == 0 {
			return nil, pos, true, false
		}
		pos += n
		// SQLite's first leaf term is length-prefixed with nPrefix=0,
		// so this length is the term's suffix (fts3_write.c
		// fts3SegReaderNext: nSuffix<=0 => FTS_CORRUPT_VTAB). An all-zero
		// zeroblobbed segment block must fail instead of parsing as an
		// empty term with an empty doclist (fts3defer3 1.7).
		if nLen == 0 {
			return nil, pos, true, false
		}
		if uint64(pos)+nLen > uint64(len(leaf)) {
			return nil, pos, true, false
		}
		term = leaf[pos : pos+int(nLen)]
		// A leaf's first term is length-prefixed (full term); subsequent
		// terms delta-encode against it.
		return append([]byte(nil), term...), pos + int(nLen), false, true
	}
	nPrefix, n := getFTS3Varint(leaf[pos:])
	if n == 0 {
		return nil, pos, true, false
	}
	pos += n
	nSuffix, n := getFTS3Varint(leaf[pos:])
	if n == 0 || uint64(nPrefix) > uint64(len(prev)) || nSuffix > uint64(len(leaf)) || uint64(pos)+nSuffix > uint64(len(leaf)) {
		return nil, pos, false, false
	}
	pos += n
	term = make([]byte, nPrefix)
	copy(term, prev[:nPrefix])
	term = append(term, leaf[pos:pos+int(nSuffix)]...)
	return term, pos + int(nSuffix), false, true
}

// loadDoclist parses an FTS3 doclist (delta-encoded docids, then position
// lists with 1=new-column, 0=end-of-doc) and adds each hit to the index.
// tail is the enclosing node buffer beyond the doclist's declared length.
func (idx *InvertedIndex) loadDoclist(term string, doclist, tail []byte) error {
	if len(doclist) == 0 {
		// A zero-length doclist is a term with no postings — the era's
		// reader accepts it and simply yields no rows (fts3corrupt7 1.1).
		return nil
	}
	// SQLite requires the final byte of a doclist to be 0x00 (an end-of-doc
	// marker); a non-zero tail means the doclist is corrupt
	// (fts3_write.c fts3SegReaderNext: "the final byte of the doclist is 0x00.
	// If either of these statements is untrue, then the data structure is
	// corrupt"). fts3corrupt4 31.1: the hand-crafted root's 'm' term has a
	// doclist ending in a non-zero byte; real SQLite rejects the MATCH.
	if doclist[len(doclist)-1] != 0 {
		return fmt.Errorf("corrupt segment root")
	}
	sc := &doclistScanner{idx: idx, term: term, needDocID: true, tail: tail}
	return sc.scan(doclist)
}

// doclistScanner carries the in-flight state of a doclist position scan
// (delta docids, then 1=new-column / 0=end / 2+delta position varints).
type doclistScanner struct {
	idx  *InvertedIndex
	term string
	// docID is the document id of the entry being scanned.
	docID int64
	// needDocID tracks whether the next varint is a docid delta (the first
	// varint, and every varint after an end-of-doc 0).
	needDocID        bool
	lastPos, lastCol int
	// hasPosition tracks whether the current docid has any position posted.
	// A docid with an empty or column-only position list (fts3corrupt4 15.x:
	// doclist "07 01 00" = docid 7, new column 0, no positions) still matches
	// the term in SQLite (the offset list is skipped, only the docid is read).
	hasPosition bool
	// sawColumn tracks whether a new-column marker (varint 1) was seen for the
	// current docid. A doclist entry whose docid is followed IMMEDIATELY by an
	// end-of-doc 0 (no column marker, no positions) is a DELETE marker: the
	// document is removed from the term's postings (fts3.c fts3DeleteTerms
	// writes [docid][0] doclists; fts4content 3.1.5 after DELETE FROM ft3).
	sawColumn bool
	// docEnded tracks whether the current docid's postings were already
	// flushed by an explicit end-of-doc marker (varint 0). A well-formed
	// doclist's final byte is 0, so the trailing flush after the loop must
	// NOT re-interpret the already-flushed doc as a delete marker.
	docEnded bool
	// tail is the node buffer beyond the doclist's declared length. C's
	// position parsing is sentinel-driven (fts3PoslistCopy /
	// fts3GetDeltaVarint read until POS_END), and the doclist handed to
	// phrase evaluation points into the node buffer — so an unterminated
	// position list parses the continuation as more positions of the
	// current document (the docid loop itself stays bounded by the declared
	// length: once its poslist skip runs past pEnd, fts3EvalNextDocid's
	// pDocid<pEnd check ends iteration, so no new docids come from the
	// tail). fts3corrupt6 2.1's crafted root depends on this: term "1"'s
	// truncated doclist bleeds into the following term header, and the
	// recovered positions pair under '1 NEAR 1' (oracle: count=1).
	tail []byte
}

// scan walks the doclist body.
func (sc *doclistScanner) scan(doclist []byte) error {
	pos := 0
	for pos < len(doclist) {
		v, n := getFTS3Varint(doclist[pos:])
		if n == 0 {
			return sc.truncatedTail()
		}
		pos += n
		next, err := sc.step(v, doclist, pos)
		if err != nil {
			return err
		}
		pos = next
	}
	if sc.docID != 0 {
		// The final entry lacked an end-of-doc sentinel: continue its
		// position list in the node continuation before flushing.
		if len(sc.tail) > 0 && !sc.docEnded {
			sc.scanTailPositions()
		}
		sc.flushDoc()
	}
	return nil
}

// scanTailPositions parses the node continuation as the current document's
// remaining position list (sentinel-driven, mirroring C's poslist reads that
// are bounded only by POS_END / POS_COLUMN structure, not by the doclist
// length). An end-of-doc sentinel ends the current document — and, because
// the docid iterator is already past the declared doclist length, the whole
// doclist. Tolerates a continuation truncated mid-varint by stopping there.
func (sc *doclistScanner) scanTailPositions() {
	pos := 0
	for pos < len(sc.tail) {
		v, n := getFTS3Varint(sc.tail[pos:])
		if n == 0 {
			break
		}
		pos += n
		switch {
		case v == 0:
			// The sentinel recovered from the node bytes ends this
			// document; flush it and end the scan (no further docids).
			sc.flushDoc()
			return
		case v == 1:
			next, err := sc.newColumn(sc.tail, pos)
			if err != nil {
				return
			}
			pos = next
		default:
			sc.lastPos = int(v) - 2 + sc.lastPos
			sc.idx.addPosting(sc.term, sc.docID, sc.lastCol, sc.lastPos)
			sc.hasPosition = true
		}
	}
}

// step consumes one doclist varint v (at pos, for the new-column marker's
// column argument) and returns the position after it.
func (sc *doclistScanner) step(v uint64, doclist []byte, pos int) (int, error) {
	if sc.needDocID {
		if v == 0 && sc.docID != 0 {
			// A zero docid delta repeats the previous docid. Era SQLite
			// processed it without a corruption check (fts3corrupt7 1.1
			// crafted doclists rely on the tolerance); flush the pending
			// posting and keep scanning.
			sc.flushDoc()
			return pos, nil
		}
		if sc.docID != 0 {
			sc.flushDoc()
		}
		sc.docID += int64(v)
		sc.needDocID = false
		sc.docEnded = false
		sc.lastCol = 0
		sc.lastPos = 0
		return pos, nil
	}
	switch {
	case v == 0:
		// End of this document's positions: the next varint is a docid.
		sc.flushDoc()
		sc.needDocID = true
	case v == 1:
		// New column: the next varint is the column number.
		next, err := sc.newColumn(doclist, pos)
		if err != nil {
			return 0, err
		}
		pos = next
	default:
		// A position: v = 2 + pos - lastPos.
		sc.lastPos = int(v) - 2 + sc.lastPos
		sc.idx.addPosting(sc.term, sc.docID, sc.lastCol, sc.lastPos)
		sc.hasPosition = true
	}
	return pos, nil
}

// truncatedTail handles a truncated varint (a continuation byte with no stop
// byte). If it occurs before any docid was read (the very first varint, or
// after an end-of-doc when a new docid is expected), the doclist is corrupt
// and the term cannot be read — SQLite's fts3SegReaderFirstDocid fails on
// the unreadable docid. A truncated tail AFTER valid docids is tolerated
// lazily: the docids already seen still match, and the corrupt tail only
// breaks a query that needs the positions (fts3corrupt4 27.4).
func (sc *doclistScanner) truncatedTail() error {
	if sc.docID == 0 {
		return fmt.Errorf("corrupt segment root")
	}
	sc.flushDoc()
	return nil
}

// newColumn consumes a new-column marker's column number. A column beyond
// the table's column count is tolerated by ordinary MATCH reads (the
// postings are skipped) but fails fts4aux, whose term merge validates every
// column against nColumn (fts3corrupt7 4.x/4.4 vs 8.1).
func (sc *doclistScanner) newColumn(doclist []byte, pos int) (int, error) {
	col, n := getFTS3Varint(doclist[pos:])
	if n == 0 {
		return 0, fmt.Errorf("corrupt segment root")
	}
	if sc.idx.nCol > 0 && col >= uint64(sc.idx.nCol) {
		sc.idx.auxCorrupt = true
	}
	pos += n
	sc.lastCol = int(col)
	sc.lastPos = 0
	sc.sawColumn = true
	return pos, nil
}

// flushDoc posts the pending document's entry.
func (sc *doclistScanner) flushDoc() {
	if sc.hasPosition {
		// Normal posting(s).
	} else if sc.sawColumn {
		// Column-only entry (docid + column marker, no positions): a
		// regular posting at column 0 (fts3corrupt4 15.x).
		sc.idx.addPosting(sc.term, sc.docID, 0, 0)
	} else if !sc.docEnded {
		// Delete marker: remove the document from this term and from the
		// index entirely (fts3.c fts3DeleteTerms writes [docid][0]
		// doclists). Only applies when the docid was NOT already ended by
		// an explicit end-of-doc marker.
		sc.idx.deleteDocFromTerm(sc.term, sc.docID)
	}
	sc.hasPosition = false
	sc.sawColumn = false
	sc.docEnded = true
}

// addPosting records one (term, docid, column, position) hit in the index,
// skipping a hit already present (the same segment data may be loaded from
// both %_content and %_segments for an FTS4 table).
//
// The list is kept ordered by (docid, column, position), which is the order
// SQLite writes doclists in, so the append case is O(1) and an out-of-order
// posting is located by binary search instead of scanning the whole list: the
// per-posting scan made a segment load quadratic in the posting-list length
// (fts3b: 10k docs sharing the same 109 terms — 32s of addPosting scanning).
func (idx *InvertedIndex) addPosting(term string, docID int64, col, pos int) {
	posting := Posting{DocID: docID, Column: col, Position: pos}
	list := idx.index[term]
	if n := len(list); n > 0 && postingCompare(list[n-1], posting) >= 0 {
		at := sort.Search(n, func(k int) bool { return postingCompare(list[k], posting) >= 0 })
		if at < n && postingCompare(list[at], posting) == 0 {
			return // exact triple already present
		}
		list = append(list, Posting{})
		copy(list[at+1:], list[at:])
		list[at] = posting
		idx.index[term] = list
	} else {
		idx.index[term] = append(list, posting)
	}
	idx.invalidateDeferredCaches()
	idx.notePostingDoc(docID)
}

// notePostingDoc registers a document referenced by a posting (even with no
// content columns) so docid lookups and rowid scans see it. The engine's
// SELECT reads FTS rows through the in-memory store; for a real-SQLite FTS3
// table there is no content to recover, so columns are empty strings.
func (idx *InvertedIndex) notePostingDoc(docID int64) {
	if _, ok := idx.docs[docID]; ok {
		return
	}
	idx.docs[docID] = &Document{DocID: docID, Columns: nil}
	if docID >= idx.nextID {
		idx.nextID = docID + 1
	}
}

// deleteDocFromTerm removes a document from one term's postings (a segment
// delete marker, fts3.c fts3DeleteTerms). When the document has no remaining
// postings anywhere in the index it is removed from the document map too, so
// rowid scans and MATCH don't see a deleted document.
func (idx *InvertedIndex) deleteDocFromTerm(term string, docID int64) {
	defer idx.invalidateDeferredCaches()
	postings := idx.index[term]
	filtered := postings[:0]
	for _, p := range postings {
		if p.DocID != docID {
			filtered = append(filtered, p)
		}
	}
	if len(filtered) == 0 {
		delete(idx.index, term)
	} else {
		idx.index[term] = filtered
	}
	// Check whether the document has any other postings.
	for _, postings := range idx.index {
		for _, p := range postings {
			if p.DocID == docID {
				return // still present in another term
			}
		}
	}
	delete(idx.docs, docID)
	delete(idx.docSizes, docID)
}
