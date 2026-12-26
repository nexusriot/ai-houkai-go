package memory

import "path/filepath"

// JournalFileReport is what Journal.Verify found in one file.
type JournalFileReport struct {
	Name       string  `json:"name"`
	Entries    int     `json:"entries"`
	Unnumbered int     `json:"unnumbered"` // written before numbering, or when the lock failed
	Unreadable int     `json:"unreadable"` // torn or damaged lines
	BadCRC     []int64 `json:"bad_crc"`    // seqs
	Duplicates []int64 `json:"duplicates"` // seqs
}

// JournalReport is the result of Journal.Verify.
type JournalReport struct {
	OK     bool                `json:"ok"`
	Head   int64               `json:"head"`
	Oldest int64               `json:"oldest"`
	Gaps   [][2]int64          `json:"gaps"` // first, last missing
	Files  []JournalFileReport `json:"files"`
}

// Verify checks every line on disk: numbering, checksums, torn lines.
func (j *Journal) Verify() JournalReport {
	report := JournalReport{OK: true, Gaps: [][2]int64{}, Files: []JournalFileReport{}}
	var last int64
	for _, path := range j.Files() {
		found := JournalFileReport{Name: filepath.Base(path), BadCRC: []int64{}, Duplicates: []int64{}}
		j.lines(path, 0, func(line []byte) bool {
			e, ok := j.decode(line)
			seq := lineSeq(line)
			if !ok {
				found.Unreadable++
				// A damaged line that still shows its number is not a gap.
				last = max(last, seq)
				return true
			}
			found.Entries++
			if seq == 0 {
				found.Unnumbered++
				return true
			}
			if !lineCRCOK(line) {
				found.BadCRC = append(found.BadCRC, seq)
			}
			if seq <= last {
				found.Duplicates = append(found.Duplicates, seq)
			} else if last > 0 && seq > last+1 && e.Op != "restore_backup" {
				// A restored backup starts its numbers above what the journal
				// it replaced had given out.
				report.Gaps = append(report.Gaps, [2]int64{last + 1, seq - 1})
			}
			if report.Oldest == 0 {
				report.Oldest = seq
			}
			last = max(last, seq)
			return true
		})
		report.Files = append(report.Files, found)
	}
	report.Head = last
	for _, f := range report.Files {
		if f.Unreadable > 0 || len(f.BadCRC) > 0 || len(f.Duplicates) > 0 {
			report.OK = false
		}
	}
	if len(report.Gaps) > 0 {
		report.OK = false
	}
	return report
}
