package pager

import (
	"encoding/binary"
	"os"
)

// hotJournalSuperJournalStale applies pager_playback's super-journal gate. A
// journal whose tail names an existing super-journal belongs to an uncommitted
// multi-file transaction and must roll back; one naming a missing
// super-journal belongs to a committed transaction and is deleted. A failed
// pointer parse falls through to the ordinary header rules.
func hotJournalSuperJournalStale(data []byte) bool {
	sjName, ok := SuperJournalPointerFromData(data)
	return ok && sjName != "" && func() bool {
		_, err := os.Stat(sjName)
		return err != nil
	}()
}

// hotJournalSizeFields validates readJournalHdr's sector/page-size fields.
// A zero journal page size selects the pager's own size (pre-3.5.8 journals);
// a nonzero mismatch is a generation change and is treated as stale.
func hotJournalSizeFields(hdr JournalHeader, pagerPageSize uint32) (uint32, uint32, bool) {
	sector := hdr.SectorSize
	pageSize := hdr.PageSize
	if pageSize == 0 {
		pageSize = pagerPageSize
	}
	if sector < 32 || sector > 0x10000 || sector&(sector-1) != 0 ||
		pageSize < 512 || pageSize > 65536 || pageSize&(pageSize-1) != 0 {
		return 0, 0, false
	}
	if pageSize != pagerPageSize {
		return 0, 0, false
	}
	return sector, pageSize, true
}

// hotJournalRecordPages walks pager_playback records from the first
// header-size-aligned offset. A zero pgno ends the walk (SQLITE_DONE), a pgno
// beyond the database is skipped, and a checksum mismatch stops the walk so
// torn tail records are never trusted. RecordCount caps the walk unless it is
// -1 (0xffffffff, "rest of file is records").
func hotJournalRecordPages(p *Pager, data []byte, hdr JournalHeader, sector, pageSize uint32) []JournalPage {
	hdrSize := int64(sector)
	recSize := int64(pageSize) + 8
	if hdrSize+recSize > int64(len(data)) {
		return nil
	}
	limit := (int64(len(data)) - hdrSize) / recSize
	if hdr.RecordCount >= 0 && hdr.RecordCount < limit {
		limit = hdr.RecordCount
	}
	pages := make([]JournalPage, 0, limit)
	for off := hdrSize; off < hdrSize+limit*recSize; off += recSize {
		rec := data[off : off+recSize]
		pgno := binary.BigEndian.Uint32(rec[0:4])
		if pgno == 0 {
			break
		}
		if pgno > p.numPages {
			continue
		}
		pageData := rec[4 : 4+pageSize]
		cksum := binary.BigEndian.Uint32(rec[4+pageSize : 8+pageSize])
		if JournalChecksum(hdr.CksumInit, pageData) != cksum {
			break
		}
		pages = append(pages, JournalPage{
			PageNumber: pgno,
			Checksum:   cksum,
			Data:       append([]byte(nil), pageData...),
		})
	}
	return pages
}
