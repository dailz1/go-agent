# fileversion/ (package `fileversion`)

## OVERVIEW
File-version storage core of the go-agent runtime, a satellite in the root module that imports only the standard library. It keeps every committed version of a managed directory tree: a content-addressed object store, a checksummed append-only log of committed operations, and the queries over the versions that log records describe. The binding contract is fileversion/README.md; the package doc is fileversion/doc.go. This part is the storage core only: workspace capture, version switching, run recovery and thread binding are upper layers that later tasks add to this same package, and the agent-facing tools live in fileversion/host.

## WHERE TO LOOK
| Task | Location | Notes |
|------|----------|-------|
| Repository lifecycle | store.go — `Create` :59, `Open` :147, `Close` :171 | `Create` writes meta last, so a directory without meta is not a repository; `Open` refuses a meta whose format is newer than this build |
| Meta and its limits | meta.go — `readMeta` :62, `parseMeta` :86, `writeMeta` :171, `checkPinned` :134 | canonical JSON; the meta pins the device and inode of both lock files, so a swapped lock is `ErrCorruptLog` |
| Limits | options.go — `WithQuota` :19, `WithMaxBlob` :25; limits.go — `SetLimits` :6; types.go — `Limits`, `defaultQuotaBytes`, `defaultMaxBlobBytes`, `maxDecodeBytes` | quota default 10 GiB, -1 unlimited; MaxBlob default 1 GiB; absolute decode cap 4 GiB; `Open` takes the limits from the meta |
| Project lock and reader gate | lock_linux.go — `lockPinned` :38, `flock` :71; project_access.go — `withProject` :8, `withReadIndex` :18, `underProject` :27 | every write runs under the project lock; the reader gate is a second file, taken exclusively by a sweep |
| Holders | holder_linux.go — `registerHolder` :13, `holderExited` :40 | one locked file per open handle; a free lock proves the process is gone |
| Objects | blob.go — `stageObject` :34, `createObjectTemp` :119; blob_read.go — `objectPath` :16, `openObjectAt` :35; blob_publish.go — `publishObject` :13, `repairObject` :60, `syncObjectShard` :87 | 22-byte `FVO1` header; hash over a kind prefix; flate when it helps; published by hard link |
| Trees | tree.go — `lookup` :37, `set` :60, `edit` :70; tree_codec.go — `treeSortKey` :30, `encodeTree` :54, `decodeTree` :98 | entries sorted by name, a directory compared as if its name ended with a slash; the empty tree is an object too |
| Log frames | frame.go — `encodeFrame` :29, `frameReader.read` :84; log_read.go — `scanLog` :15, `repairTail` :52; log_write.go — `appendFrame` :25 | `FVL1` frames with an inverted length and CRC32C; body capped at 1 MiB |
| Records and the fold | record.go, index.go — `fold` :51, `prepare` :91; index_graph.go — `planDelete` :156 | four kinds: node, line_name, describe, delete; the index is a projection, the log is the truth |
| Commit | node.go — `CommitNode` :26, `nodeStage` :107, `nodePublish` :200; commit.go — `planPublication` :26, `commitRecord` :58 | two lock phases: preconditions, then stage outside the lock, then publish under it |
| Takeover | takeover.go — `refreshTail` :14, `takeover` :35, `cleanTemps` :104, `resync` :121; takeover_repair.go — `convergeRepairs` :12 | repairs a torn tail, replays, verifies the live projection, cleans dead holders' temps |
| Tail stamp | stamp.go — `confirmTail` :23, `stampTail` :49, `tailCRC` :102 | the stamp is a hint; a miss means a full takeover, never a verdict |
| Reachability, quota, sweep | mark.go — `referenced` :10; usage.go — `Usage` :33, `admit` :48; sweep.go — `Sweep` :27, `sweepObjects` :63 | the mark runs before the first file is removed, so a needed object is never a candidate |
| Deletion | delete.go — `validateDelete` :81, `EstimateDelete` :221, `Delete` :261 | tombstones and reparents; a refusal writes nothing |
| Queries | node_query.go — `Lines` :19, `Node` :35, `Manifest` :50; timeline.go — `Timeline` :18, `History` :51; line.go — `RenameLine` :18; describe.go — `Describe` :25 | the tree reads happen inside the project lock |
| Diff | diff.go — `Diff` :85, `diffSideOf` :142, `readDiffSide` :171; diff_text.go — `MaxDiffBytes` :10, `MaxDiffLines` :14 | 4 MiB and 200000 lines per side; over the limits the file counts as wholly replaced |
| Errors | errors.go — the sentinels, `ErrQuotaExceeded`, `*QuotaError` | `errors.Is` for the class, `errors.As` for the detail |
| Confined staging area | stage.go — `Mode` :37, `Capability` :169, `ProducerSeal` :504, `OperationStop` :569, `Stager` :862; stage_linux_amd64.go — `Probe` :56, `Create` :403; uapi_linux_amd64.go — the frozen numbers :25 | the entries hang off a seat-scoped service, so none of them shares a name with `Create`; the producer seal and the whole-operation stop stay separate, and the frozen numbers are checked against the kernel's own table |
| Physical roots | root.go — `RootRegistry` :101; root_register.go — `RegisterRoot` :21; root_project.go — `RegisterControlProject` :17; root_linux.go — `resolveRootPath` :28, `pinnedLock.acquire` :168 | the registry is one canonical file with one lock; the marker file inside a root travels with a copy, so the device and inode numbers are the proof |
| Workspace and seats | workspace.go — `OpenWorkspace` :93, `acquireRegistry` :211, `acquireCopy` :243, `acquireProject` :286; seat.go — `Acquire` :63, `verifyRoot` :149 | the locks come in the order registry, copies by copy ID, project; a handle that holds an inner lock is refused an outer one instead of waiting for it; a seat belongs to the copy's registered root |

