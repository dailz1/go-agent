package fileversion

import (
	"bufio"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

func (s *Store) objectPath(h Hash) string {
	name := h.String()
	return filepath.Join(s.root, objectsName, name[:2], name[2:])
}

func (s *Store) openObject(h Hash, kind byte) (io.ReadCloser, error) {
	r, err := s.openObjectFile(h, kind)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// A zero kind accepts either supported kind for verified reuse. The actual
// kind is still validated and participates in the digest.
func (s *Store) openObjectFile(h Hash, kind byte) (_ *objectReader, err error) {
	return s.openObjectAt(s.objectPath(h), h, kind)
}

func (s *Store) openObjectAt(path string, h Hash, kind byte) (_ *objectReader, err error) {
	info, err := s.fs.Lstat(path)
	if err != nil {
		return nil, objectOpenError(h, err)
	}
	if !info.Mode().IsRegular() {
		return nil, corruptObject(h, "not a regular file")
	}
	fd, err := s.fs.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, objectOpenError(h, err)
	}
	defer func() {
		if err != nil {
			if closeErr := fd.Close(); closeErr != nil {
				err = objectOpenError(h, closeErr)
			}
		}
	}()
	info, err = fd.Stat()
	if err != nil {
		return nil, objectOpenError(h, err)
	}
	if !info.Mode().IsRegular() {
		return nil, corruptObject(h, "not a regular file")
	}
	input := &objectInput{Reader: fd}
	var header [objectHeaderSize]byte
	_, err = io.ReadFull(input, header[:])
	if input.err != nil {
		return nil, fmt.Errorf("read object %s header: %w", h, input.err)
	}
	if err != nil {
		return nil, corruptObject(h, "truncated header")
	}
	actual, encoding := header[4], header[5]
	if string(header[:4]) != objectMagic || (actual != blobKind && actual != treeKind) || (kind != 0 && actual != kind) {
		return nil, corruptObject(h, "invalid magic or kind")
	}
	raw := binary.LittleEndian.Uint64(header[6:14])
	stored := binary.LittleEndian.Uint64(header[14:22])
	if raw > uint64(maxDecodeBytes) || stored > uint64(maxDecodeBytes) ||
		info.Size() != objectHeaderSize+int64(stored) {
		return nil, corruptObject(h, "invalid lengths")
	}
	limited := &io.LimitedReader{R: input, N: int64(stored)}
	r := &objectReader{fd: fd, input: input, limited: limited, payload: limited, expected: h,
		digest: newObjectDigest(actual), remaining: int64(raw)}
	switch encoding {
	case rawEncoding:
		if stored != raw {
			return nil, corruptObject(h, "raw length differs from stored length")
		}
	case flateEncoding:
		// flate consumes only the bytes it needs via ReadByte. Buffered
		// read-ahead does not count as consumed input.
		r.buffered = bufio.NewReader(limited)
		r.decoder = flate.NewReader(r.buffered)
		r.payload = r.decoder
	default:
		return nil, corruptObject(h, "invalid encoding")
	}
	return r, nil
}

func objectOpenError(h Hash, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("open object %s: %w: %w", h, ErrObjectMissing, err)
	}
	return fmt.Errorf("open object %s: %w", h, err)
}

func corruptObject(h Hash, reason string) error {
	return fmt.Errorf("object %s: %s: %w", h, reason, ErrCorruptObject)
}

// Remember non-EOF errors even if the decoder or io.ReadFull can return bytes
// without propagating the original I/O failure.
type objectInput struct {
	io.Reader
	err error
}

func (r *objectInput) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

type objectReader struct {
	fd        file
	input     *objectInput
	limited   *io.LimitedReader
	buffered  *bufio.Reader
	decoder   io.ReadCloser
	payload   io.Reader
	expected  Hash
	digest    hash.Hash
	remaining int64
	terminal  error
}

func (r *objectReader) Read(p []byte) (int, error) {
	if r.terminal != nil {
		return 0, r.terminal
	}
	if len(p) == 0 {
		return 0, nil
	}
	if r.remaining == 0 {
		var extra [1]byte
		n, err := r.payload.Read(extra[:])
		return r.finish(0, n != 0, err)
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.payload.Read(p)
	r.remaining -= int64(n)
	r.digest.Write(p[:n])
	return r.finish(n, false, err)
}

func (r *objectReader) finish(n int, excess bool, err error) (int, error) {
	switch {
	case r.input.err != nil:
		r.terminal = fmt.Errorf("read object %s payload: %w", r.expected, r.input.err)
	case excess:
		r.terminal = corruptObject(r.expected, "decoded length exceeds header")
	case err == io.EOF:
		unconsumed := r.limited.N
		if r.buffered != nil {
			unconsumed += int64(r.buffered.Buffered())
		}
		var actual Hash
		r.digest.Sum(actual[:0])
		if r.remaining != 0 || unconsumed != 0 || actual != r.expected {
			r.terminal = corruptObject(r.expected, "length or hash mismatch")
		} else {
			r.terminal = io.EOF
		}
	case err != nil:
		r.terminal = fmt.Errorf("decode object %s: %w: %w", r.expected, ErrCorruptObject, err)
	}
	return n, r.terminal
}

func (r *objectReader) Close() error {
	// flate.Close can repeat a decoding error. Read owns the verdict;
	// Close only releases resources, including after an early exit.
	if r.decoder != nil {
		r.decoder.Close()
	}
	return r.fd.Close()
}
