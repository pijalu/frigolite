// SPDX-License-Identifier: GPL-3.0-or-later
package tcl

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// commandLSort implements `lsort ?options? list`. The options are -ascii
// (the default), -integer, -real, -dictionary, -command, -index index and
// -decreasing; the result is the sorted list.
//
// The corpus relies on a real sort: trans2.test's `hash1`/`hash2` compute an
// MD5 over the *sorted* records, so a stub that returned the input unchanged
// produced the wrong expectation for every case.
//
// Option words resolve through Tcl's unique-prefix matching (whereC.test's
// `lsort -integer -dec`): an unambiguous prefix of exactly one known option
// selects it, so `-dec` is `-decreasing` and `-int` is `-integer`.
// lsortOptions are lsort's option words in Tcl's option set.
var lsortOptions = []string{
	"-ascii", "-command", "-decreasing", "-dictionary", "-increasing",
	"-index", "-integer", "-nocase", "-real", "-stride", "-unique",
}

// lsortOption resolves one option word the way Tcl resolves command options:
// unique-prefix matching over the known option set. ok is false when the
// word is not a prefix of any option or is ambiguous ("-i" matches three).
func lsortOption(word string) string {
	matches := 0
	name := ""
	for _, n := range lsortOptions {
		if strings.HasPrefix(n, word) {
			matches++
			name = n
		}
	}
	if matches == 1 {
		return name
	}
	return word // not resolvable: hand the word back unchanged
}

func commandLSort(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) == 0 {
		i.vars[""] = ""
		return nil
	}
	cfg, rest, consumed, ok := parseLSortOptions(args)
	if !ok || len(rest) == 0 {
		i.vars[""] = ""
		return nil
	}
	// A sort of a runtime query result cannot be evaluated at conversion
	// time: the rows only exist when the statement runs. The fixture
	// records the sort, and the harness applies it to the rows it renders
	// (where7's count_steps_sort helper).
	if id, ok := i.sortedRuntimeQuery(rawWords, consumed, rest[0]); ok {
		if stmt := i.runtimeStatement(id); stmt != nil {
			stmt.ResultTransform = lsortTransform(cfg.mode, cfg.decreasing, cfg.unique, cfg.index)
		}
		// The sorted rows exist only at run time: the value stays empty,
		// as it was before the runtime value was marked. The sort itself
		// is recorded on the statement, and the harness applies it to the
		// rows it renders.
		i.vars[""] = ""
		return nil
	}
	items := splitList(rest[0])
	key := func(s string) string {
		if cfg.index < 0 {
			return s
		}
		parts := splitList(s)
		if cfg.index >= len(parts) {
			return ""
		}
		return parts[cfg.index]
	}
	sort.SliceStable(items, func(a, b int) bool {
		ka, kb := key(items[a]), key(items[b])
		less := lsortLess(ka, kb, cfg.mode)
		if cfg.decreasing {
			return !less && ka != kb
		}
		return less
	})
	i.vars[""] = tclList(items)
	return nil
}

// lsortConfig holds the resolved options that affect sorting.
type lsortConfig struct {
	mode       string
	index      int
	decreasing bool
	unique     bool
}

// parseLSortOptions resolves the leading option words and returns the list
// argument with the number of consumed raw words.
func parseLSortOptions(args []string) (lsortConfig, []string, int, bool) {
	cfg := lsortConfig{mode: "ascii", index: -1}
	rest := args
	consumed := 0
	for len(rest) > 0 && strings.HasPrefix(rest[0], "-") {
		next, advance, ok := applyLSortOption(&cfg, rest)
		if !ok {
			return cfg, nil, consumed, false
		}
		rest, consumed = next, consumed+advance
	}
	return cfg, rest, consumed, true
}

// applyLSortOption applies one leading lsort option word.
func applyLSortOption(cfg *lsortConfig, rest []string) ([]string, int, bool) {
	opt := lsortOption(rest[0])
	switch opt {
	case "-ascii", "-integer", "-real", "-dictionary":
		cfg.mode = strings.TrimPrefix(opt, "-")
		return rest[1:], 1, true
	case "-decreasing":
		cfg.decreasing = true
		return rest[1:], 1, true
	case "-increasing":
		cfg.decreasing = false
		return rest[1:], 1, true
	case "-unique":
		cfg.unique = true
		return rest[1:], 1, true
	case "-index":
		return applyLSortIndexOption(cfg, rest)
	case "-command", "-stride", "-nocase":
		next, advance := skipLSortOption(opt, rest)
		return next, advance, true
	default:
		return rest[1:], 1, true
	}
}

// applyLSortIndexOption parses an -index option and its argument.
func applyLSortIndexOption(cfg *lsortConfig, rest []string) ([]string, int, bool) {
	if len(rest) < 2 {
		return nil, 0, false
	}
	n, err := strconv.Atoi(rest[1])
	if err != nil {
		return nil, 0, false
	}
	cfg.index = n
	return rest[2:], 2, true
}