## CONVENTIONS (differs from parent)
- Two locks, two jobs: the project lock (`lock`) serializes writes, the reader gate (`readers.lock`) keeps a sweep away from live readers. A sweep that cannot take the gate gives up with `ErrBusy` instead of waiting.
- Everything that changes the repository runs under `withProject`; reads that touch the tree run under it too, so the bytes they read stay stable. `withReadIndex` is for the queries that only need the projection.
- Two phases for a commit: the preconditions are read under a short hold, the sources are read and the objects are staged outside the lock, and the preconditions are checked again under the second hold. Admission against the quota happens after the recheck and before the first object is published.
- Retry is by operation ID, not by content comparison: the receipt table holds the canonical intent and result bytes, and a hit answers the call before any source is read.
- Objects are published by hard link from `objects/tmp/`, and the shard directories are synced before the record is appended. The log frame is synced before the index changes.
- The log is the only source of truth. Any in-memory structure is a projection that `fold` rebuilds from the records alone, and `fold` must keep working after the objects of deleted versions have been reclaimed.
- One lock-held transaction per write: `Delete`, `RenameLine` and `Describe` append one record and publish no object.
- Deletion is logical. The bytes come back only through an explicit `Sweep`.

## ANTI-PATTERNS (THIS PACKAGE)
- Never publish an object, repair an object, or append to the log outside the project lock. Outside the lock a handle may only write its own temporary files under `objects/tmp/`, named with its holder token, and remove them itself.
- Never publish an object with `Rename`. Publication is a hard link from the staged file into `objects/<2 hex>/<62 hex>`, followed by the shard sync. `Rename` appears only in the repair path and in the meta write, where it publishes a replacement over a name that is already complete.
- Never trust a tail because a length matches. A frame is complete only when the magic, the inverted length and the CRC32C all agree; a partial frame is torn and gets truncated, and a complete frame with a bad checksum refuses the whole log. The stamp is a hint whose miss costs a takeover, not a proof.
- Never leave a tombstone in the chain of living versions. A deletion rewires the surviving successors onto the nearest surviving ancestor and counts the folded versions on that edge, so a tombstone never breaks the parent chain and never leaves a surviving version pointing at a deleted one.
- Never trust an in-memory counter as the durability state. The byte table, the total and the live figure are caches; the log and the objects on disk are the truth, and a sweep rebuilds the table from the disk.
- Never widen a query into an unbounded read. A blob over the diff limits is counted by a bounded pass and reported as wholly replaced, and the decode cap of 4 GiB holds even when the configured maximum blob is larger.
- Never let the store grow without a bound: the quota counts the garbage under `objects/`, and a commit that would cross it is rejected whole rather than trimmed.

## NOTES
- The `fsys` seam is how the power-loss model works: the tests install a replacement filesystem through `withFS`, and the model records the volatile and the durable bytes of every inode. The durable data (the objects, the log and the meta) reaches the disk only through that seam, so a new disk operation for them belongs in `fsys.go`, `fsys_linux.go` and `fsys_other.go` and nowhere else. The lock and the holder files are the exception: they open their descriptors with `syscall` because `flock` needs the descriptor itself, and they are not part of the durable data.
- The crash matrix covers the write paths (commit, rename, describe, delete, sweep) and the reopen path, and `crash_invariants_test.go` holds the six properties every reopened repository must have whatever the cut did to it. A change to a write path needs a new case, and a change to the recovery path needs a new mutation.
- Every lock acquisition opens its own descriptor and flocks it, so two handles and two goroutines on one repository serialize on the project lock rather than on Go memory. `projectMu` then orders the memory that follows the lock.
- The later upper layers add files to this package and to `fileversion/host`. They must not move the storage contract: the log stays the truth, the objects stay content-addressed, and the writes stay one transaction under the project lock.
- The physical identity of a root is its device and inode number. A copied marker file, a path string and a thread owner in this process are never a substitute for it, and a root whose identity cannot be established is refused instead of guessed.
- The locks come in a fixed order: the root registry lock, the copy locks in sorted copy order, the project lock. A handle that holds an inner lock is refused an outer one; it never waits for it. The copy locks of one handle also come in ascending copy ID order.
- A seat belongs to the physical root the copy is registered to. A handle that sits on another root never gets that seat, and a physical copy has one unsettled write run per repository, not per handle.
