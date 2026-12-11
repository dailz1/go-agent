package fileversion

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

const (
	metaName = "meta"

	// metaFormat is the meta format version this build reads and writes.
	metaFormat = 1

	// maxMetaBytes bounds one meta file; anything larger is not a meta.
	maxMetaBytes = 64 << 10
)

// devInode pins a file by its device and inode numbers; meta records it for
// the lock files so Open can detect a swapped or recreated lock.
type devInode struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

// storeInfo is the decoded content of one repository's meta.
type storeInfo struct {
	id      string
	fmt     int
	quota   int64
	maxBlob int64
	lock    devInode
	readers devInode
}

// metaBytes renders meta as canonical JSON: keys in UTF-8 byte order
// (fmt, id, lock, maxBlob, quota, readers), integers in decimal.
func metaBytes(info storeInfo) []byte {
	return []byte(fmt.Sprintf(
		`{"fmt":%d,"id":%q,"lock":{"dev":%d,"ino":%d},"maxBlob":%d,"quota":%d,"readers":{"dev":%d,"ino":%d}}`,
		info.fmt, info.id,
		info.lock.Dev, info.lock.Ino,
		info.maxBlob, info.quota,
		info.readers.Dev, info.readers.Ino,
	))
}

type metaJSON struct {
	Fmt     *int      `json:"fmt"`
	ID      *string   `json:"id"`
	Lock    *devInode `json:"lock"`
	MaxBlob *int64    `json:"maxBlob"`
	Quota   *int64    `json:"quota"`
	Readers *devInode `json:"readers"`
}

func readMeta(f fsys, root string) (storeInfo, error) {
	path := filepath.Join(root, metaName)
	file, err := f.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return storeInfo{}, fmt.Errorf("fileversion: open %s: %w", root, ErrNotInitialized)
		}
		return storeInfo{}, fmt.Errorf("fileversion: open %s: read meta: %w", root, err)
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil {
		return storeInfo{}, fmt.Errorf("fileversion: open %s: stat meta: %w", root, err)
	}
	if !st.Mode().IsRegular() || st.Size() > maxMetaBytes {
		return storeInfo{}, fmt.Errorf("fileversion: open %s: meta is not a bounded regular file: %w", root, ErrNotInitialized)
	}
	data := make([]byte, st.Size())
	if _, err := io.ReadFull(file, data); err != nil {
		return storeInfo{}, fmt.Errorf("fileversion: open %s: read meta: %w", root, err)
	}
	return parseMeta(root, data)
}

func parseMeta(root string, data []byte) (storeInfo, error) {
	notInit := func(why string) (storeInfo, error) {
		return storeInfo{}, fmt.Errorf("fileversion: open %s: meta %s: %w", root, why, ErrNotInitialized)
	}
	// The probe is a full-input parse: trailing garbage or a second
	// top-level value fails here, before anything is trusted. A newer
	// format must surface as ErrUnsupportedFormat even when the rest of
	// the object would not validate under this build's rules.
	var probe struct {
		Fmt *int `json:"fmt"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return notInit("unparsable")
	}
	if probe.Fmt == nil {
		return notInit("missing fmt")
	}
	if *probe.Fmt > metaFormat {
		return storeInfo{}, fmt.Errorf("fileversion: open %s: meta fmt %d: %w", root, *probe.Fmt, ErrUnsupportedFormat)
	}
	var raw metaJSON
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return notInit("unparsable")
	}
	if *raw.Fmt != metaFormat {
		return notInit("unknown fmt")
	}
	if raw.ID == nil || raw.Lock == nil || raw.MaxBlob == nil || raw.Quota == nil || raw.Readers == nil {
		return notInit("incomplete")
	}
	if !validID(*raw.ID) {
		return notInit("bad id")
	}
	if err := validateLimits(*raw.Quota, *raw.MaxBlob); err != nil {
		return notInit("bad limits")
	}
	return storeInfo{
		id:      *raw.ID,
		fmt:     *raw.Fmt,
		quota:   *raw.Quota,
		maxBlob: *raw.MaxBlob,
		lock:    *raw.Lock,
		readers: *raw.Readers,
	}, nil
}

func checkPinned(f fsys, path string, want devInode) error {
	st, err := f.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("fileversion: open: %s is missing: %w", path, ErrCorruptLog)
		}
		return fmt.Errorf("fileversion: open: stat %s: %w", path, err)
	}
	got, ok := devInoOf(st)
	if !ok {
		return fmt.Errorf("fileversion: open: %s has no stat identity", path)
	}
	if got != want {
		return fmt.Errorf("fileversion: open: %s was replaced (have dev %d ino %d, want dev %d ino %d): %w",
			path, got.Dev, got.Ino, want.Dev, want.Ino, ErrCorruptLog)
	}
	return nil
}

func validID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
