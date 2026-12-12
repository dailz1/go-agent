# fileversion

`github.com/dailz1/go-agent/fileversion` is a satellite package in the root module, and it imports only the standard library. It is the version store of the go-agent runtime: it keeps every committed version of a managed directory tree, so that a later workspace layer can go back to any earlier version, branch from it, and never let a write without a recorded previous image clobber a user's unversioned edits.

This part of the package is the storage core. It provides the object store, the log, the nodes, the lines and their queries. Workspace capture, version switching, run recovery and thread binding are upper layers that later tasks add to this same package; agent integration, approvals and the model-facing tools live in `fileversion/host`. The kernel never imports this package, and this package never imports the kernel or another satellite. This file is the binding contract of the storage core.

Contract:

- **What a repository holds.** A repository is a directory with these entries. `meta` is canonical JSON holding the format version, a random repository id, the quota, the maximum blob size, and the device and inode identity of the two lock files. `Create` writes it last, so a directory without a valid `meta` is not a repository. `lock` is the project lock file and the target of `flock`; it also carries the tail stamp. `readers.lock` is the reader gate file, which a sweep takes exclusively and refuses to wait for. `holders/` holds one file per open handle, named by a random 64-character hexadecimal token and locked for the lifetime of that handle, so a holder file whose lock is free proves that its process is gone. `objects/` is the content-addressed object store, where a file blob or a directory tree lives at `objects/<2 hex>/<62 hex>` under the SHA-256 of its content. `objects/tmp/` holds private staging files. `log` is the append-only log of committed operations.

- **Objects.** An object file carries a 22-byte header (the magic `FVO1`, a kind byte, an encoding byte, the raw length and the stored length) followed by the content. Content of 1 KiB or more is flate-compressed when compression makes it smaller. The hash covers a domain prefix that separates file content from tree content, so the same bytes used as a blob and as a tree never collide. Every read checks the header and the lengths before it hands out a byte, and the hash when the stream ends.

- **Content trees.** A version is a directory tree, and each directory is one object. Its entries are sorted by name, and a directory is compared as if its name ended with a slash, so the directory `docs` sorts after the file `docs.txt` and before the file `docsx`. A file entry carries the content hash, the size in bytes and the permission bits. Identical content is stored once: a commit that repeats a blob reuses the object that is already there. The empty tree is an object as well, so the root of every version resolves to a stored object.

- **The log.** A frame is the magic `FVL1`, a 16-byte header (the body length, its inverted length and a CRC32C of the header and body), the canonical JSON record and a newline. One frame body is capped at 1 MiB. A record is one committed operation: `node` for a version, `line_name` for a rename, `describe` for a description revision, and `delete` for a tombstone. The log is the only source of truth. The in-memory index is a projection rebuilt by folding the records in order, so a repository can be reconstructed from the log alone even after the objects of deleted versions have been reclaimed.

- **Persist before visible.** A commit stages every new object in a private file under `objects/tmp/`, syncs it, and publishes it under the project lock by hard-linking it into `objects/`; the shard directories are synced before the record that names the object is appended. The log frame is synced before the index changes and before the call returns. Nothing that a caller can observe exists only in memory.

- **One transaction per write.** `CommitNode` takes the project lock twice. The first hold is short: it compares the receipt table and reads the preconditions. The lock is then released while the sources are read and the objects are staged, so a large file never blocks another handle. The second hold rechecks the preconditions, admits the new bytes against the quota, publishes the staged objects and appends the record. The other writes, `Delete`, `RenameLine` and `Describe`, are one lock-held transaction each.

- **Idempotent retries.** Every write carries an operation ID. A retry under the same ID returns the original result without reading a source again and without appending a second record, and it answers the same way after the node has been deleted. A retry whose content differs from the content already committed under that ID is `ErrOperationMismatch`.

- **Open-time takeover.** `Open` replays the whole log, verifies the objects the live projection reaches, truncates an incomplete final frame and re-syncs it, converges leftover repair names, removes the staging files of dead holders, and syncs the objects and the log before it serves anything. A store that cannot be verified this way is not served.

- **Tail rules.** The tail stamp is an optimization hint, never a verdict. It holds the writing handle's token, the confirmed log end and the CRC32C of the final frame, and a stamp that does not match all three is a miss. A miss sends the store to a full takeover instead of trusting the stamp. The length of the log is never a proof by itself: an incomplete final frame, whether a partial header or a partial body, is torn and gets truncated, while a complete frame whose checksum fails is corrupt and the whole log is refused.

