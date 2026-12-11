package fileversion

import (
	"fmt"
	"io"
)

type logScan struct {
	records   []record
	end       int64
	lastStart int64
	torn      bool
}

func scanLog(f io.ReaderAt) (logScan, error) {
	var scan logScan
	var reader frameReader
	seen := make(map[string]struct{})
	for {
		body, state, err := reader.read(f, scan.end)
		if err != nil {
			return logScan{}, err
		}
		if state == frameTorn {
			scan.torn = true
			return scan, nil
		}
		if state == frameCorrupt {
			return logScan{}, fmt.Errorf("fileversion: frame at byte %d: %w", scan.end, ErrCorruptLog)
		}
		if body == nil {
			return scan, nil
		}
		r, state := decodeRecord(body)
		if state == frameUnsupported {
			return logScan{}, fmt.Errorf("fileversion: record at byte %d: %w", scan.end, ErrUnsupportedFormat)
		}
		if state != frameOK || r.Seq != uint64(len(scan.records))+1 {
			return logScan{}, fmt.Errorf("fileversion: record at byte %d: %w", scan.end, ErrCorruptLog)
		}
		// All supported records currently use step "c".
		if _, dup := seen[r.Op]; dup {
			return logScan{}, fmt.Errorf("fileversion: repeated operation at byte %d: %w", scan.end, ErrCorruptLog)
		}
		seen[r.Op] = struct{}{}
		scan.records = append(scan.records, r)
		scan.lastStart = scan.end
		scan.end += int64(frameHeader + len(body) + 1)
	}
}

func repairTail(f file, end int64) error {
	if err := f.Truncate(end); err != nil {
		return err
	}
	return f.Sync()
}

// refreshLog is the framing-only refresh; takeover adds object and index
// verification before confirming a new holder stamp.
func (s *Store) refreshLog() error {
	if s.confirmTail() {
		return nil
	}
	s.invalidateTail()
	return s.reconcile()
}

func (s *Store) reconcile() error {
	scan, err := scanLog(s.logFile)
	if err != nil {
		return err
	}
	if scan.torn {
		err = repairTail(s.logFile, scan.end)
	} else {
		err = s.logFile.Sync()
	}
	if err != nil {
		return err
	}
	s.logEnd = scan.end
	s.tailFrameStart = scan.lastStart
	return nil
}
