package storage

import (
	"bytes"
	"encoding/binary"
	"math"
	"reflect"
	"testing"

	"github.com/pijalu/frigolite/internal/util"
)

func TestDecodeRecordPrefixAndHeader(t *testing.T) {
	rec, err := EncodeRecord([]interface{}{int64(42), "hello", nil, []byte{1, 2, 3}, 3.5})
	if err != nil {
		t.Fatal(err)
	}

	types, dataStart, err := ParseRecordHeader(rec)
	if err != nil {
		t.Fatal(err)
	}
	if len(types) != 5 || dataStart <= 0 || dataStart >= len(rec) {
		t.Fatalf("ParseRecordHeader = (%v, %d, %v)", types, dataStart, err)
	}

	// Prefix decode returns the FULL field count but fills only len(out).
	out := make([]interface{}, 2)
	n, err := DecodeRecordPrefix(rec, out)
	if err != nil || n != 5 {
		t.Fatalf("DecodeRecordPrefix = (%d, %v), want (5, nil)", n, err)
	}
	if out[0] != int64(42) || out[1] != "hello" {
		t.Errorf("prefix values = %v, want [42 hello]", out)
	}

	// Empty/out-of-range header sizes are malformed, never a panic.
	if _, err := DecodeRecordPrefix(nil, out); err == nil {
		t.Error("empty record must fail DecodeRecordPrefix")
	}
	corrupt := append([]byte(nil), rec...)
	corrupt[0] = 0xFF // header size beyond the record
	if _, err := DecodeRecordPrefix(corrupt, out); err == nil {
		t.Error("oversized header size must fail DecodeRecordPrefix")
	}
	if _, _, err := ParseRecordHeader(corrupt); err == nil {
		t.Error("oversized header size must fail ParseRecordHeader")
	}
}

func TestDecodeRecordValuesFromTypesForms(t *testing.T) {
	rec, err := EncodeRecord([]interface{}{int64(10), "abc", nil, int64(30)})
	if err != nil {
		t.Fatal(err)
	}
	types, start, err := ParseRecordHeader(rec)
	if err != nil {
		t.Fatal(err)
	}

	all := make([]interface{}, 4)
	if n := DecodeRecordValuesFromTypes(rec, start, all, types, nil); n != 4 {
		t.Fatalf("map-form decode count = %d, want 4", n)
	}
	if !reflect.DeepEqual(all, []interface{}{int64(10), "abc", nil, int64(30)}) {
		t.Errorf("map-form all = %#v", all)
	}

	selected := make([]interface{}, 4)
	if n := DecodeRecordValuesFromTypes(rec, start, selected, types, map[int]bool{1: true}); n != 4 {
		t.Fatalf("map-form selected count = %d, want 4", n)
	}
	if selected[1] != "abc" || selected[0] != nil || selected[3] != nil {
		t.Errorf("map-form selection = %#v", selected)
	}

	cols := make([]interface{}, 4)
	selection := []bool{false, true, false, false}
	if n := DecodeRecordValuesFromTypesCols(rec, start, cols, types, selection); n != 4 {
		t.Fatalf("slice-form count = %d, want 4", n)
	}
	if cols[1] != "abc" || cols[0] != nil || cols[3] != nil {
		t.Errorf("slice-form selection = %#v", cols)
	}

	// A target shorter than the record stops at the target's length.
	short := make([]interface{}, 2)
	if n := DecodeRecordValuesFromTypesCols(rec, start, short, types, nil); n != 2 {
		t.Errorf("short target count = %d, want 2", n)
	}
	// A truncated value body stops decoding without panicking.
	if n := DecodeRecordValuesFromTypes(rec[:start+1], start, all, types, nil); n >= 3 {
		t.Errorf("truncated record decoded %d fields", n)
	}
}

