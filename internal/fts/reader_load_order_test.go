// SPDX-License-Identifier: GPL-3.0-or-later
package fts

import "testing"

// TestIndexPostingsStayOrdered pins the posting-list invariant the linear
// load path relies on: every term's list stays ordered by (docid, column,
// position) — the order SQLite writes doclists in (fts3_write.c
// fts3PutDeltaVarint) and sortPostings re-applies before a segment write — and
// an exact (docid, column, position) triple is stored once.
//
// The invariant matters for performance, not just tidiness: addPosting locates
// an out-of-order posting with a binary search instead of scanning the list,
// and MergeFrom walks two ordered lists. The earlier per-posting scan made a
// VACUUM of an FTS3 table quadratic (fts3b: 10k docs sharing the same 109
// terms spent ~32s in addPosting).
func TestIndexPostingsStayOrdered(t *testing.T) {
	idx := NewInvertedIndex()
	// Out-of-order, with duplicates: a sortable order must result and each
	// triple must appear exactly once.
	adds := []Posting{
		{DocID: 5, Column: 0, Position: 3},
		{DocID: 1, Column: 1, Position: 2},
		{DocID: 1, Column: 0, Position: 7},
		{DocID: 5, Column: 0, Position: 3}, // duplicate
		{DocID: 1, Column: 0, Position: 2},
		{DocID: 1, Column: 0, Position: 2}, // duplicate
		{DocID: 3, Column: -1, Position: 0}, // delete marker sorts first for its docid
		{DocID: 3, Column: 0, Position: 1},
	}
	for _, p := range adds {
		idx.addPosting("term", p.DocID, p.Column, p.Position)
	}
	want := []Posting{
		{DocID: 1, Column: 0, Position: 2},
		{DocID: 1, Column: 0, Position: 7},
		{DocID: 1, Column: 1, Position: 2},
		{DocID: 3, Column: -1, Position: 0},
		{DocID: 3, Column: 0, Position: 1},
		{DocID: 5, Column: 0, Position: 3},
	}
	got := idx.index["term"]
	if len(got) != len(want) {
		t.Fatalf("posting count = %d, want %d\ngot: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("posting[%d] = %+v, want %+v\nall: %v", i, got[i], want[i], got)
		}
	}
	for i := 1; i < len(got); i++ {
		if postingCompare(got[i-1], got[i]) >= 0 {
			t.Fatalf("postings not strictly ordered at %d: %+v then %+v", i, got[i-1], got[i])
		}
	}
	// Every referenced document is registered so rowid scans see it.
	for _, docID := range []int64{1, 3, 5} {
		if _, ok := idx.docs[docID]; !ok {
			t.Errorf("doc %d not registered", docID)
		}
	}
}

// TestMergeFromDedupesExactPostings pins MergeFrom's additive-union semantics:
// shared postings stay single, documents from both sides stay visible, and the
// result is ordered so a later merge can walk it linearly.
func TestMergeFromDedupesExactPostings(t *testing.T) {
	dst := NewInvertedIndex()
	dst.addPosting("t", 1, 0, 1)
	dst.addPosting("t", 4, 0, 2)
	src := NewInvertedIndex()
	src.addPosting("t", 4, 0, 2) // shared with dst
	src.addPosting("t", 2, 0, 5)
	src.addPosting("t", 9, 1, 0)

	dst.MergeFrom(src)

	got := dst.index["t"]
	want := []Posting{
		{DocID: 1, Column: 0, Position: 1},
		{DocID: 2, Column: 0, Position: 5},
		{DocID: 4, Column: 0, Position: 2},
		{DocID: 9, Column: 1, Position: 0},
	}
	if len(got) != len(want) {
		t.Fatalf("merged posting count = %d, want %d\ngot: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("merged[%d] = %+v, want %+v\nall: %v", i, got[i], want[i], got)
		}
	}
	for _, docID := range []int64{1, 2, 4, 9} {
		if _, ok := dst.docs[docID]; !ok {
			t.Errorf("doc %d not registered after merge", docID)
		}
	}
}
