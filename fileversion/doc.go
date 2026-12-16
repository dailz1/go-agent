// Package fileversion is the file-versioning satellite of the go-agent
// runtime: a version store that keeps every committed version of a managed
// directory tree, so an agent-driven workflow can always return to any
// earlier version, branch from it, and never let a write without a recorded
// previous image clobber a user's unversioned edits.
//
// # Contract
//
// Objects and log records are durable on disk before they become visible to
// any caller. Every write is one transaction under the project lock. The
// log is the only source of truth; everything else, including any in-memory
// index, is a projection rebuilt from it. Open scans and fully verifies the
// log, repairs what is repairable (a torn tail is truncated and re-synced),
// and refuses to serve before verification completes.
//
// # Supported environments
//
// Linux on a local persistent filesystem. The storage core needs working
// flock, hard links, file sync and directory sync. On every other platform
// Create and Open return an error wrapping ErrUnsupported; there is no
// in-process fallback.
//
// # Boundaries
//
// This package currently provides the storage core only: the object store,
// the log, nodes, lines and their queries. Workspace capture, version
// switching, run recovery and thread binding are upper layers added to this
// same package by later tasks; agent integration, approvals and the
// model-facing tools live in fileversion/host. The version store itself
// must never sit inside the captured scope — keeping the repository outside
// is the host's job. The kernel never imports this package, and this
// package never imports the kernel or any other satellite.
//
// # Quotas and reclamation
//
// Create stores Limits in the repository meta: Quota bounds the bytes kept
// under objects/ (garbage included; -1 removes the limit) and MaxBlob caps
// one admittable object, never above the absolute 4 GiB decode cap. A
// commit that would exceed the quota is rejected whole with an error
// matching ErrQuotaExceeded; it publishes nothing and appends no record.
// Versions are never deleted automatically: deletion is an explicit,
// protected operation, and physical space returns only through an explicit
// sweep of unreferenced objects.
package fileversion
