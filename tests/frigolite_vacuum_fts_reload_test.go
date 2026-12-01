package tests

import . "github.com/pijalu/frigolite"

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestVacuumFTSIndexReloadOnce pins the VACUUM/backup fix that removed the
// quadratic FTS index reload (2026-11-30, fts3b).
//
// The logical backup rebuild copies a vtab's SHADOW tables row by row. Every
// copied row went through execAfterWrite -> ReloadFTSIndex ->
// rebuildFTSFromContentMode, which re-reads the WHOLE %_content shadow: O(docs)
// per row, O(docs^2) per table. Measured on the fts3b workload (10k docs sharing
// the same 109 terms) VACUUM extrapolated to ~30 minutes; the corpus package
// could not finish inside a single tool window.
//
// The fix suppresses the per-row reload for the duration of the copy and
// reloads each FTS index once at the end (the same final state — SQLite needs
// no equivalent because vacuum.c copies pages, so its index and content can
// never drift mid-copy).
//
// The second half of the fix removed the same O(n^2) shape inside the single
// reload: addPosting scanned a term's whole posting list for duplicates, so
// loading a segment whose docs share vocabulary was quadratic in the list
// length. Posting lists are now kept ordered (docid, column, position) — the
// order SQLite writes doclists in — and merges walk two ordered lists.
//
// The elapsed check is a coarse tripwire, not a benchmark: the pre-fix shape
// needed minutes for this workload, the fixed one needs well under a second.
func TestVacuumFTSIndexReloadOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("10k-document FTS VACUUM workload")
	}
	const docs = 4000
	text := strings.Repeat("lorem ipsum dolor sit amet consectetur adipiscing elit ", 4)
	db, err := Open(t.TempDir() + "/fts_vacuum.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if r := db.Exec("CREATE VIRTUAL TABLE t2 USING fts3(c)"); r.Error != nil {
		t.Fatalf("create: %v", r.Error)
	}
	if r := db.Exec("BEGIN"); r.Error != nil {
		t.Fatalf("begin: %v", r.Error)
	}
	for i := 0; i < docs; i++ {
		if r := db.Exec(fmt.Sprintf("INSERT INTO t2 (c) VALUES ('%s %d')", text, i)); r.Error != nil {
			t.Fatalf("insert %d: %v", i, r.Error)
		}
		if i%500 == 499 {
			if r := db.Exec("COMMIT"); r.Error != nil {
				t.Fatalf("commit: %v", r.Error)
			}
			if r := db.Exec("BEGIN"); r.Error != nil {
				t.Fatalf("begin: %v", r.Error)
			}
		}
	}
	if r := db.Exec("COMMIT"); r.Error != nil {
		t.Fatalf("commit: %v", r.Error)
	}

	start := time.Now()
	if r := db.Exec("VACUUM"); r.Error != nil {
		t.Fatalf("vacuum: %v", r.Error)
	}
	elapsed := time.Since(start)
	if elapsed > 20*time.Second {
		t.Fatalf("VACUUM of %d FTS3 docs took %v (quadratic index reload regressed? pre-fix this workload needs ~70s)", docs, elapsed)
	}

	// The reload must leave the index usable: the MATCH set, the document
	// count, and the stored content all survive the rebuild.
	if r := db.Query("SELECT count(*) FROM t2 WHERE c MATCH 'lorem'"); r.Error != nil {
		t.Fatalf("match: %v", r.Error)
	} else if got := fmt.Sprint(r.Rows[0][0]); got != fmt.Sprint(docs) {
		t.Fatalf("MATCH count after VACUUM = %s, want %d", got, docs)
	}
	if r := db.Query("SELECT count(*) FROM t2"); r.Error != nil {
		t.Fatalf("count: %v", r.Error)
	} else if got := fmt.Sprint(r.Rows[0][0]); got != fmt.Sprint(docs) {
		t.Fatalf("row count after VACUUM = %s, want %d", got, docs)
	}
	if r := db.Query("SELECT c FROM t2 WHERE rowid = 1"); r.Error != nil {
		t.Fatalf("content: %v", r.Error)
	} else if got := fmt.Sprint(r.Rows[0][0]); !strings.Contains(got, "lorem ipsum") {
		t.Fatalf("document 1 text after VACUUM = %q", got)
	}

	// An FTS4 sibling with content= reads its text from the external table;
	// the one-shot reload must keep that path working too.
	if r := db.Exec("CREATE TABLE ext(a, b)"); r.Error != nil {
		t.Fatalf("create ext: %v", r.Error)
	}
	if r := db.Exec("CREATE VIRTUAL TABLE f4 USING fts4(content='ext', a, b)"); r.Error != nil {
		t.Fatalf("create fts4: %v", r.Error)
	}
	for i := 0; i < 50; i++ {
		if r := db.Exec(fmt.Sprintf("INSERT INTO ext VALUES ('summer %d', 'winter %d')", i, i)); r.Error != nil {
			t.Fatalf("insert ext %d: %v", i, r.Error)
		}
	}
	if r := db.Exec("INSERT INTO f4(f4) VALUES('rebuild')"); r.Error != nil {
		t.Fatalf("rebuild fts4: %v", r.Error)
	}
	if r := db.Exec("VACUUM"); r.Error != nil {
		t.Fatalf("vacuum with fts4: %v", r.Error)
	}
	if r := db.Query("SELECT count(*) FROM f4 WHERE f4 MATCH 'summer'"); r.Error != nil {
		t.Fatalf("fts4 match: %v", r.Error)
	} else if got := fmt.Sprint(r.Rows[0][0]); got != "50" {
		t.Fatalf("fts4 MATCH count after VACUUM = %s, want 50", got)
	}
	if r := db.Query("SELECT a FROM f4 WHERE f4 MATCH 'summer' AND rowid = 7"); r.Error != nil {
		t.Fatalf("fts4 content: %v", r.Error)
	} else if got := fmt.Sprint(r.Rows[0][0]); got != "summer 6" {
		t.Fatalf("fts4 external content after VACUUM = %q, want %q", got, "summer 6")
	}
}
