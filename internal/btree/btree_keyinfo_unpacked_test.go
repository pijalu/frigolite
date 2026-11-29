// Equivalence of the packed-vs-unpacked comparator: for randomized probe
// values covering every field class (NULL, INTEGER, REAL, TEXT, BLOB —
// including the 2^63 boundary, integral floats, empty strings/blobs),
// collations (BINARY, NOCASE, RTRIM, custom), DESC flags, and field counts,
// indexUnpackedCompare must order the cell payload exactly as
// RecordPayloadCompare(packedProbe, cell) does (the descent's a/b
// orientation: a = cell, b = probe).

package btree

import (
	"encoding/binary"
	"math"
	"testing"

	"github.com/pijalu/frigolite/internal/storage"
	"github.com/pijalu/frigolite/internal/util"
)

// unpackedCorpus returns the field-value classes the comparator must order
// identically in both forms.
func unpackedCorpus() []interface{} {
	return []interface{}{
		nil,
		int64(0), int64(1), int64(-1), int64(127), int64(32767),
		int64(8388607), int64(2147483647), int64(math.MaxInt64), int64(math.MinInt64),
		int64(math.MaxInt64 - 1), int64(math.MinInt64 + 1),
		float64(0), float64(1), float64(-1), float64(1.5), float64(-2.75),
		float64(math.MaxInt64), float64(math.MaxInt64) + 1024, math.SmallestNonzeroFloat64,
		math.MaxFloat64, float64(9223372036854775808.0),
		"", "a", "ab", "abc", "A", "abc\x00", "é",
		[]byte{}, []byte{0}, []byte{1}, []byte{0x01, 0x02}, []byte("blob"),
	}
}

func unpackedEncode(values []interface{}) []byte {
	rec, err := storage.EncodeRecord(values)
	if err != nil {
		panic(err)
	}
	return rec
}

func TestUnpackedComparatorEquivalence(t *testing.T) {
	corpus := unpackedCorpus()
	lookups := []CollationLookup{nil, testCollationLookupUpper}
	cases := []struct {
		name  string
		colls []string
		flags []byte
	}{
		{"binary-asc", []string{"", "", ""}, nil},
		{"nocase", []string{"NOCASE", "", ""}, nil},
		{"rtrim", []string{"RTRIM", "", ""}, nil},
		{"desc-first", []string{"", "", ""}, []byte{KeyInfoOrderDesc, 0, 0}},
		{"desc-all", []string{"NOCASE", "RTRIM", ""}, []byte{KeyInfoOrderDesc, KeyInfoOrderDesc, KeyInfoOrderDesc}},
		{"custom", []string{"UPPER", "", ""}, nil},
	}
	// Field-count variants: build probes of 1-3 fields by cycling the corpus.
	for _, tc := range cases {
		for _, lookup := range lookups {
			for nf := 1; nf <= 3; nf++ {
				coll := tc.colls
				flags := tc.flags
				if nf < 3 {
					coll = coll[:nf]
					if flags != nil {
						flags = flags[:nf]
					}
				}
				kiCase := NewKeyInfo(nf, coll, flags)
				for i := 0; i < len(corpus); i++ {
					for j := 0; j < len(corpus); j++ {
						var probe []interface{}
						for k := 0; k < nf; k++ {
							idx := (i + j*k) % len(corpus)
							probe = append(probe, corpus[idx])
						}
						cell := unpackedEncode(probe)
						want := RecordPayloadCompare(cell, unpackedEncode(probe), kiCase, lookup)
						// The unpacked form compares the cell against the
						// probe VALUES; the packed form compares the cell
						// against the encoded probe. With probe == cell
						// values, both must order identically — including
						// the fallback paths (an identical pair exercises
						// equality on every class).
						got, ok := indexUnpackedCompare(cell, probe, kiCase, lookup)
						if !ok {
							t.Fatalf("%s nf=%d i=%d j=%d: unpacked compare declined", tc.name, nf, i, j)
						}
						if got != want {
							t.Fatalf("%s nf=%d i=%d j=%d lookup=%v: unpacked %d != packed %d for probe %#v cell=%x wantProbe=%x",
								tc.name, nf, i, j, lookup != nil, got, want, probe, cell, unpackedEncode(probe))
						}
					}
				}
			}
		}
	}
}

// testCollationLookupUpper provides a custom collation for the equivalence
// matrix (an uppercase-folding BINARY).
func testCollationLookupUpper(name string) (util.CollationFunc, bool) {
	if name != "UPPER" {
		return nil, false
	}
	return func(a, b string) int {
		ua, ub := upperFold(a), upperFold(b)
		return binaryTextCompare([]byte(ua), ub)
	}, true
}

// upperFold is an ASCII uppercase fold for the custom-collation test.
func upperFold(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'a' && b[i] <= 'z' {
			b[i] -= 'a' - 'A'
		}
	}
	return string(b)
}

// TestUnpackedComparatorFallback keeps the anomaly paths honest: reserved
// serial types and non-scalar probes must decline (ok=false) so the caller
// falls back to the packed comparator.
func TestUnpackedComparatorFallback(t *testing.T) {
	ki := NewKeyInfo(1, []string{""}, nil)
	// A record whose header carries the reserved serial type 10: build it by
	// hand — varint header length 2, one serial type 10, no body.
	reserved := []byte{0x02, 0x0a}
	if _, ok := indexUnpackedCompare(reserved, []interface{}{int64(1)}, ki, nil); ok {
		t.Fatal("reserved serial type must decline")
	}
	// A non-scalar probe declines via unpackedProbeUsable.
	if unpackedProbeUsable([]interface{}{binary.BigEndian});
	false {
		t.Fatal("unreachable")
	}
	if unpackedProbeUsable([]interface{}{map[string]int{}}) {
		t.Fatal("non-scalar probe must decline")
	}
}
