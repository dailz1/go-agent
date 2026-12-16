package fileversion

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
)

const (
	holderTokenSize = 32
	tailStampSize   = holderTokenSize + 8 + 4
)

func (s *Store) holderID() string { return hex.EncodeToString(s.token[:]) }

// confirmTail checks an optimization hint under the project lock. A miss
// carries no durability verdict; the caller must reconcile before log work.
func (s *Store) confirmTail() bool {
	if !s.tailConfirmed {
		return false
	}
	f, err := s.openStamp()
	if err != nil {
		return false
	}
	defer f.Close()
	var stamp [tailStampSize]byte
	if n, err := f.ReadAt(stamp[:], 0); err != nil || n != len(stamp) {
		return false
	}
	if !bytes.Equal(stamp[:holderTokenSize], s.token[:]) {
		return false
	}
	end := int64(binary.LittleEndian.Uint64(stamp[holderTokenSize:]))
	crc, err := s.tailCRC(end)
	return err == nil && crc == binary.LittleEndian.Uint32(stamp[holderTokenSize+8:])
}

func (s *Store) invalidateTail() { s.tailConfirmed = false }

// stampTail runs under the project lock after the caller has synced the log
// and set tailFrameStart to the start of its final frame. The empty log uses
// zero for both offsets and the checksum. The stamp itself is never synced.
func (s *Store) stampTail(end int64) error {
	s.invalidateTail()
	crc, err := s.tailCRC(end)
	if err != nil {
		return fmt.Errorf("fileversion: read tail for stamp: %w", err)
	}
	f, err := s.openStamp()
	if err != nil {
		return err
	}
	var stamp [tailStampSize]byte
	copy(stamp[:holderTokenSize], s.token[:])
	binary.LittleEndian.PutUint64(stamp[holderTokenSize:], uint64(end))
	binary.LittleEndian.PutUint32(stamp[holderTokenSize+8:], crc)
	n, writeErr := f.WriteAt(stamp[:], 0)
	closeErr := f.Close()
	if writeErr != nil {
		return fmt.Errorf("fileversion: write tail stamp: %w", writeErr)
	}
	if n != len(stamp) {
		return fmt.Errorf("fileversion: write tail stamp: %w", io.ErrShortWrite)
	}
	if closeErr != nil {
		return fmt.Errorf("fileversion: close tail stamp: %w", closeErr)
	}
	s.tailConfirmed = true
	return nil
}

// Stamp bytes go through the fsys seam. The independently opened stamp
// descriptor is checked too, so replacing the pathname cannot redirect I/O.
func (s *Store) openStamp() (file, error) {
	path := filepath.Join(s.root, lockName)
	f, err := s.fs.OpenFile(path, lockOpenFlags, 0)
	if err != nil {
		return nil, fmt.Errorf("fileversion: open tail stamp: %w", err)
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("fileversion: stat tail stamp: %w", err)
	}
	if id, ok := devInoOf(st); !ok || id != s.info.lock || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("fileversion: tail stamp lock replaced: %w", ErrCorruptLog)
	}
	return f, nil
}

var tailCRCTable = crc32.MakeTable(crc32.Castagnoli)

// tailCRC verifies only the final bounded FVL1 frame, located using the
// cached offset from the caller's append or scan. It never searches the log.
func (s *Store) tailCRC(end int64) (uint32, error) {
	f, err := s.fs.OpenFile(filepath.Join(s.root, logName), os.O_RDONLY, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !st.Mode().IsRegular() || end < 0 || st.Size() != end {
		return 0, ErrCorruptLog
	}
	if end == 0 {
		return 0, nil
	}
	start := s.tailFrameStart
	var header [16]byte
	if start < 0 || start >= end || end-start < int64(len(header)+2) {
		return 0, ErrCorruptLog
	}
	if _, err := f.ReadAt(header[:], start); err != nil {
		return 0, err
	}
	n := binary.LittleEndian.Uint32(header[4:8])
	if string(header[:4]) != "FVL1" || n == 0 || n > 1<<20 ||
		binary.LittleEndian.Uint32(header[8:12]) != ^n || int64(n)+int64(len(header))+1 != end-start {
		return 0, ErrCorruptLog
	}
	hash := crc32.New(tailCRCTable)
	_, _ = hash.Write(header[:12])
	if _, err := io.CopyN(hash, io.NewSectionReader(f, start+int64(len(header)), int64(n)), int64(n)); err != nil {
		return 0, err
	}
	var lf [1]byte
	if _, err := f.ReadAt(lf[:], end-1); err != nil {
		return 0, err
	}
	crc := hash.Sum32()
	if lf[0] != '\n' || crc != binary.LittleEndian.Uint32(header[12:]) {
		return 0, ErrCorruptLog
	}
	return crc, nil
}