func TestDecodeSerialValues(t *testing.T) {
	cases := []struct {
		st   uint64
		data []byte
		want int64
		ok   bool
	}{
		{SerialInt8, []byte{0xFF}, -1, true},
		{SerialInt16, []byte{0x80, 0x00}, -32768, true},
		{SerialInt24, []byte{0xFF, 0xFF, 0xFF}, -1, true},
		{SerialInt24, []byte{0x7F, 0xFF, 0xFF}, 8388607, true},
		{SerialInt32, []byte{0xFF, 0xFF, 0xFF, 0xFE}, -2, true},
		{SerialInt48, []byte{0x80, 0, 0, 0, 0, 0}, -140737488355328, true},
		{SerialInt64, []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFE}, -2, true},
		{SerialFloat, []byte{0, 0, 0, 0, 0, 0, 0, 0}, 0, false},
	}
	for _, tc := range cases {
		got, ok := DecodeSerialInt64(tc.st, tc.data)
		if got != tc.want || ok != tc.ok {
			t.Errorf("DecodeSerialInt64(%d, %x) = (%d, %v), want (%d, %v)", tc.st, tc.data, got, ok, tc.want, tc.ok)
		}
	}

	f := 3.75
	bits := make([]byte, 8)
	binary.BigEndian.PutUint64(bits, math.Float64bits(f))
	if got := DecodeSerialFloat64(bits); got != f {
		t.Errorf("DecodeSerialFloat64 = %v, want %v", got, f)
	}
	if got := DecodeRecordValue(SerialNull, nil); got != nil {
		t.Errorf("SerialNull decoded as %v", got)
	}
	if got := DecodeRecordValue(SerialInt8, []byte{0x2A}); got != int64(42) {
		t.Errorf("SerialInt8 decoded as %v", got)
	}
	if got := DecodeRecordValue(SerialFloat, bits); got != f {
		t.Errorf("SerialFloat decoded as %v", got)
	}
	if got := DecodeRecordValue(13, []byte("x")); got != "x" {
		t.Errorf("odd serial type should decode as text, got %v", got)
	}
	if got := DecodeRecordValue(14, []byte{9, 8}); !bytes.Equal(got.([]byte), []byte{9, 8}) {
		t.Errorf("even serial type should decode as blob, got %v", got)
	}
	if got := DecodeRecordValue(SerialZero, nil); got != int64(0) {
		t.Errorf("SerialZero decoded as %v", got)
	}
	if got := DecodeRecordValue(SerialOne, nil); got != int64(1) {
		t.Errorf("SerialOne decoded as %v", got)
	}
}

func TestEncodeValueSize(t *testing.T) {
	cases := []struct {
		v      interface{}
		st     uint64
		length int
	}{
		{nil, SerialNull, 0},
		{int64(0), SerialZero, 0},
		{int64(1), SerialOne, 0},
		{int64(127), SerialInt8, 1},
		{int64(128), SerialInt16, 2},
		{int64(1 << 23), SerialInt32, 4},
		{int64(1 << 46), SerialInt48, 6},
		{int64(1 << 47), SerialInt64, 8},
		{math.Inf(1), SerialFloat, 8},
		{"abc", 19, 3}, // text serial type = 13 + 2*len
		{[]byte{1, 2}, 16, 2},
	}
	for _, tc := range cases {
		st, length := EncodeValueSize(tc.v)
		if st != tc.st || length != tc.length {
			t.Errorf("EncodeValueSize(%v) = (%d, %d), want (%d, %d)", tc.v, st, length, tc.st, tc.length)
		}
	}
}

