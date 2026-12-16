package fileversion

import (
	"time"
)

// ProgramComponent is one completed program component: the instance that
// produced it and the tree of its last completed export. A scan carries
// the component along instead of reading the program-owned paths.
type ProgramComponent struct {
	// InstanceID names the program instance.
	InstanceID string

	// Tree is the tree of the last completed export.
	Tree string
}

// ScanRequest is one request for a full scan of a managed root.
type ScanRequest struct {
	// Occasion names why the scan runs.
	Occasion ScanOccasion

	// Rules are the scope rules of the operation.
	Rules Scope

	// Never are the absolute paths the scan must never read: the version
	// repository, the locks, the session store and the private staging
	// area.
	Never []string

	// Program is the last completed program component carried along.
	Program *ProgramComponent

	// Base is the committed version the scan is compared against.
	Base VersionRef

	// Timeout bounds the whole invocation. Zero means the timeout of the
	// scope rules, and the default is 120 seconds.
	Timeout time.Duration
}

// ScannedFile is one file the scan read.
type ScannedFile struct {
	// Path is the relative path of the file.
	Path string

	// Mode is the permission bits of the file.
	Mode uint32

	// Size is the length of the bytes the scan read.
	Size uint64

	// Hash is the content hash of the bytes the scan read.
	Hash Hash

	// MTime is the modification time the scan saw.
	MTime int64

	// Change is the change indicator the filesystem offered, when it has
	// one.
	Change int64
}

// ScanResult is what a full scan observed.
type ScanResult struct {
	// Files are the observed files by relative path.
	Files map[string]ScannedFile

	// Added are the paths the base does not hold.
	Added []string

	// Modified are the paths whose content or permission bits changed.
	Modified []string

	// Removed are the paths the base holds and the tree no longer has.
	Removed []string

	// Window is the window of the attempt that settled.
	Window ScanWindow

	// Attempts are the windows of every attempt, in order.
	Attempts []ScanWindow

	// Program is the program component carried along.
	Program *ProgramComponent

	// Scope is the frozen scope of the operation.
	Scope ScanScope
}

// liveTree is the seam a scan reads the managed tree through. Every read
// and every stat of a scan goes through it, so a test can put a fault
