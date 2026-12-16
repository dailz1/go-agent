package main

// The one-time bootstrap of a project.
//
// A managed directory becomes a project of the version repository in
// four steps: the repository exists, the physical root is registered,
// the live files of the directory are committed as the first version
// of the line "main", and the ledger of the project records the open
// project, the physical copy and the binding of the thread to that copy.
// The steps run once: a project whose copy is registered answers the
// next call with its registration and writes nothing.
//
// The ledger records are the typed records of the version layer, the
// same ones the storage core folds. The example appends them through
// the public AppendOperation: the host opens a session over them, and
// a run without a registered copy has no seat to take.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dailz1/go-agent/fileversion"
)

// mainLine is the line the first version of a project opens.
const mainLine = "main"

// projectSettings names the project a bootstrap creates.
type projectSettings struct {
	// RepositoryPath is the version repository's directory.
	RepositoryPath string

	// RootRegistryPath is the file holding the central root registrations.
	RootRegistryPath string

	// WorkspacePath is the managed physical workspace directory.
	WorkspacePath string

	// Project names the project ledger.
	Project string

	// CopyID names the physical copy the bootstrap registers.
	CopyID string

	// StoreNamespace is the namespace of the session store the thread
	// lives in.
	StoreNamespace string

	// ThreadID names the durable thread the copy is bound to.
	ThreadID string

	// Quota bounds the repository in bytes; zero keeps the default.
	Quota int64
}

// blobKindPrefix is the kind byte the object store hashes in front of
// every blob (fileversion/blob.go, blobKind). A caller that commits
// inline content supplies the content hash, and the package exports no
// helper for it, so the example computes the same digest.
const blobKindPrefix = 0x01

// blobHash is the content hash of one blob.
func blobHash(data []byte) fileversion.Hash {
	digest := sha256.New()
	digest.Write([]byte{blobKindPrefix})
	digest.Write(data)
	var hash fileversion.Hash
	digest.Sum(hash[:0])
	return hash
}