func TestCellSizeCheckPerPageType(t *testing.T) {
	const usable = 512
	smallPayload := []byte("abcde")

	tableLeaf := append([]byte{5, 1}, smallPayload...)
	tableInterior := []byte{0, 0, 0, 2, 1}
	indexLeaf := append([]byte{5}, smallPayload...)
	indexInterior := append([]byte{0, 0, 0, 2, 5}, smallPayload...)

	cases := []struct {
		name     string
		pageType byte
		cell     []byte
		wantSize int
	}{
		{"table leaf", PageTypeLeafTable, tableLeaf, 7},
		{"table interior", PageTypeInteriorTable, tableInterior, 5},
		{"index leaf", PageTypeLeafIndex, indexLeaf, 6},
		{"index interior", PageTypeInteriorIndex, indexInterior, 10},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page := make([]byte, usable)
			page[0] = tc.pageType
			binary.BigEndian.PutUint16(page[3:5], 1)
			cellOff := 8
			if tc.pageType == PageTypeInteriorTable || tc.pageType == PageTypeInteriorIndex {
				cellOff = 12
			}
			iCellFirst := cellOff + 2
			binary.BigEndian.PutUint16(page[cellOff:cellOff+2], uint16(iCellFirst))
			copy(page[iCellFirst:], tc.cell)

			sz, err := cellSizeCheckAt(page, iCellFirst, usable, tc.pageType)
			if err != nil || sz != tc.wantSize {
				t.Errorf("cellSizeCheckAt = (%d, %v), want (%d, nil)", sz, err, tc.wantSize)
			}
			if err := ValidateCellSizeCheck(page, usable, 0); err != nil {
				t.Errorf("ValidateCellSizeCheck: %v", err)
			}
		})
	}

	// Truncated varints and unknown page types are malformed.
	if _, err := cellSizeCheckAt([]byte{}, 0, usable, PageTypeLeafTable); err == nil {
		t.Error("truncated table-leaf cell must error")
	}
	if _, err := cellSizeCheckAt([]byte{0, 0, 0, 0}, 0, usable, PageTypeInteriorTable); err == nil {
		t.Error("truncated table-interior cell must error")
	}
	if _, err := cellSizeCheckAt([]byte{}, 0, usable, PageTypeLeafIndex); err == nil {
		t.Error("truncated index-leaf cell must error")
	}
	if _, err := cellSizeCheckAt([]byte{0, 0, 0, 0}, 0, usable, PageTypeInteriorIndex); err == nil {
		t.Error("truncated index-interior cell must error")
	}
	if _, err := cellSizeCheckAt([]byte{1, 1, 0}, 0, usable, 0x00); err == nil {
		t.Error("unknown page type must error")
	}
	if _, err := cellSizeCheckAt([]byte{1}, 5, usable, PageTypeLeafTable); err == nil {
		t.Error("cell offset outside page must error")
	}

	// Partial page buffers are explicitly out of scope (return nil).
	if err := ValidateCellSizeCheck([]byte{1, 2, 3}, usable, 0); err != nil {
		t.Errorf("partial page must be skipped: %v", err)
	}

	// A cell pointer below iCellFirst or above iCellLast is corrupt.
	bad := make([]byte, usable)
	bad[0] = PageTypeLeafTable
	binary.BigEndian.PutUint16(bad[3:5], 1)
	binary.BigEndian.PutUint16(bad[8:10], 0) // below iCellFirst=10
	if err := ValidateCellSizeCheck(bad, usable, 0); err != ErrMalformedImage {
		t.Errorf("low cell pointer = %v, want ErrMalformedImage", err)
	}
	binary.BigEndian.PutUint16(bad[8:10], 511) // above iCellLast=508
	if err := ValidateCellSizeCheck(bad, usable, 0); err != ErrMalformedImage {
		t.Errorf("high cell pointer = %v, want ErrMalformedImage", err)
	}

	// An overflowing cell extent is corrupt even when the pointer is in range.
	overflowPage := make([]byte, usable)
	overflowPage[0] = PageTypeLeafTable
	binary.BigEndian.PutUint16(overflowPage[3:5], 1)
	// A large payload written near the end makes pc+sz exceed usableSize.
	binary.BigEndian.PutUint16(overflowPage[8:10], 505)
	plenBuf := make([]byte, util.VarintLen(500))
	util.PutVarint(plenBuf, 500)
	copy(overflowPage[505:], plenBuf)
	if err := ValidateCellSizeCheck(overflowPage, usable, 0); err != ErrMalformedImage {
		t.Errorf("overflowing cell = %v, want ErrMalformedImage", err)
	}
}

func TestCellSizeHelpersAndRoundTrip(t *testing.T) {
	const usable = 4096
	if got := MinLocalPayload(usable, CellTableLeaf); got != ((usable-12)*32/255)-23 {
		t.Errorf("MinLocalPayload = %d", got)
	}
	if got := LocalPayloadSize(10, usable, CellTableLeaf); got != 10 {
		t.Errorf("small payload local size = %d, want 10", got)
	}
	if got := LocalPayloadSize(10_000, usable, CellIndexLeaf); got <= 0 || got > MaxLocalPayload(usable, CellIndexLeaf) {
		t.Errorf("overflow payload local size = %d", got)
	}

	cell := &Cell{Type: CellTableLeaf, RowID: 7, Payload: []byte("hello")}
	buf := make([]byte, len(EncodeCell(cell))+4)
	n := EncodeCellInto(cell, buf)
	if n <= 0 {
		t.Fatalf("EncodeCellInto wrote %d bytes", n)
	}
	appended := AppendEncodedCell([]byte{0xAA}, cell)
	if appended[0] != 0xAA || len(appended) < 2 {
		t.Fatalf("AppendEncodedCell = %x", appended)
	}

	var out Cell
	sz, err := DecodeTableLeafCellAndSize(buf[:n], 0, usable, &out)
	if err != nil {
		t.Fatal(err)
	}
	if out.RowID != 7 || !bytes.Equal(out.Payload, []byte("hello")) || sz < 1 {
		t.Errorf("DecodeTableLeafCellAndSize = (rowid=%d, payload=%q, size=%d)", out.RowID, out.Payload, sz)
	}
	if sz2, err := TableLeafCellSizeAt(buf[:n], 0, usable); err != nil || sz2 != sz {
		t.Errorf("TableLeafCellSizeAt = (%d, %v), want (%d, nil)", sz2, err, sz)
	}
}
