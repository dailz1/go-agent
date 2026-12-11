package fileversion

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"io"
)

const (
	frameMagic   = "FVL1"
	frameHeader  = 16
	maxFrameBody = 1 << 20
)

type frameState uint8

const (
	frameOK frameState = iota
	frameTorn
	frameCorrupt
	frameUnsupported
)

func frameCRC(header, body []byte) uint32 {
	return crc32.Update(crc32.Checksum(header[:12], tailCRCTable), tailCRCTable, body)
}

func encodeFrame(body []byte) ([]byte, error) {
	if len(body) > maxFrameBody {
		return nil, ErrRecordTooLarge
	}
	if len(body) == 0 || bytes.IndexByte(body, '\n') >= 0 {
		return nil, ErrInvalid
	}
	frame := make([]byte, frameHeader+len(body)+1)
	copy(frame, frameMagic)
	n := uint32(len(body))
	binary.LittleEndian.PutUint32(frame[4:8], n)
	binary.LittleEndian.PutUint32(frame[8:12], ^n)
	binary.LittleEndian.PutUint32(frame[12:16], frameCRC(frame, body))
	copy(frame[frameHeader:], body)
	frame[len(frame)-1] = '\n'
	return frame, nil
}

// A partial length is legal only if its smallest positive completion fits.
// Once n is complete, every supplied inverse byte must match.
func legalFramePrefix(header []byte) bool {
	m := min(4, len(header))
	if string(header[:m]) != frameMagic[:m] {
		return false
	}
	if len(header) <= 4 {
		return true
	}
	var size [4]byte
	copy(size[:], header[4:])
	n := binary.LittleEndian.Uint32(size[:])
	if n > maxFrameBody {
		return false
	}
	if n == 0 && uint64(1)<<(8*min(4, len(header)-4)) > maxFrameBody {
		return false
	}
	for i := 8; i < min(12, len(header)); i++ {
		if header[i] != ^size[i-8] {
			return false
		}
	}
	return true
}

func readFrame(r io.ReaderAt) ([]byte, frameState, error) {
	return new(frameReader).read(r, 0)
}

// A scan reuses one fixed-size scratch region. No length from the file
// controls an allocation before the checksum has been verified.
type frameReader struct {
	scratch *[maxFrameBody + 1]byte
}

func (r *frameReader) read(f io.ReaderAt, off int64) ([]byte, frameState, error) {
	var header [frameHeader]byte
	h, err := f.ReadAt(header[:], off)
	if err != nil && err != io.EOF {
		return nil, frameOK, err
	}
	if h == 0 {
		return nil, frameOK, nil
	}
	if !legalFramePrefix(header[:h]) {
		return nil, frameCorrupt, nil
	}
	if h < len(header) {
		return nil, frameTorn, nil
	}

	n := int(binary.LittleEndian.Uint32(header[4:8]))
	if r.scratch == nil {
		r.scratch = new([maxFrameBody + 1]byte)
	}
	got, err := f.ReadAt(r.scratch[:n+1], off+frameHeader)
	if err != nil && err != io.EOF {
		return nil, frameOK, err
	}
	body := r.scratch[:min(got, n)]
	if bytes.IndexByte(body, '\n') >= 0 {
		return nil, frameCorrupt, nil
	}
	if got <= n {
		return nil, frameTorn, nil
	}
	if r.scratch[n] != '\n' {
		return nil, frameCorrupt, nil
	}
	if frameCRC(header[:], body) != binary.LittleEndian.Uint32(header[12:]) {
		return nil, frameCorrupt, nil
	}
	return bytes.Clone(body), frameOK, nil
}