// bootstrapProject makes the managed directory a project of the
// repository and returns the registration of its physical root.
//
// The repository is created when its directory holds none. The
// workspace is opened once to learn whether the copy is registered
// already; the first version and the ledger records are written only
// for a project that has no copy yet.
func bootstrapProject(ctx context.Context, s projectSettings) (fileversion.Registration, error) {
	if err := os.MkdirAll(s.WorkspacePath, 0o700); err != nil {
		return fileversion.Registration{}, fmt.Errorf("create the managed directory: %w", err)
	}
	if _, err := os.Stat(filepath.Join(s.RepositoryPath, "meta")); errors.Is(err, fs.ErrNotExist) {
		var options []fileversion.Option
		if s.Quota > 0 {
			options = append(options, fileversion.WithQuota(s.Quota))
		}
		repository, err := fileversion.Create(ctx, s.RepositoryPath, options...)
		if err != nil {
			return fileversion.Registration{}, fmt.Errorf("create the version repository: %w", err)
		}
		if err := repository.Close(); err != nil {
			return fileversion.Registration{}, fmt.Errorf("close the new repository: %w", err)
		}
	}
	// The files of the first version are listed before the root is
	// registered: the registration writes its marker into the managed
	// directory, and the marker is no version of a file.
	changes, err := liveChanges(s.WorkspacePath)
	if err != nil {
		return fileversion.Registration{}, err
	}
	workspace, err := fileversion.OpenWorkspace(ctx, fileversion.WorkspaceConfig{
		RepositoryPath:   s.RepositoryPath,
		RootRegistryPath: s.RootRegistryPath,
		WorkspacePath:    s.WorkspacePath,
		Project:          s.Project,
		StoreNamespace:   s.StoreNamespace,
		ThreadID:         s.ThreadID,
	})
	if err != nil {
		return fileversion.Registration{}, fmt.Errorf("open the workspace: %w", err)
	}
	defer workspace.Close()
	ledger, err := workspace.ReadLedger(ctx)
	if err != nil {
		return fileversion.Registration{}, fmt.Errorf("read the ledger of the project: %w", err)
	}
	if slices.ContainsFunc(ledger.Copies, func(copy fileversion.CopySummary) bool { return copy.CopyID == s.CopyID }) {
		return workspace.Registration(), nil
	}
	registration := workspace.Registration()
	handle, err := fileversion.Open(ctx, s.RepositoryPath)
	if err != nil {
		return fileversion.Registration{}, fmt.Errorf("open the repository: %w", err)
	}
	defer handle.Close()
	first, err := handle.CommitNode(ctx, "bootstrap:"+s.Project+":first", fileversion.NodeRequest{
		NewLine: mainLine,
		Changes: changes,
	})
	if err != nil {
		return fileversion.Registration{}, fmt.Errorf("commit the first version: %w", err)
	}
	registry, err := fileversion.OpenRootRegistry(s.RootRegistryPath)
	if err != nil {
		return fileversion.Registration{}, fmt.Errorf("open the root registry: %w", err)
	}
	version := fileversion.VersionRef{LineID: first.Line, NodeID: first.ID}
	steps := []struct {
		op  string
		ask fileversion.RecordAsk
		out fileversion.RecordOut
	}{
		{"bootstrap:" + s.Project + ":project",
			&fileversion.ProjectOpenAsk{Project: s.Project, MetaProjectID: s.Project, ShortRadix: 36, ShortWidth: 6},
			&fileversion.ProjectOpenOut{AtUTCns: 1}},
		{"bootstrap:" + s.Project + ":copy",
			&fileversion.CopyRegisterAsk{
				Project: s.Project, CopyID: s.CopyID, Registration: &registration,
				ScopeHash: "bootstrap", Visibility: "online",
				InitialV: version, BaselineImage: fileversion.NodeImage{Kind: "existing", NodeID: first.ID},
			},
			&fileversion.CopyRegisterOut{
				AtUTCns: 2, NewCopyCodes: []uint64{1}, Generation: 1, CopyCode: 1,
				Node: first.ID, Line: first.Line,
			}},
		{"bootstrap:" + s.Project + ":bind",
			&fileversion.BindAsk{
				Project: s.Project,
				Effect: fileversion.BindEffect{
					Reason: "register", CopyID: s.CopyID, NewR: registration, NewGeneration: 1,
					NewV:   version,
					Thread: fileversion.ThreadRef{StoreNamespace: s.StoreNamespace, ThreadID: s.ThreadID},
					ExpectedAfter: fileversion.Expectation{
						CopyID: s.CopyID, ExpectedLine: first.Line, ExpectedGeneration: 1, AnchorNode: first.ID,
					},
				},
			},
			&fileversion.BindOut{AtUTCns: 3, Generation: 1}},
	}
	for _, step := range steps {
		if _, _, err := handle.AppendOperation(ctx, step.op, step.ask, step.out); err != nil {
			return fileversion.Registration{}, fmt.Errorf("record %s: %w", step.op, err)
		}
	}
	if err := registry.RegisterCopy(ctx, registration.RegistrationID, s.CopyID); err != nil {
		return fileversion.Registration{}, fmt.Errorf("register the copy: %w", err)
	}
	return registration, nil
}

// rootMarkerName is the marker the root registry writes into a managed
// root (fileversion/root.go, rootMarkerName). It travels with a copy of
// the root and is never a version of a file.
const rootMarkerName = ".fileversion-root"

// liveChanges lists the regular files of the managed directory as the
// changes of the first version, in path order.
//
// A symbolic link, a device and a directory of the managed directory
// are no version of a file: the first version holds the regular files
// alone, and the walk refuses a directory it cannot read.
func liveChanges(root string) ([]fileversion.Change, error) {
	var changes []fileversion.Change
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Name() == rootMarkerName && filepath.Dir(path) == root {
			return nil
		}
		if entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		changes = append(changes, fileversion.Change{
			Path: filepath.ToSlash(relative), Src: fileversion.Source{Data: data},
			Hash: blobHash(data), Mode: uint32(info.Mode().Perm()),
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list the files of the managed directory: %w", err)
	}
	slices.SortFunc(changes, func(a, b fileversion.Change) int { return strings.Compare(a.Path, b.Path) })
	return changes, nil
}
