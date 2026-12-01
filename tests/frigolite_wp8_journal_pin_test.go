package tests

import . "github.com/pijalu/frigolite"

import (
	"os"
	"path/filepath"
	"testing"
)

// TestNativeJournalPersistSize pins jrnlmode-2.x: a read transaction in
// journal_mode=persist must not grow the sidecar journal.
func TestNativeJournalPersistSize(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.db")
	auxPath := filepath.Join(dir, "aux.db")
	db, err := Open(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	journal := mainPath + "-journal"
	for _, sql := range []string{
		"ATTACH '" + auxPath + "' AS aux",
		"PRAGMA main.journal_mode = persist",
		"PRAGMA aux.journal_mode = persist",
		"CREATE TABLE abc(a, b, c)",
		"CREATE TABLE aux.def(d, e, f)",
		"BEGIN; INSERT INTO abc VALUES(1,2,3); INSERT INTO def VALUES(4,5,6); COMMIT",
	} {
		if r := db.Exec(sql); r.Error != nil {
			t.Fatalf("%s: %v", sql, r.Error)
		}
	}
	assertJournalSize := func(label string) {
		t.Helper()
		st, err := os.Stat(journal)
		if err != nil {
			if os.IsNotExist(err) {
				return
			}
			t.Fatal(err)
		}
		if st.Size() != 0 {
			t.Fatalf("%s: journal size = %d, want 0", label, st.Size())
		}
	}
	assertJournalSize("after commit")
	r := db.Query("SELECT * FROM abc")
	if r.Error != nil {
		t.Fatal(r.Error)
	}
	assertJournalSize("after select")
}

// TestNativeJournalTruncateReuse pins journal2-1.2/1.3: in journal_mode=truncate
// the pager keeps the journal fd open across COMMITs, so a second INSERT reuses
// it and fires no second xOpen. The oracle oplog for the second INSERT is empty
// ("{}"). A regression here shows up as an unexpected "xOpen test.db-journal".
func TestNativeJournalTruncateReuse(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.db")
	db, err := Open(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var opens []string
	db.SetJournalFileOpHook(func(op, path string) {
		if op == "xOpen" {
			opens = append(opens, filepath.Base(path))
		}
	})
	if r := db.Exec("CREATE TABLE t1(a, b)"); r.Error != nil {
		t.Fatalf("create: %v", r.Error)
	}
	// The default-mode CREATE above opens+closes+deletes its journal; reset.
	opens = nil
	if r := db.Query("PRAGMA journal_mode = truncate; INSERT INTO t1 VALUES(1, 2);"); r.Error != nil {
		t.Fatalf("mode+insert: %v", r.Error)
	}
	if len(opens) != 1 {
		t.Fatalf("first truncate insert: xOpen = %v, want exactly 1", opens)
	}
	opens = nil
	if r := db.Exec("INSERT INTO t1 VALUES(3, 4)"); r.Error != nil {
		t.Fatalf("second insert: %v", r.Error)
	}
	if len(opens) != 0 {
		t.Fatalf("second truncate insert: xOpen = %v, want none (fd reused)", opens)
	}
}
