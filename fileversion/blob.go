package fileversion

import (
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

const (
	objectMagic           = "FVO1"
	objectHeaderSize      = 22
	blobKind         byte = 0x01
	treeKind         byte = 0x02
	rawEncoding      byte = 0
	flateEncoding    byte = 1
)

func newObjectDigest(kind byte) hash.Hash {
	h := sha256.New()
	h.Write([]byte{kind})
	return h
}

// stageObject only writes private temp names. The caller owns the returned
// temp and must recheck admission under the project lock before publishing.
func (s *Store) stageObject(kind byte, src Source) (h Hash, raw, stored int64, tmp string, err error) {
	if kind != blobKind && kind != treeKind || (src.Path != "") == (src.Data != nil) {
		return Hash{}, 0, 0, "", fmt.Errorf("stage object: invalid kind or source: %w", ErrInvalid)
	}
	if err := s.checkClosed(); err != nil {
		return Hash{}, 0, 0, "", err
	}
	// Reading atomic meta avoids racing with an in-memory SetLimits update.
	info, err := readMeta(s.fs, s.root)
	if err != nil {
		return Hash{}, 0, 0, "", err
	}
	var source io.Reader = bytes.NewReader(src.Data)
	if src.Path != "" {
		in, err := s.fs.OpenFile(src.Path, os.O_RDONLY, 0)
		if err != nil {
			return Hash{}, 0, 0, "", fmt.Errorf("open object source: %w", err)
		}
		defer in.Close()
		source = in
	}

	plain, err := s.createObjectTemp()
	if err != nil {
		return Hash{}, 0, 0, "", err
	}
	temps := []*objectTemp{plain}
	defer func() {
		for _, t := range temps {
			if closeErr := t.file.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("close staged object: %w", closeErr))
			}
		}
		for _, t := range temps {
			if t.path != tmp {
				err = errors.Join(err, removeObjectTemp(s.fs, t.path))
			}
		}
		if err != nil && tmp != "" {
			err = errors.Join(err, removeObjectTemp(s.fs, tmp))
			tmp = ""
		}
	}()
	if err := writeObjectHeader(plain.file, kind, rawEncoding, 0, 0); err != nil {
		return Hash{}, 0, 0, "", err
	}
	digest := newObjectDigest(kind)
	n, err := io.Copy(io.MultiWriter(io.NewOffsetWriter(plain.file, objectHeaderSize), digest), io.LimitReader(source, info.maxBlob+1))
	if n > info.maxBlob {
		return Hash{}, 0, 0, "", fmt.Errorf("stage object (limit %d): %w", info.maxBlob, ErrBlobTooLarge)
	}
	if err != nil {
		return Hash{}, 0, 0, "", fmt.Errorf("copy object source: %w", err)
	}
	if err := writeObjectHeader(plain.file, kind, rawEncoding, n, n); err != nil {
		return Hash{}, 0, 0, "", err
	}

	kept, size := plain, n
	if n >= 1024 {
		packed, err := s.createObjectTemp()
		if err != nil {
			return Hash{}, 0, 0, "", err
		}
		temps = append(temps, packed)
		compressed, err := compressObject(kind, plain.file, n, packed.file)
		if err != nil {
			return Hash{}, 0, 0, "", err
		}
		if compressed < n {
			kept, size = packed, compressed
		}
	}
	if err := kept.file.Sync(); err != nil {
		return Hash{}, 0, 0, "", fmt.Errorf("sync staged object: %w", err)
	}
	digest.Sum(h[:0])
	return h, n, size, kept.path, nil
}

type objectTemp struct {
	file file
	path string
}

func (s *Store) createObjectTemp() (*objectTemp, error) {
	dir := filepath.Join(s.root, objectsName, "tmp")
	for {
		suffix, err := randHex(16)
		if err != nil {
			return nil, err
		}
		path := filepath.Join(dir, s.holderID()+"-"+suffix)
		fd, err := s.fs.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("create staged object: %w", err)
		}
		return &objectTemp{file: fd, path: path}, nil
	}
}

func removeObjectTemp(disk fsys, path string) error {
	if err := disk.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove staged object: %w", err)
	}
	return nil
}

func writeObjectHeader(fd file, kind, encoding byte, raw, stored int64) error {
	var header [objectHeaderSize]byte
	copy(header[:4], objectMagic)
	header[4], header[5] = kind, encoding
	binary.LittleEndian.PutUint64(header[6:14], uint64(raw))
	binary.LittleEndian.PutUint64(header[14:22], uint64(stored))
	n, err := fd.WriteAt(header[:], 0)
	if err != nil {
		return fmt.Errorf("write object header: %w", err)
	}
	if n != len(header) {
		return fmt.Errorf("write object header: %w", io.ErrShortWrite)
	}
	return nil
}

func compressObject(kind byte, plain file, raw int64, packed file) (int64, error) {
	if err := writeObjectHeader(packed, kind, flateEncoding, raw, 0); err != nil {
		return 0, err
	}
	z, err := flate.NewWriter(io.NewOffsetWriter(packed, objectHeaderSize), flate.BestSpeed)
	if err != nil {
		return 0, fmt.Errorf("create object compressor: %w", err)
	}
	n, err := io.Copy(z, io.NewSectionReader(plain, objectHeaderSize, raw))
	if err = errors.Join(err, z.Close()); err != nil {
		return 0, fmt.Errorf("compress object: %w", err)
	}
	if n != raw {
		return 0, fmt.Errorf("compress object: %w", io.ErrUnexpectedEOF)
	}
	info, err := packed.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat compressed object: %w", err)
	}
	size := info.Size() - objectHeaderSize
	return size, writeObjectHeader(packed, kind, flateEncoding, raw, size)
}
