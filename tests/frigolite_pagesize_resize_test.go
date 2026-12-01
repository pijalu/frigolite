package tests

import . "github.com/pijalu/frigolite"

import (
	"fmt"
	"os"
	"testing"
)

// TestNativePageSizeResizeEmptyDatabase pins pagesize-1.6..1.8: on a database
// that has never allocated a page, successive page_size assignments remain
// effective even after a smaller value was set and rejected.
func TestNativePageSizeResizeEmptyDatabase(t *testing.T) {
	t.Chdir(t.TempDir())

	db, err := Open("test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	set := func(n int) {
		t.Helper()
		r := db.Exec(fmt.Sprintf("PRAGMA page_size=%d", n))
		if r.Error != nil {
			t.Fatal(r.Error)
		}
	}
	got := func(want int) {
		t.Helper()
		r := db.Query("PRAGMA page_size")
		if r.Error != nil {
			t.Fatal(r.Error)
		}
		if len(r.Rows) != 1 || len(r.Rows[0]) != 1 {
			t.Fatalf("PRAGMA page_size returned %v", r.Rows)
		}
		if v := fmt.Sprint(r.Rows[0][0]); v != fmt.Sprint(want) {
			t.Fatalf("PRAGMA page_size=%s, want %d", v, want)
		}
	}

	set(511)
	// The first assignment is invalid and leaves the default untouched; its
	// exact default is build-dependent, so the pin starts at the first valid
	// power-of-two value.
	set(512)
	got(512)
	set(8192)
	got(8192)
	set(65537)
	got(8192) // out of range: keep the current value
	set(1234)
	got(8192) // not a power of two: keep the current value

	fi, err := os.Stat("test.db")
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != 0 {
		t.Fatalf("empty database file size=%d, want 0 (SQLite lazy creation)", fi.Size())
	}
}