// skipLSortOption skips an unmodelled option and, for -command, its argument.
func skipLSortOption(opt string, rest []string) ([]string, int) {
	if opt == "-command" && len(rest) > 1 {
		return rest[2:], 2
	}
	return rest[1:], 1
}

// lsortLess compares two keys using the resolved lsort mode.
func lsortLess(ka, kb, mode string) bool {
	switch mode {
	case "integer":
		return lsortIntegerLess(ka, kb)
	case "real":
		return lsortRealLess(ka, kb)
	case "dictionary":
		return strings.ToLower(ka) < strings.ToLower(kb)
	default:
		return ka < kb
	}
}

// lsortIntegerLess compares two keys as Tcl integers.
func lsortIntegerLess(ka, kb string) bool {
	ia, oka := tclIntegerValue(ka)
	ib, okb := tclIntegerValue(kb)
	switch {
	case oka && okb:
		return ia < ib
	case oka:
		return true
	case okb:
		return false
	default:
		return ka < kb
	}
}

// lsortRealLess compares two keys as Tcl reals.
func lsortRealLess(ka, kb string) bool {
	fa, oka := tclRealValue(ka)
	fb, okb := tclRealValue(kb)
	switch {
	case oka && okb:
		return fa < fb
	case oka:
		return true
	case okb:
		return false
	default:
		return ka < kb
	}
}

// sortedRuntimeQuery reports the query whose rows a sort operates on. The
// rows are reached either through the value itself (the marker of a runtime
// query value) or through the variable that holds it (`set r [db eval $sql]`
// then `lsort -integer $r`).
func (i *Interp) sortedRuntimeQuery(rawWords []rawWord, consumed int, value string) (int, bool) {
	if id, ok := runtimeValueID(value); ok {
		return id, true
	}
	if len(rawWords) <= consumed+1 {
		return 0, false
	}
	name, ok := runtimeVarRef(strings.TrimSpace(rawWords[consumed+1].Text))
	if !ok {
		return 0, false
	}
	id, ok := i.runtimeVars[strings.TrimPrefix(name, "::")]
	return id, ok
}

// lsortTransform renders the fixture's record of a Tcl sort applied to a
// query's rows: the mode, the flags and the element index the comparison
// uses. The harness reads it back and sorts the rendered rows the same way.
func lsortTransform(mode string, decreasing, unique bool, index int) string {
	parts := []string{"lsort", mode}
	if decreasing {
		parts = append(parts, "decreasing")
	}
	if unique {
		parts = append(parts, "unique")
	}
	if index >= 0 {
		parts = append(parts, "index", strconv.Itoa(index))
	}
	return strings.Join(parts, ":")
}

// tclIntegerValue parses a Tcl integer ("0x10", "010", " 42 "); ok is false
// when the text is not an integer.
func tclIntegerValue(s string) (int64, bool) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, false
	}
	neg := false
	switch t[0] {
	case '+':
		t = t[1:]
	case '-':
		neg = true
		t = t[1:]
	}
	base := 10
	switch {
	case strings.HasPrefix(t, "0x"), strings.HasPrefix(t, "0X"):
		base, t = 16, t[2:]
	case strings.HasPrefix(t, "0b"), strings.HasPrefix(t, "0B"):
		base, t = 2, t[2:]
	case strings.HasPrefix(t, "0o"), strings.HasPrefix(t, "0O"):
		base, t = 8, t[2:]
	}
	if t == "" {
		return 0, false
	}
	v, err := strconv.ParseInt(t, base, 64)
	if err != nil {
		return 0, false
	}
	if neg {
		v = -v
	}
	return v, true
}

// tclRealValue parses a Tcl double; ok is false when the text is not numeric.
func tclRealValue(s string) (float64, bool) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(t, 64)
	if err != nil {
		return 0, false
	}
	return f, true
}

// commandMD5 implements the `md5` command the testfixture provides: the
// lowercase hex MD5 digest of the argument (trans2.test's hash1/hash2 use it).
func commandMD5(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) == 0 {
		i.vars[""] = ""
		return nil
	}
	sum := md5.Sum([]byte(args[0]))
	i.vars[""] = hex.EncodeToString(sum[:])
	return nil
}

// commandRandomUUID implements the testfixture's `random_uuid`: a fresh
// random UUID per call. The converter's PRNG is deterministic (see tclRand),
// so the same file always yields the same UUIDs — the fixture's data and the
// expectations derived from it stay consistent.
func commandRandomUUID(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	var b [16]byte
	for idx := 0; idx < 16; idx += 2 {
		v := int64(i.tclRand() * 65536)
		b[idx] = byte(v >> 8)
		b[idx+1] = byte(v)
	}
	// RFC 4122 version 4 / variant bits.
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	i.vars[""] = fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	return nil
}
