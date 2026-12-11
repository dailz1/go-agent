package fileversion

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	treeMagic       = "FVT1"
	emptyTreeWire   = treeMagic + "\x00\x00\x00\x00"
	treeHeaderSize  = len(emptyTreeWire)
	treeEntryPrefix = 3
	treeFileFields  = 12
	treeFileTag     = 1
	treeDirTag      = 2
)

var emptyTreeHash = hashTree([]byte(emptyTreeWire))

type treeEntry struct {
	Name  string
	Dir   bool
	Entry // For a directory only Hash is used, and it refers to a tree object.
}

func treeSortKey(e treeEntry) string {
	if e.Dir {
		return e.Name + "/"
	}
	return e.Name
}

func compareTreeEntries(a, b treeEntry) int {
	return strings.Compare(treeSortKey(a), treeSortKey(b))
}

func validTreeName(name string) bool {
	return name != "" && len(name) <= math.MaxUint16 && name != "." && name != ".." &&
		!strings.ContainsAny(name, "/\x00") && utf8.ValidString(name)
}

func hashTree(raw []byte) (h Hash) {
	digest := newObjectDigest(treeKind)
	_, _ = digest.Write(raw)
	digest.Sum(h[:0])
	return h
}

// encodeTree canonicalizes unordered input without modifying the input slice.
func encodeTree(entries []treeEntry) ([]byte, error) {
	entries = slices.Clone(entries)
	slices.SortFunc(entries, compareTreeEntries)
	if err := checkTreeEntries(entries); err != nil {
		return nil, fmt.Errorf("encode tree: %w", err)
	}
	return encodeOrderedTree(entries)
}

// encodeOrderedTree serializes entries already validated and kept in Git order.
func encodeOrderedTree(entries []treeEntry) ([]byte, error) {
	if uint64(len(entries)) > math.MaxUint32 {
		return nil, fmt.Errorf("encode tree: too many entries: %w", ErrInvalid)
	}
	size := uint64(treeHeaderSize)
	for _, e := range entries {
		size += uint64(treeEntryPrefix + len(e.Name) + len(e.Hash))
		if !e.Dir {
			size += treeFileFields
		}
	}
	if size > math.MaxInt {
		return nil, fmt.Errorf("encode tree: size exceeds addressable memory: %w", ErrInvalid)
	}
	raw := make([]byte, 0, int(size))
	raw = append(raw, treeMagic...)
	raw = binary.LittleEndian.AppendUint32(raw, uint32(len(entries)))
	for _, e := range entries {
		tag := byte(treeFileTag)
		if e.Dir {
			tag = treeDirTag
		}
		raw = append(raw, tag)
		raw = binary.LittleEndian.AppendUint16(raw, uint16(len(e.Name)))
		raw = append(raw, e.Name...)
		raw = append(raw, e.Hash[:]...)
		if !e.Dir {
			raw = binary.LittleEndian.AppendUint64(raw, e.Size)
			raw = binary.LittleEndian.AppendUint32(raw, e.Mode)
		}
	}
	return raw, nil
}

func decodeTree(raw []byte) ([]treeEntry, error) {
	if len(raw) < treeHeaderSize || string(raw[:len(treeMagic)]) != treeMagic {
		return nil, fmt.Errorf("decode tree: invalid header: %w", ErrCorruptObject)
	}
	count := binary.LittleEndian.Uint32(raw[len(treeMagic):])
	raw = raw[treeHeaderSize:]
	const minEntrySize = treeEntryPrefix + 1 + len(Hash{})
	if uint64(count) > uint64(len(raw)/minEntrySize) {
		return nil, fmt.Errorf("decode tree: invalid entry count: %w", ErrCorruptObject)
	}
	entries := make([]treeEntry, 0, int(count))
	for range count {
		if len(raw) < treeEntryPrefix {
			return nil, fmt.Errorf("decode tree: truncated entry header: %w", ErrCorruptObject)
		}
		nameLen := int(binary.LittleEndian.Uint16(raw[1:]))
		size := treeEntryPrefix + nameLen + len(Hash{})
		var e treeEntry
		switch raw[0] {
		case treeFileTag:
			size += treeFileFields
		case treeDirTag:
			e.Dir = true
		default:
			return nil, fmt.Errorf("decode tree: unknown entry tag: %w", ErrCorruptObject)
		}
		if len(raw) < size {
			return nil, fmt.Errorf("decode tree: truncated entry body: %w", ErrCorruptObject)
		}
		nameEnd := treeEntryPrefix + nameLen
		e.Name = string(raw[treeEntryPrefix:nameEnd])
		hashEnd := nameEnd + copy(e.Hash[:], raw[nameEnd:size])
		if !e.Dir {
			e.Size = binary.LittleEndian.Uint64(raw[hashEnd:size])
			e.Mode = binary.LittleEndian.Uint32(raw[hashEnd+8 : size])
		}
		entries = append(entries, e)
		raw = raw[size:]
	}
	if len(raw) != 0 {
		return nil, fmt.Errorf("decode tree: trailing bytes: %w", ErrCorruptObject)
	}
	if err := checkTreeEntries(entries); err != nil {
		return nil, fmt.Errorf("decode tree: %w: %w", err, ErrCorruptObject)
	}
	return entries, nil
}

func checkTreeEntries(entries []treeEntry) error {
	for i, e := range entries {
		if !validTreeName(e.Name) || e.Dir && (e.Size != 0 || e.Mode != 0) {
			return fmt.Errorf("invalid directory entry %q: %w", e.Name, ErrInvalid)
		}
		if i > 0 && compareTreeEntries(entries[i-1], e) >= 0 {
			return fmt.Errorf("entry %q out of order: %w", e.Name, ErrInvalid)
		}
		// A same-named file sorts before its directory, possibly separated by
		// other entries (foo, foo.bar, foo/), so adjacency is not enough.
		if e.Dir {
			if _, duplicate := slices.BinarySearchFunc(entries[:i], treeEntry{Name: e.Name}, compareTreeEntries); duplicate {
				return fmt.Errorf("duplicate entry %q: %w", e.Name, ErrInvalid)
			}
		}
	}
	return nil
}