- **Quota and admission.** The quota bounds the bytes kept under `objects/`, garbage included, and `-1` removes the limit; the default is 10 GiB. The maximum blob size caps one admittable object; the default is 1 GiB, and it never exceeds the absolute 4 GiB decode cap. Both live in the meta and can be replaced with `SetLimits`. A commit that would exceed the quota is rejected whole with an error matching `ErrQuotaExceeded`: it publishes no object and appends no record.

- **Deletion and reclamation.** Versions are never deleted automatically. `Delete` is explicit: it tombstones the nodes and rewires the surviving successors onto the nearest surviving ancestor, counting the folded versions on that edge, so a tombstone never leaves the chain of living versions broken. A line head, a named point that the caller did not select, and a node that a surviving version still cites as its origin target are refused. Physical space returns only through `Sweep`, which removes the objects that no live version reaches; a file whose name does not follow the object naming grammar is left alone. A sweep that cannot take the reader gate reports `ErrBusy` and is retried later. `Usage` reports the bytes under `objects/`, the reachable bytes, the difference and the limit.

- **Reads.** `Manifest` lists the files of one version sorted by path, `Timeline` lists the versions of one line, and `History` lists the versions of one path along one line, reporting only the versions where the value changes. Every one of them reads the tree inside the project lock, so the bytes it reads stay stable for the duration of the query. `Diff` compares one path between two versions. A path that one version does not carry counts as empty content, so a version that adds or removes a path reads as a change. The text diff works per side up to `MaxDiffBytes` (4 MiB) and `MaxDiffLines` (200000). Binary content is reported as binary with the two sizes and no hunks, and content over the diff limits is reported as wholly replaced, with the line counts of the two sides and no hunks; such content is counted by a bounded pass instead of being materialized.

- **Supported environment.** Linux on a local persistent filesystem, with working `flock`, hard links, file sync and directory sync. On every other platform `Create` and `Open` return an error wrapping `ErrUnsupported`, and there is no in-process fallback.

- **Bounded inputs.** One stored object decodes up to 4 GiB, one log frame body is 1 MiB, the meta file is 64 KiB, and one description revision is 256 code points. Paths are relative, valid UTF-8, and free of empty, dot and double-dot segments. A deletion names a file; there is no recursive directory deletion in this part.

- **Placement.** The version store must never sit inside the captured scope. Keeping the repository outside the managed directory is the host's job, not the store's.

Error reference:

| Sentinel | Meaning |
| --- | --- |
| `ErrClosed` | the handle is closed; every later operation on it fails |
| `ErrNotInitialized` | the directory is not a version repository, or an interrupted `Create` left it unfinished |
| `ErrUnsupported` | the platform or the filesystem cannot provide what the store needs |
| `ErrUnsupportedFormat` | the stored format is newer than this build understands; such a store is never mutated |
| `ErrCorruptLog` | the log failed structural or semantic verification in a way that tail truncation cannot repair |
| `ErrCorruptObject` | a stored object failed its hash, header or length verification |
| `ErrObjectMissing` | a referenced object is absent; verification stops the writes instead of guessing |
| `ErrBlobTooLarge` | the content exceeds the single-object admission cap |
| `ErrRecordTooLarge` | the log frame would exceed the 1 MiB frame bound |
| `ErrInvalid` | the request or the state is invalid on its face |
| `ErrNotFound` | the referenced node, line or path does not exist |
| `ErrProtected` | the deletion would remove a protected version |
| `ErrLineAdvanced` | the commit expected one line head, and the line has advanced past it |
| `ErrLineNameTaken` | the line name is already in use |
| `ErrOperationMismatch` | the retried operation carries different content than the one already committed under that ID |
| `ErrBusy` | a lock or a gate could not be taken without blocking, and the caller asked not to block |
| `ErrDescriptionTooLong` | the description revision exceeds 256 code points |
| `ErrQuotaExceeded` | the commit would exceed the quota; every `*QuotaError` matches it |

Two typed errors carry the details behind those sentinels. `*QuotaError` reports the usage at check time, the bytes the rejected commit would have added, and the limit. `*DeleteRefusedError` lists every node one deletion refused, each with the reason, and the deletion it belongs to wrote nothing.

Not in this part: workspace capture, version switching, run recovery, thread binding, approvals, and the model-facing tools. Those layers are added to this package by later tasks, and the section above is updated when they land.
