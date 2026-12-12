package fileversion

// The runtime manifest is the list of files a command may run against.
//
// The types live here, in a file every platform builds, because the
// machine configuration of the staging area carries the manifest and the
// configuration is portable.

// RuntimeFile is one approved file the staging area copies into its
// synthetic root: the shell, the executables, the interpreters and the
// libraries a command needs. The host filesystem is never bound into the
// stage, so a command only sees what this list names.
type RuntimeFile struct {
	// Source is the absolute path of the file on the host.
	Source string `json:"source"`

	// Target is the absolute path the file takes inside the synthetic
	// root.
	Target string `json:"target"`

	// Mode is the permission bits the copy carries. A file with an
	// execute bit is an approved command; the others are libraries.
	Mode uint32 `json:"mode"`

	// Digest is the hex sha256 of the source content, taken when the
	// manifest is built.
	Digest string `json:"digest"`
}

// RuntimeManifest is the verified list of files one command may run
// against. Every digest is taken when the manifest is built and checked
// again before the wrapper copies anything, so a file that changed in
// between is refused instead of copied.
type RuntimeManifest struct {
	// Files are the approved files, sorted by their target.
	Files []RuntimeFile `json:"files"`
}
