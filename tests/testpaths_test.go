package tests

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// repoRoot returns the module root (the directory holding go.mod).
//
// The suite lives in ./tests, one level below the module root, so a test that
// needs a committed fixture resolves it through this helper instead of a
// working-directory-relative path (some tests chdir into a temp directory).
func repoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("repoRoot: runtime.Caller failed")
	}
	root := filepath.Dir(filepath.Dir(thisFile))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repoRoot: no go.mod above %s: %v", thisFile, err)
	}
	return root
}

// repoPath resolves path elements against the module root.
func repoPath(t *testing.T, elems ...string) string {
	t.Helper()
	return filepath.Join(append([]string{repoRoot(t)}, elems...)...)
}
