package tests

import . "github.com/pijalu/frigolite"

import (
	"strings"
	"testing"
)

// TestFTSCorruptSegmentRootDoclist pins FTS3's node-record validation
// (fts3_write.c fts3SegReaderNext): a segdir root whose doclist framing is
// broken makes MATCH report SQLITE_CORRUPT, while a query that never walks
// past the last readable term still succeeds. Expected errors match the
// sqlite3 3.54 oracle (fts4record 1.3.2-1.5.3).
func TestFTSCorruptSegmentRootDoclist(t *testing.T) {
	db, err := Open("")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if r := db.Exec(`CREATE VIRTUAL TABLE t1 USING fts4(x);
INSERT INTO t1 VALUES('terma terma terma termb');`); r.Error != nil {
		t.Fatalf("setup: %v", r.Error)
	}

	// A doclist whose final byte is not the 0x00 terminator: term "termb"
	// carries one, so both MATCH 'termb' and MATCH 'term*' must fail.
	terminator := "00057465726D6105010203030004016203010501"
	if r := db.Exec("UPDATE t1_segdir SET root = X'" + terminator + "'"); r.Error != nil {
		t.Fatalf("update: %v", r.Error)
	}
	for _, q := range []string{
		`SELECT snippet(t1) FROM t1 WHERE t1 MATCH 'term*'`,
		`SELECT snippet(t1) FROM t1 WHERE t1 MATCH 'termb'`,
	} {
		r := db.Query(q)
		if r.Error == nil || !strings.Contains(r.Error.Error(), "database disk image is malformed") {
			t.Fatalf("%s: want malformed, got rows=%v err=%v", q, r.Rows, r.Error)
		}
	}

	// A framing break AFTER the last readable term: a prefix scan that must
	// advance past "termb" fails, an exact-term query reads its own doclist
	// and succeeds.
	junk := "00057465726D61050102030300040162040105FF0001010101010101010101"
	if r := db.Exec("UPDATE t1_segdir SET root = X'" + junk + "'"); r.Error != nil {
		t.Fatalf("update junk: %v", r.Error)
	}
	if r := db.Query(`SELECT snippet(t1) FROM t1 WHERE t1 MATCH 'term*'`); r.Error == nil ||
		!strings.Contains(r.Error.Error(), "database disk image is malformed") {
		t.Fatalf("prefix scan past broken term: want malformed, got rows=%v err=%v", r.Rows, r.Error)
	}
	if r := db.Query(`SELECT snippet(t1) FROM t1 WHERE t1 MATCH 'terma'`); r.Error != nil {
		t.Fatalf("exact term before the break must succeed: %v", r.Error)
	}
}
