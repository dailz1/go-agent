package fileversion

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// The central registry of the physical roots. The registry is one file with
// one lock: every comparison between two roots runs under that lock, so two
// registrations cannot race. A registration is the durable identity of a
// managed directory; the physical identity of the directory — its device
// and inode numbers — is the evidence that the registration still describes
// the same object.
//
// The registry holds two things: the registered roots with their copies,
// and the control project of every session store and thread. The project
// ledger holds the truth about a copy; the copy list of a root is the
// physical index that orders the copy locks.

const (
	// rootMarkerName is the marker file inside a managed root. Its
	// content is the marker's identity. A copied tree carries the marker
	// with it, so the marker alone proves nothing: the physical identity
	// of the directory is the proof.
	rootMarkerName = ".fileversion-root"

	// registryFormat is the format version of the registry file.
	registryFormat = 1

	// maxRegistryBytes bounds the registry file.
	maxRegistryBytes = 8 << 20

	// maxCopyIDLen bounds one copy identifier.
	maxCopyIDLen = 64
)

// RootIdentity is the physical identity of a directory: the device and
// inode numbers that name it on the filesystem that holds it.
type RootIdentity struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

// handle renders the identity as the durable handle of a root.
func (id RootIdentity) handle() string {
	return strconv.FormatUint(id.Dev, 10) + ":" + strconv.FormatUint(id.Ino, 10)
}

// parseIdentity reads an identity from a durable handle.
func parseIdentity(s string) (RootIdentity, bool) {
	dev, ino, ok := strings.Cut(s, ":")
	if !ok {
		return RootIdentity{}, false
	}
	d, err := strconv.ParseUint(dev, 10, 64)
	if err != nil {
		return RootIdentity{}, false
	}
	i, err := strconv.ParseUint(ino, 10, 64)
	if err != nil {
		return RootIdentity{}, false
	}
	return RootIdentity{Dev: d, Ino: i}, true
}

// RegisteredRoot is one physical root in the central registry.
type RegisteredRoot struct {
	// Registration is the durable identity of the root.
	Registration Registration `json:"registration"`

	// CopyIDs are the copies that live in this root, in sorted order.
	// The project ledger holds the truth about a copy; this list is the
	// physical index that orders the copy locks.
	CopyIDs []string `json:"copyIDs"`
}

// ControlProject binds one session store namespace and one thread to the
// single project that controls them.
type ControlProject struct {
	StoreNamespace string `json:"storeNamespace"`
	ThreadID       string `json:"threadID"`
	Project        string `json:"project"`
}

// registryFile is the decoded content of the central registry.
type registryFile struct {
	Fmt      int              `json:"fmt"`
	Roots    []RegisteredRoot `json:"roots"`
	Projects []ControlProject `json:"projects"`
}

// RootRegistry is the central file of the physical root registrations.
type RootRegistry struct {
	path     string
	lockPath string
	pinPath  string

	// mu orders the read-modify-write of the file for the goroutines of
	// one process. The registry lock orders the processes.
	mu sync.Mutex
}

// OpenRootRegistry opens the central registry file. The file itself need
// not exist yet: the first registration creates it.
func OpenRootRegistry(path string) (*RootRegistry, error) {
	if path == "" {
		return nil, fmt.Errorf("fileversion: the root registry has no path: %w", ErrInvalid)
	}
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return nil, fmt.Errorf("fileversion: the root registry path %s is not absolute: %w", path, ErrInvalid)
	}
	return &RootRegistry{
		path:     clean,
		lockPath: clean + ".lock",
		pinPath:  clean + ".lock.pin",
	}, nil
}

// Path returns the path of the registry file.
func (r *RootRegistry) Path() string { return r.path }

// lock takes the registry lock. The caller releases it.
func (r *RootRegistry) lock(ctx context.Context) (func(), error) {
	if err := ensureLockFile(r.lockPath, r.pinPath); err != nil {
		return nil, err
	}
	return pinnedLock{path: r.lockPath, pinPath: r.pinPath}.acquire(ctx)
}

// read loads the registry file. A missing file is an empty registry.
func (r *RootRegistry) read() (registryFile, error) {
	file, err := os.Open(r.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return registryFile{Fmt: registryFormat, Roots: []RegisteredRoot{}, Projects: []ControlProject{}}, nil
		}
		return registryFile{}, fmt.Errorf("fileversion: open the root registry %s: %w", r.path, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return registryFile{}, fmt.Errorf("fileversion: stat the root registry %s: %w", r.path, err)
	}
	if info.Size() > maxRegistryBytes {
		return registryFile{}, fmt.Errorf("fileversion: the root registry %s is too large: %w", r.path, ErrInvalid)
	}
	data := make([]byte, info.Size())
	if _, err := io.ReadFull(file, data); err != nil {
		return registryFile{}, fmt.Errorf("fileversion: read the root registry %s: %w", r.path, err)
	}
	var out registryFile
	if err := decodeCanonicalShape(data, &out); err != nil {
		return registryFile{}, fmt.Errorf("fileversion: the root registry %s is not canonical: %w", r.path, ErrCorruptLog)
	}
	if out.Fmt != registryFormat {
		return registryFile{}, fmt.Errorf("fileversion: the root registry %s has format %d: %w",
			r.path, out.Fmt, ErrUnsupportedFormat)
	}
	if out.Roots == nil {
		out.Roots = []RegisteredRoot{}
	}
	if out.Projects == nil {
		out.Projects = []ControlProject{}
	}
	return out, nil
}

// write replaces the registry file. The new content is synced before it
// replaces the old one, and the directory is synced after the rename.
func (r *RootRegistry) write(file registryFile) error {
	file.Fmt = registryFormat
	if file.Roots == nil {
		file.Roots = []RegisteredRoot{}
	}
	if file.Projects == nil {
		file.Projects = []ControlProject{}
	}
	data, err := encodeCanonical(file)
	if err != nil {
		return fmt.Errorf("fileversion: encode the root registry: %w", err)
	}
	tmp := r.path + ".tmp"
	_ = os.Remove(tmp)
	fd, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("fileversion: write the root registry %s: %w", r.path, err)
	}
	if _, err := fd.Write(data); err != nil {
		fd.Close()
		return fmt.Errorf("fileversion: write the root registry %s: %w", r.path, err)
	}
	if err := fd.Sync(); err != nil {
		fd.Close()
		return fmt.Errorf("fileversion: sync the root registry %s: %w", r.path, err)
	}
	if err := fd.Close(); err != nil {
		return fmt.Errorf("fileversion: close the root registry %s: %w", r.path, err)
	}
	if err := os.Rename(tmp, r.path); err != nil {
		return fmt.Errorf("fileversion: publish the root registry %s: %w", r.path, err)
	}
	if err := syncDirectory(filepath.Dir(r.path)); err != nil {
		return fmt.Errorf("fileversion: sync the directory of the root registry %s: %w", r.path, err)
	}
	return nil
}

// LookupRoot returns the registration of a canonical path. A lookup made
// before a seat is taken is only a hint: it authorizes nothing.
func (r *RootRegistry) LookupRoot(path string) (Registration, bool) {
	canonical, err := filepath.EvalSymlinks(filepath.Clean(path))
	if err != nil {
		return Registration{}, false
	}
	file, err := r.read()
	if err != nil {
		return Registration{}, false
	}
	for _, root := range file.Roots {
		if root.Registration.CanonicalPath == canonical {
			return root.Registration, true
		}
	}
	return Registration{}, false
}
