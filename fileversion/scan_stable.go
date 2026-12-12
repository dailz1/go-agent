package fileversion

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// The stable scan.
//
// A scan makes at most three complete attempts and all of them share one
// deadline: the deadline is computed once, before the first attempt, and
// no attempt starts after it.
//
// Every attempt reads the tree, reads every file it finds and reads the
// tree again. A file that is replaced while it is read, a file whose
// metadata moves, a file that appears and a file that vanishes all throw
// the attempt away whole. An error that is not a disappearance ends the
// scan: it is never read as a deletion.

const scanMaxAttempts = 3

// scanDefaultTimeout is the default bound of one scan invocation.
const scanDefaultTimeout = 120 * time.Second

// scanClock is the clock seam of the scan: the deadline and the windows
// come from here.
var scanClock = time.Now

// scanSession is one scan of one managed root.
type scanSession struct {
	tree     liveTree
	scope    ScanScope
	base     map[string]Entry
	deadline time.Time
	windows  []ScanWindow
	rootDev  uint64
	hasDev   bool
}

// scannedFile is one file the scan read.
type scannedFile struct {
	rel    string
	mode   uint32
	size   uint64
	hash   Hash
	mtime  int64
	change int64
	stamp  fileStamp
}

// fileStamp is the metadata of one file: what the scan compares before and
// after it reads the bytes.
type fileStamp struct {
	size      int64
	mtime     int64
	change    int64
	hasChange bool
	mode      uint32
}

// stampOf reads the stamp of a file.
func stampOf(info os.FileInfo) fileStamp {
	stamp := fileStamp{
		size:  info.Size(),
		mtime: info.ModTime().UnixNano(),
		mode:  uint32(info.Mode().Perm()),
	}
	if change, ok := changeStamp(info); ok {
		stamp.change = change
		stamp.hasChange = true
	}
	return stamp
}

// unstableError marks an attempt that must be thrown away and tried again.
type unstableError struct {
	reason string
}

func (e *unstableError) Error() string {
	return "fileversion: the scan is unstable: " + e.reason
}

// run makes the attempts of one scan and returns the files of the attempt
// that settled.
func (s *scanSession) run(ctx context.Context) (map[string]scannedFile, error) {
	var last error
	for attempt := uint64(1); attempt <= scanMaxAttempts; attempt++ {
		if !scanClock().Before(s.deadline) {
			return nil, fmt.Errorf("fileversion: the scan ran out of time: %w", ErrBusy)
		}
		start := scanClock()
		files, err := s.attempt(ctx)
		end := scanClock()
		s.windows = append(s.windows, ScanWindow{
			Attempt:    attempt,
			StartUTCns: start.UnixNano(),
			EndUTCns:   end.UnixNano(),
			ElapsedNS:  end.Sub(start).Nanoseconds(),
		})
		if err == nil {
			return files, nil
		}
		var unstable *unstableError
		if !errors.As(err, &unstable) {
			return nil, err
		}
		last = err
	}
	return nil, fmt.Errorf("fileversion: the scan did not settle in %d attempts: %w", scanMaxAttempts, last)
}

// window is the window of the attempt that settled.
func (s *scanSession) window() ScanWindow {
	if len(s.windows) == 0 {
		return ScanWindow{}
	}
	return s.windows[len(s.windows)-1]
}

// attempt is one complete pass over the scope.
