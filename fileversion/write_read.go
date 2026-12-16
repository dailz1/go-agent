package fileversion

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
)

// The read side of the write service.
//
// A read for update hands out the bytes of a path or a witnessed absence,
// and with them the credential that stands for what it saw. The credential
// names the committed object of the bytes when that object is published:
// the bytes of a file that is not in the library have no object, and a
// write over them is refused, so an edit that was not captured yet is
// never overwritten.

// readWholeFile reads a file of the managed tree under the decode cap.
func readWholeFile(root writeDir, target string) ([]byte, error) {
	file, err := root.Open(target)
	if err != nil {
		return nil, fmt.Errorf("fileversion: the path %q may not be opened: %w", target, err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxDecodeBytes+1))
	if err != nil {
		return nil, fmt.Errorf("fileversion: the path %q may not be read: %w", target, err)
	}
	if int64(len(data)) > maxDecodeBytes {
		return nil, fmt.Errorf("fileversion: the path %q is larger than the decode cap: %w",
			target, ErrBlobTooLarge)
	}
	return data, nil
}

// publishedBlob names the object of the bytes when the object is already
// published in the repository.
func (w *Workspace) publishedBlob(ctx context.Context, data []byte) (string, bool) {
	digest := newObjectDigest(blobKind)
	digest.Write(data)
	var hash Hash
	digest.Sum(hash[:0])
	var found bool
	err := w.withProject(ctx, func(idx *index) error {
		_, found = w.store.known[hash]
		return nil
	})
	if err != nil {
		return "", false
	}
	return hash.String(), found
}

// readIDOf names one read of one path. The name covers the copy, the
// generation, the path and the state that was seen, so a credential of one
// read never stands for the state of another.
func readIDOf(req UpdateRequest, state FileState) string {
	digest := sha256.New()
	write := func(part []byte) {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(part)))
		digest.Write(length[:])
		digest.Write(part)
	}
	write([]byte(req.Copy.CopyID))
	var generation [8]byte
	binary.BigEndian.PutUint64(generation[:], req.Copy.Generation)
	digest.Write(generation[:])
	write([]byte(req.Path))
	write([]byte(state.Type))
	if state.Blob != nil {
		write([]byte(*state.Blob))
	}
	return hex.EncodeToString(digest.Sum(nil))
}
