package util

import (
	"hash/crc32"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/pijalu/frigolite/internal/value"
)

// SQLite renders REALs with %!.15g: whole values keep a trailing ".0" and
// exponential forms carry ".0" in the mantissa. Non-finite values never show
// Go's leading '+' for positive infinity.
func TestSQLiteValueRendering(t *testing.T) {
	realCases := []struct {
		in   float64
		want string
	}{
		{0, "0.0"},
		{1, "1.0"},
		{-123, "-123.0"},
		{1.5, "1.5"},
		{math.Inf(1), "Inf"},
		{math.Inf(-1), "-Inf"},
		{math.NaN(), "NaN"},
		{1e20, "1.0e+20"},
		{1e-7, "1.0e-07"},
	}
	for _, tc := range realCases {
		if got := FormatSQLiteReal(tc.in); got != tc.want {
			t.Errorf("FormatSQLiteReal(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}

	strCases := []struct {
		in   interface{}
		want string
	}{
		{"abc", "abc"},
		{int64(-42), "-42"},
		{3.5, "3.5"},
		{[]byte("blob"), "blob"},
		{value.ZeroBlob{N: 3}, "\x00\x00\x00"},
		{true, "true"},
	}
	for _, tc := range strCases {
		if got := SQLiteValueString(tc.in); got != tc.want {
			t.Errorf("SQLiteValueString(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// ApplyColumnAffinityClass mirrors SQLite's applyAffinity(): INTEGER and
// NUMERIC convert whole reals and fully-numeric text, REAL widens integers
// and numeric text, TEXT stringifies numbers, BLOB/NONE pass values through.
func TestApplyAffinityClasses(t *testing.T) {
	if got := ApplyColumnAffinity(nil, "INTEGER"); got != nil {
		t.Fatalf("nil affinity = %v, want nil", got)
	}
	if got := ApplyColumnAffinity("7", AffinityNone); !reflect.DeepEqual(got, "7") {
		t.Errorf("NONE affinity = %v, want unchanged text", got)
	}

	tests := []struct {
		name string
		val  interface{}
		aff  rune
		want interface{}
	}{
		{"int whole real", float64(12), 'I', int64(12)},
		{"int fractional real", 12.5, 'I', 12.5},
		{"int saturating real", 9.223372036854776e18, 'I', 9.223372036854776e18},
		{"int lower bound real", -9.223372036854776e18, 'I', -9.223372036854776e18},
		{"int numeric text", "123", 'I', int64(123)},
		{"int real text", "12.5", 'I', 12.5},
		{"int integral real text", "12.0", 'I', int64(12)},
		{"int out of range text", "9223372036854775808", 'I', 9.223372036854776e18},
		{"int nonnumeric text", "1english", 'I', "1english"},
		{"int nan text", "NaN", 'I', "NaN"},
		{"int float passthrough", 1.5, 'I', 1.5},
		{"real from int", int64(7), 'R', float64(7)},
		{"real from int text", "42", 'R', float64(42)},
		{"real from real text", "4.25", 'R', 4.25},
		{"real from junk", "abc", 'R', "abc"},
		{"real from blob", []byte{1}, 'R', []byte{1}},
		{"text from int", int64(-5), 'T', "-5"},
		{"text from whole real", float64(9), 'T', "9.0"},
		{"text from fractional real", 1.25, 'T', "1.25"},
		{"text from very large real", 1e20, 'T', "1e+20"},
		{"numeric whole real", float64(3), 'N', int64(3)},
		{"numeric fractional real", 3.5, 'N', 3.5},
		{"numeric int text", "77", 'N', int64(77)},
		{"numeric real text", "7.5", 'N', 7.5},
		{"numeric integral real text", "7.0", 'N', int64(7)},
		{"numeric junk text", "7x", 'N', "7x"},
		{"blob passthrough", "007", 'B', "007"},
		{"none passthrough", int64(1), 0, int64(1)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ApplyColumnAffinityClass(tc.val, tc.aff)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ApplyColumnAffinityClass(%v, %q) = %#v, want %#v", tc.val, tc.aff, got, tc.want)
			}
		})
	}
}

// The ASCII fold helpers must leave bytes >= 0x80 untouched (SQL keyword
// folding is ASCII-only) while folding A-Z for the callers' fast paths.
func TestFoldASCIIHelpers(t *testing.T) {
	if got := asciiLower('A'); got != 'a' {
		t.Errorf("asciiLower('A') = %q, want 'a'", got)
	}
	if got := asciiLower('['); got != '[' {
		t.Errorf("asciiLower('[') = %q, want '['", got)
	}
	if got := asciiLower(0xC3); got != 0xC3 {
		t.Errorf("asciiLower(0xC3) = %x, want unchanged", got)
	}

	cases := []struct {
		s, sub string
		want   int
	}{
		{"anything", "", 0},
		{"abc", "abcd", -1},
		{"aTableT", "TABLE", 1},
		{"FROMx", "from", 0},
		{"Sélect", "ÉLECT", -1}, // non-ASCII bytes compare literally
		{"no match", "xyz", -1},
		{"ab", "ab", 0},
	}
	for _, tc := range cases {
		if got := IndexFoldASCII(tc.s, tc.sub); got != tc.want {
			t.Errorf("IndexFoldASCII(%q, %q) = %d, want %d", tc.s, tc.sub, got, tc.want)
		}
		wantContains := tc.want >= 0
		if got := ContainsFoldASCII(tc.s, tc.sub); got != wantContains {
			t.Errorf("ContainsFoldASCII(%q, %q) = %v, want %v", tc.s, tc.sub, got, wantContains)
		}
	}

	prefixCases := []struct {
		s, prefix string
		want      bool
	}{
		{"VARCHAR", "var", true},
		{"VARCHAR", "VARCHARX", false},
		{"VARCHAR", "chAr", false},
		{"", "", true},
	}
	for _, tc := range prefixCases {
		if got := HasPrefixFoldASCII(tc.s, tc.prefix); got != tc.want {
			t.Errorf("HasPrefixFoldASCII(%q, %q) = %v, want %v", tc.s, tc.prefix, got, tc.want)
		}
	}

	equalCases := []struct {
		a, b string
		want bool
	}{
		{"Select", "SELECT", true},
		{"Select", "selec", false},
		{"é", "É", false}, // non-ASCII must not fold
		{"a-B", "A-b", true},
	}
	for _, tc := range equalCases {
		if got := EqualFoldASCII(tc.a, tc.b); got != tc.want {
			t.Errorf("EqualFoldASCII(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

// LookupUpperASCII must agree with strings.ToUpper lookup on ASCII, long
// words, already-uppercase words, and non-ASCII fallback words.
func TestLookupUpperASCIIVariants(t *testing.T) {
	m := map[string]int{
		"SELECT": 1,
		"ÉTÉ":    2,
		"LONGKEY": 3,
	}
	cases := []struct {
		key  string
		want int
		ok   bool
	}{
		{"select", 1, true},
		{"SELECT", 1, true},
		{"SeLeCt", 1, true},
		{"été", 2, true},
		{"longkey", 3, true},
		{"missing", 0, false},
	}
	for _, tc := range cases {
		got, ok := LookupUpperASCII(m, tc.key)
		if got != tc.want || ok != tc.ok {
			t.Errorf("LookupUpperASCII(%q) = (%d, %v), want (%d, %v)", tc.key, got, ok, tc.want, tc.ok)
		}
	}
	// A lowercase word longer than the stack buffer takes the fallback path.
	long := strings.Repeat("x", maxFoldKeywordLen+1)
	m[strings.ToUpper(long)] = 4
	if got, ok := LookupUpperASCII(m, long); !ok || got != 4 {
		t.Errorf("long fallback = (%d, %v), want (4, true)", got, ok)
	}
}

func TestCRC32TableMatchesIEEE(t *testing.T) {
	if !reflect.DeepEqual(MakeTable(), crc32.MakeTable(crc32.IEEE)) {
		t.Error("MakeTable() must build the IEEE/SQLite polynomial table")
	}
	// SQLite's documented CRC-32 check vector.
	const want uint32 = 0xCBF43926
	if got := CRC32([]byte("123456789")); got != want {
		t.Errorf("CRC32(123456789) = %08X, want %08X", got, want)
	}
	if got := CRC32(nil); got != 0 {
		t.Errorf("CRC32(nil) = %08X, want 0", got)
	}
}

func TestRegexpUnicodeEscapesAndClasses(t *testing.T) {
	// \uXXXX and \u{XXXXX} are SQLite regexp-extension spellings; Go's engine
	// needs them rewritten to \x{...}.
	for _, tc := range []struct {
		pat, in string
		want    bool
	}{
		{`\u0041`, "A", true},
		{`\u0041`, "B", false},
		{`\u{1F600}`, "😀", true},
		{`[\u0061-\u0063]+`, "abc", true},
	} {
		re, err := CompileRegexp(tc.pat)
		if err != nil {
			t.Fatalf("CompileRegexp(%q): %v", tc.pat, err)
		}
		if got := re.MatchString(tc.in); got != tc.want {
			t.Errorf("%q.MatchString(%q) = %v, want %v", tc.pat, tc.in, got, tc.want)
		}
	}

	if _, err := CompileRegexp(`\uZZZZ`); err == nil {
		t.Error("malformed \\u escape must stay literal and fail compilation")
	}
	if _, err := CompileRegexp(`[abc-]`); err == nil || err.Error() != "unclosed '['" {
		t.Errorf("trailing class '-' = %v, want unclosed '['", err)
	}
	if _, err := CompileRegexp(`[a\-]`); err != nil {
		t.Errorf("escaped class '-' must compile: %v", err)
	}
	if _, err := CompileRegexp("a{1001}"); err == nil || err.Error() != "REGEXP pattern too big" {
		t.Errorf("oversized repeat = %v, want REGEXP pattern too big", err)
	}
	if !isHex4("0aF9") || isHex4("0x09") || isHex4("G000") {
		t.Error("isHex4 must accept exactly four hex digits")
	}
}
