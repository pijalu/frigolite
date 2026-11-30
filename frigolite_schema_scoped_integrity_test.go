package frigolite_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pijalu/frigolite"
)

// TestNativeSchemaQualifiedIntegrityCheck pins PRAGMA <schema>.integrity_check
// to the named schema. The backup generated suite opens a second connection
// on the source file before another connection writes it; checking all schemas
// observes that stale main cache and falsely reports a backup index mismatch.
// Oracle: sqlite3 3.54.0.
func TestNativeSchemaQualifiedIntegrityCheck(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.db")
	dstPath := filepath.Join(dir, "dst.db")

	src, err := frigolite.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := frigolite.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if res := dst.Exec("ATTACH '" + dstPath + "' AS bak"); res.Error != nil {
		t.Fatal(res.Error)
	}

	for _, sqlText := range []string{
		"PRAGMA page_size = 1024",
		"BEGIN; CREATE TABLE t1(a, b); CREATE INDEX i1 ON t1(a, b);",
	} {
		if res := src.Exec(sqlText); res.Error != nil {
			t.Fatalf("%s: %v", sqlText, res.Error)
		}
	}
	for i := 1; i <= 5; i++ {
		sqlText := fmt.Sprintf("INSERT INTO t1 VALUES(%d, '%s')", i, strings.Repeat(string(rune('a'+i)), 1000))
		if res := src.Exec(sqlText); res.Error != nil {
			t.Fatal(res.Error)
		}
	}
	if res := src.Exec("COMMIT"); res.Error != nil {
		t.Fatal(res.Error)
	}
	if res := dst.Exec("PRAGMA bak.page_size = 512"); res.Error != nil {
		t.Fatal(res.Error)
	}

	b, err := src.NewBackup(dst, "bak", "main")
	if err != nil {
		t.Fatal(err)
	}
	for {
		rc := b.Step(1)
		if rc != "SQLITE_OK" {
			break
		}
	}
	if rc := b.Finish(); rc != "SQLITE_OK" {
		t.Fatalf("backup finish got %s", rc)
	}
	res := dst.Query("PRAGMA bak.integrity_check")
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if got := flattenUpsertIdentityRows(res.Rows); got != "ok" {
		t.Fatalf("integrity_check got [%s], want ok", got)
	}
}
