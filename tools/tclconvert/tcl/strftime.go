// SPDX-License-Identifier: GPL-3.0-or-later
package tcl

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// commandStrftime implements the testfixture `strftime FORMAT UNIXTIMESTAMP`
// command (test1.c strftime_cmd): gmtime() plus the C library's strftime().
// date4.test compares SQLite's strftime() against this C-library reference for
// 24,859 timestamps; without the command the converter produced empty
// expectations (`{}` -> NULL) for every one of them.
func commandStrftime(i *Interp, rawWords []rawWord, args []string, localVars map[string]string) error {
	if len(args) != 2 {
		return fmt.Errorf("wrong # args: should be \"strftime FORMAT UNIXTIMESTAMP\"")
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(args[1]), 10, 64)
	if err != nil {
		return fmt.Errorf("expected integer but got %q", args[1])
	}
	i.vars[""] = cStrftime(args[0], time.Unix(ts, 0).UTC())
	return nil
}

// strftimeLiterals are conversions rendered verbatim on UTC time.
var strftimeLiterals = map[byte]string{
	'%': "%", 'n': "\n", 't': "\t", 'z': "+0000", 'Z': "GMT",
}

// strftimeLayouts are conversions rendered through a Go time layout.
var strftimeLayouts = map[byte]string{
	'a': "Mon", 'A': "Monday", 'b': "Jan", 'h': "Jan", 'B': "January",
	'c': "Mon Jan  2 15:04:05 2006", 'D': "01/02/06", 'F': "2006-01-02",
	'r': "03:04:05 PM", 'R': "15:04", 'T': "15:04:05", 'x': "01/02/06",
	'X': "15:04:05",
}

// strftimeNumeric is one numeric strftime conversion and its format.
type strftimeNumeric struct {
	format string
	value  func(time.Time) int
}

// strftimeNumbers are the numeric conversions used by the corpus.
var strftimeNumbers = map[byte]strftimeNumeric{
	'C': {"%02d", func(t time.Time) int { return t.Year() / 100 }},
	'd': {"%02d", func(t time.Time) int { return t.Day() }},
	'e': {"%2d", func(t time.Time) int { return t.Day() }},
	'G': {"%04d", func(t time.Time) int { y, _ := t.ISOWeek(); return y }},
	'g': {"%02d", func(t time.Time) int { y, _ := t.ISOWeek(); return y % 100 }},
	'H': {"%02d", func(t time.Time) int { return t.Hour() }},
	'I': {"%02d", strftimeHour12},
	'j': {"%03d", func(t time.Time) int { return t.YearDay() }},
	'k': {"%2d", func(t time.Time) int { return t.Hour() }},
	'l': {"%2d", strftimeHour12},
	'm': {"%02d", func(t time.Time) int { return int(t.Month()) }},
	'M': {"%02d", func(t time.Time) int { return t.Minute() }},
	's': {"%d", func(t time.Time) int { return int(t.Unix()) }},
	'S': {"%02d", func(t time.Time) int { return t.Second() }},
	'u': {"%d", strftimeWeekday1},
	'U': {"%02d", func(t time.Time) int { return (t.YearDay() + 6 - int(t.Weekday())) / 7 }},
	'V': {"%02d", func(t time.Time) int { _, w := t.ISOWeek(); return w }},
	'w': {"%d", func(t time.Time) int { return int(t.Weekday()) }},
	'W': {"%02d", func(t time.Time) int {
		wd := (int(t.Weekday()) + 6) % 7
		return (t.YearDay() + 6 - wd) / 7
	}},
	'y': {"%02d", func(t time.Time) int { return t.Year() % 100 }},
	'Y': {"%d", func(t time.Time) int { return t.Year() }},
}

// strftimeHour12 renders midnight and noon as 12, as C's %I/%l do.
func strftimeHour12(t time.Time) int {
	h := t.Hour() % 12
	if h == 0 {
		return 12
	}
	return h
}

// strftimeWeekday1 renders Sunday as 7, as C's %u does.
func strftimeWeekday1(t time.Time) int {
	wd := int(t.Weekday())
	if wd == 0 {
		return 7
	}
	return wd
}

// cStrftime renders the strftime() conversions the corpus uses, following
// POSIX/C-library semantics on a UTC broken-down time. Unknown conversions are
// copied through verbatim, as glibc does.
func cStrftime(format string, t time.Time) string {
	var b strings.Builder
	for pos := 0; pos < len(format); pos++ {
		if format[pos] != '%' || pos+1 >= len(format) {
			b.WriteByte(format[pos])
			continue
		}
		pos++
		writeStrftimeConversion(&b, format[pos], t)
	}
	return b.String()
}

// writeStrftimeConversion renders one conversion code.
func writeStrftimeConversion(b *strings.Builder, code byte, t time.Time) {
	if literal, ok := strftimeLiterals[code]; ok {
		b.WriteString(literal)
		return
	}
	if layout, ok := strftimeLayouts[code]; ok {
		b.WriteString(t.Format(layout))
		return
	}
	if numeric, ok := strftimeNumbers[code]; ok {
		fmt.Fprintf(b, numeric.format, numeric.value(t))
		return
	}
	switch code {
	case 'p':
		b.WriteString(strftimeMeridiem(t, false))
	case 'P':
		b.WriteString(strftimeMeridiem(t, true))
	default:
		b.WriteByte('%')
		b.WriteByte(code)
	}
}

// strftimeMeridiem renders AM/PM, optionally lowercased for %P.
func strftimeMeridiem(t time.Time, lower bool) string {
	if t.Hour() >= 12 {
		if lower {
			return "pm"
		}
		return "PM"
	}
	if lower {
		return "am"
	}
	return "AM"
}
