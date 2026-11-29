package exec

import (
	"fmt"
	"strings"
	"testing"

	"github.com/pijalu/frigolite/internal/parse"
)

// TestCollectTemplateSlotsDeepUnionFallback pins the resource guard that
// keeps a long compound VALUES chain from copying an ever-growing step stack
// for every literal slot. A deep template falls back to the COW walker; a
// shallow one keeps the slot-path form. Neither changes bound-value results.
func TestCollectTemplateSlotsDeepUnionFallback(t *testing.T) {
	shallow, err := parse.ParseSQL("SELECT (VALUES(1),(2),(3))")
	if err != nil {
		t.Fatalf("parse shallow: %v", err)
	}
	if slots := collectTemplateSlots(shallow); slots == nil {
		t.Fatal("shallow SELECT should retain slot paths")
	}

	var sqlText strings.Builder
	sqlText.WriteString("SELECT (VALUES")
	for i := 0; i < 200; i++ {
		if i > 0 {
			sqlText.WriteByte(',')
		}
		fmt.Fprintf(&sqlText, "(%d)", i+1)
	}
	sqlText.WriteString(")")
	deep, err := parse.ParseSQL(sqlText.String())
	if err != nil {
		t.Fatalf("parse deep: %v", err)
	}
	if slots := collectTemplateSlots(deep); slots != nil {
		t.Fatalf("deep SELECT should fall back to COW: got %d paths", len(slots.paths))
	}
}
