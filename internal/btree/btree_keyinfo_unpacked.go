// Packed-vs-unpacked index comparison (sqlite3VdbeRecordCompareWithSkip's
// shape): the CELL side walks serial types in place without boxing, while
// the PROBE side is the caller's already-decoded key values (the delete
// maintenance's old-row values). The field, collation and DESC semantics
// are RecordPayloadCompare's own (CompareKeyField per field, field-count
// tiebreak), so a descent through this comparator positions at the same
// entry the packed comparator would.

package btree

import (
	"bytes"

	"github.com/pijalu/frigolite/internal/storage"
)

// unpackedProbeUsable reports whether every probe value is a plain storage
// scalar the in-place comparator handles exactly (nil, int64, float64,
// string, []byte — the shapes indexStorageValues' unwrapping produces).
// Anything else (wrappers, TextCarrier forms) keeps the packed seek.
func unpackedProbeUsable(values []interface{}) bool {
	for _, v := range values {
		switch v.(type) {
		case nil, int64, float64, string, []byte:
		default:
			return false
		}
	}
	return true
}

// serialClassOf maps a serial type to the decoded-value storage class
// (keyFieldNumeric/Text/Blob). ok=false for the reserved codes 10/11.
func serialClassOf(st uint64) (keyFieldClass, bool) {
	switch {
	case st == 0:
		return keyFieldNumeric, true // NULL handled by the caller
	case st >= 1 && st <= 9:
		return keyFieldNumeric, true
	case st >= 13 && st%2 == 1:
		return keyFieldText, true
	case st >= 12 && st%2 == 0:
		return keyFieldBlob, true
	default:
		return 0, false
	}
}

// probeClassOf mirrors keyFieldClassOf for the probe's plain scalars.
func probeClassOf(v interface{}) keyFieldClass {
	switch v.(type) {
	case int64, float64:
		return keyFieldNumeric
	case string:
		return keyFieldText
	default:
		return keyFieldBlob
	}
}

// indexUnpackedCompare compares a packed index payload in place against the
// unpacked probe values. ok=false reports an anomaly the in-place path does
// not cover (a corrupt header, a reserved serial type, a non-scalar probe
// field) — the caller falls back to the packed comparator for that
// comparison, preserving RecordPayloadCompare's exact semantics.
func indexUnpackedCompare(payload []byte, values []interface{}, ki *KeyInfo, lookup CollationLookup) (int, bool) {
	var stbuf [16]uint64
	types, dataStart, err := storage.ParseRecordHeaderInto(payload, stbuf[:0])
	if err != nil {
		return 0, false
	}
	// Wide records: the packed comparator's scratch window refuses >16
	// fields and re-decodes fully; mirror that refusal so both forms agree.
	if len(types) > 16 || len(values) > 16 {
		return 0, false
	}
	nc, np := len(types), len(values)
	n := nc
	if np < n {
		n = np
	}
	off := dataStart
	for i := 0; i < n; i++ {
		st := types[i]
		length, lerr := storage.SerialTypeLength(st)
		if lerr != nil {
			return 0, false
		}
		if off+int(length) > len(payload) || off+int(length) < 0 {
			return 0, false
		}
		fld := payload[off : off+int(length)]
		rc, ok := compareUnpackedField(st, fld, values[i], ki.collationOf(i), ki.sortFlagOf(i), lookup)
		if !ok {
			return 0, false
		}
		if rc != 0 {
			return rc, true
		}
		off += int(length)
	}
	// The field-count tiebreak: RecordPayloadCompare returns na - nb for
	// a = the cell payload.
	if nc > np {
		return nc - np, true
	}
	if nc < np {
		return nc - np, true
	}
	return 0, true
}

// compareUnpackedField compares one cell field (serial type + in-place
// bytes) against one probe value under the column's collation and sort
// flags — CompareKeyField's semantics with the cell side undecoded.
func compareUnpackedField(st uint64, fld []byte, probe interface{}, collation string, sortFlags byte, lookup CollationLookup) (int, bool) {
	rc, ok := compareUnpackedFieldAsc(st, fld, probe, collation, lookup)
	if !ok {
		return 0, false
	}
	if sortFlags&KeyInfoOrderDesc != 0 {
		return -rc, true
	}
	return rc, true
}

// compareUnpackedFieldAsc is compareUnpackedField without the DESC
// negation — compareKeyFieldAsc's branch structure with the cell side read
// from its serial type.
func compareUnpackedFieldAsc(st uint64, fld []byte, probe interface{}, collation string, lookup CollationLookup) (int, bool) {
	// NULL class ordering (either side NULL: NULL < every value).
	if st == 0 {
		if probe == nil {
			return 0, true
		}
		return -1, true
	}
	if probe == nil {
		return 1, true
	}
	cellClass, ok := serialClassOf(st)
	if !ok {
		return 0, false
	}
	probeClass := probeClassOf(probe)
	if cellClass != probeClass {
		// Cross-class: numerics rank before text before blob.
		if cellClass < probeClass {
			return -1, true
		}
		return 1, true
	}
	switch cellClass {
	case keyFieldNumeric:
		var cellNum interface{}
		switch {
		case st >= 1 && st <= 6:
			v, ok := storage.DecodeSerialInt64(st, fld)
			if !ok {
				return 0, false
			}
			cellNum = v
		case st == 8:
			cellNum = int64(0)
		case st == 9:
			cellNum = int64(1)
		default: // st == 7
			cellNum = storage.DecodeSerialFloat64(fld)
		}
		return compareNumericKeyField(cellNum, probe), true
	case keyFieldText:
		probeText, ok := probe.(string)
		if !ok {
			return 0, false
		}
		switch collation {
		case "NOCASE":
			return nocaseCompare(fld, probeText), true
		case "RTRIM":
			return rtrimCompare(fld, probeText), true
		default:
			if lookup != nil {
				if fn, found := lookup(collation); found {
					return fn(string(fld), probeText), true
				}
			}
			return binaryTextCompare(fld, probeText), true
		}
	default: // keyFieldBlob
		probeBlob, ok := probe.([]byte)
		if !ok {
			return 0, false
		}
		return bytes.Compare(fld, probeBlob), true
	}
}
