# fileversion

`github.com/dailz1/go-agent/fileversion` is a satellite package in the root module, and it imports only the standard library. It is the version store of the go-agent runtime: it keeps every committed version of a managed directory tree, so that a later workspace layer can go back to any earlier version, branch from it, and never let a write without a recorded previous image clobber a user's unversioned edits.

The first part of this file is the storage core: the object store, the log, the nodes, the lines and their queries. The later sections document the upper layers of the same package: the workspace and its transactions, switching, the notification outbox, the program adapter contract, recovery, the confined staging area and deployment. Agent integration, approvals and the model-facing tools live in `fileversion/host` and are documented in [fileversion/host/README.md](host/README.md). The kernel never imports this package, and this package never imports the kernel or another satellite. This file is the binding contract of the package; the storage-core section is the contract of the core alone.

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

## The upper layers

The sections below document the layers above the storage core. They live in this package and are reached through `OpenWorkspace`; the agent-facing half that drives them — the session, the managed run, the approvals and the model-facing tools — is `fileversion/host`.

### Workspace, seats and transactions

- **Workspace and startup.** `OpenWorkspace` opens one physical session over a managed directory. `RegisterRoot` registers the physical root in the central registry (`RootRegistry`, one canonical file with one lock); a root is identified by the device and inode numbers of its directory and by the content of the marker file inside it, never by a path string, and a copied marker file, a path string or a thread owner in this process is never a substitute. `StartSession` is the ordered startup: `OpenWorkspace` verifies the root and opens the repository first — the storage core refreshes its tail there and takes over when the tail is not confirmed — then `startup` takes the root registry lock and registers the root under it, the copy locks in sorted copy order and the project lock, occupies the root and refreshes the ledger; `StartSession` repeats the locks, occupies the root and reads the ledger. While the ledger holds pending work or an open obligation, `StartSession` refuses with `ErrRecoveryRequired`; `ReadLedger` reports the pending work. The startup runs no recovery step: the steps are advanced by `Recover`, an explicit call described under Recovery. The session store's process ownership is the host's to hold (`host.OwnStore`); the host builds the agent whether or not the ledger is pending and keeps every execution entry closed until `Recover` cleared what blocks.

- **Seats.** `Acquire` takes the seat of a physical copy: the claim of one copy by one run. A handle that holds an inner lock is refused an outer one instead of waiting for it, and a physical copy has at most one live write run per repository, not per handle: a second run of this process is refused at once by the process-local claim, while another process waits on the copy lock until it acquires it or its context ends. The claim is a live exclusion, not a durable invariant — an obligation a crashed run left open is no recovery step (`Recover` skips `obligation_open`); once nothing else blocks, the next admitted run adopts that duty and finishes it (`adoptDuty`). `Release` gives the seat back; the finishing work of a run does it only after its frame is durable.

- **The write service.** Every change of the managed tree goes through one service: `ReadForUpdate`, `Create`, `Replace`, `Delete` and `EnsureParent`. One order holds for all of them — the ordinary tools, the staged imports, the restore of a switch, the rollback of a file and the in-place save of a program. The intent and the candidate become durable first under the project lock; the live bytes are compared with the committed old state at the mutation point; the installation is verified through the descriptor it used; the receipt is the last thing that becomes durable. A write that carries no grant of its own is refused (`ErrApprovalRequired`), so an approval that says true changes no file by itself.

- **What the write service guarantees, and what it does not.** A managed write never overwrites content that is not yet in the store: when the comparison finds the live bytes differ from the committed previous image, the write is refused with `ErrWriteConflict`, the site is left exactly as it is, and that content enters the store only when it is captured again. The window between the comparison and the installation is protected only when every writer is bound by the same lock or the backend supports an atomic conditional replace. This package promises nothing about that window otherwise, and a host that runs writers outside the lock must not read the first sentence as covering them.

- **The capture lane.** `Prepare` admits one tool call and makes its record a pending work that only a `Post` or the sealing of the finishing work may settle; the host's Pre checks the policy, the bounds and the approval first, and `Prepare` itself runs the refusals that need the ledger and the tree — the targets against the approved rows, the capture limits, the read of the targets against the committed base. `Post` closes an admitted call: it seals the writer admission, obtains the stop proof first, and only then reads the live state of the targets; it never returns a refusal — a stop that is not confirmed, a capture that fails and an apply that fails are hard errors that leave the pending work where it is. `ReadTargets` reads the approved targets of a known-target call and compares them with the committed base. A call whose write set is not named needs a confined staging area: the version layer's `ImportStaged` takes a stage the caller supplies, runs the work there, proves the stop, validates the sealed plan and the seal, preflights the rows, imports them through the write service row by row, and forms the whole-operation stop proof after the import — the proof is the receipt of the import, not its precondition. The managed host of this build never calls it: its direct lane refuses an unknown write set and it supplies no stage.

- **The run lane.** `BeginRun` opens the duty of a managed run: the obligation record holds the provisional setup, the admission baseline, the input, the current owner and the expected completion identity, and it allocates the host run number. `RecordExecution` records the establishment or the exit of one invocation; the establishment needs one of three witnesses (the direct request of a round, the exit credential of the kernel or a confirmed durable start); a run whose setup never established closes without the establishment and exit records. `ClaimObligation` takes a duty over on the same physical seat: the claim raises the epoch and retargets the completion authority, so a stale completion by the old holder — a savepoint, a redirect completion or a plain closing — releases nothing: every closing compares the owner of the duty. `CloseObligation` closes a duty without a savepoint — `setupNotEstablished` or `cancelledReadOnlyResume` for a run that never established, `switched` only for an established, exited run whose switch commit already moved the copy — and installs no node. The savepoint is the frame that closes a duty with a save: it carries the round-start node the opening scan committed — a new node only when that scan found changes, otherwise the base node — and the round-end node, advances the ordinary binding, clears exactly the dirty versions that match and closes the duty, all in one frame under the project lock; a retry of a matched savepoint returns the original receipt and clears no newer dirty version.

- **Scans.** `FullScan` reads the managed root of a copy and reports what it saw; `CommitScan` publishes the result. A scan makes at most three complete attempts and all of them share one deadline computed before the first attempt; an attempt whose tree moves under it — a file replaced, changed or added while it was read — is thrown away whole and retried, and an error that is not such an instability ends the scan. The scan runs beside the kernel call of a round, so the first model request never waits for it. A `Scope` is frozen per operation, persisted as an immutable blob and never widened mid-operation.

- **The ledger.** `ReadLedger` returns the folded state of the project ledger — the registered copies, the thread expectations, the open obligations, the open start conflicts and the operations that still hold references. It is a projection rebuilt from the records alone, like the index of the storage core.

### Switching, branches, rollback and relocation

- **A switch in three lanes.** `PlanSwitch` runs under the seat of the copy the caller already holds (`Seat.PlanSwitch` checks the seat is live), checks the facts of the switch under the project lock and commits the request record there; the request is the durable key of the operation, so a retry finds it before a scan ever allocates a node. The source is then saved under the bounded window of the capture contract and its boundary save is committed; a save that failed leaves no restore write behind. The plan writes nothing into the managed tree. `ApplySwitch` checks the approval first — the consent and the grant have to name the exact plan and the exact source the plan holds — verifies the target, checks every row of the plan before the first live write, reserves the bytes, the inodes and the recovery space, and materializes the rows through the write service. A row that meets a third state on the site stops the completion: the earlier writes stay real, the binding stays where it is and the pending plan holds the recovery. `CommitSwitch` is the one frame that lands everything the switch changes about the copy: the effect on the lines, the result node, the binding, the expectation of the thread that asked, the generation, the duty, the credentials of the old generation, the completed conflict decision, the load evidence and, for a switch the owner drove through the interface, the notice. A head route needs the selected node to still be the head of its line; a history route binds that fixed node and moves no line; a new-line route installs the reserved line at the selected node; a source route advances the source line to the private candidate. A head that moved refuses the commit and leaves the plan and both of its ends where they are. A deliberate whole restore grows the generation exactly once, even when no file changed; a target the copy already shows is adopted through the ordinary bind with no materialization and no growth, unless a durable preparation exists — then the commit goes through it and grows the generation. Only the commit of an owner-driven switch queues a notice; a model switch renders the same facts for its tool result and stores nothing.

- **Single-file rollback.** `RollbackFile` puts one path of an older version back into the working tree as it stands. The working tree is saved first as the source, exactly as a switch saves it, so the hand edits of every other file are kept; the result is a child of that source whose tree changes exactly the one path, an absence included, and whose first description names the donor and the path. The rollback runs the switch lanes, and a retry after a cut continues from the log: the rows whose receipt is durable are not written again, the source is never scanned again and the pinned candidate is never derived again. A line that moved before the request refuses the rollback before anything is recorded; a line that moves after the writes makes the rollback the loser of the race — its candidate is preserved as the backup branch on the reserved spare line, and the receipt still names the result node.

- **A directory branch in two phases.** `PlanBranch` runs under the existing source seat: it saves the source the way a switch does, pins the exact target, seals the plan from the empty destination to that target and registers the intent, which records the copy code, the line name, the thread key and the target place — the line name is reserved against the ledger, not against a peer: `RenameLine` refuses a name another line holds and does not consult branch intents. It takes no root registry lock and creates nothing at the destination, so the source invocation finishes without asking for the registry; the new independent line is opened inside the completion, as the first node of its own commit, and an explicit cut follows it before the completion record: a cancelled branch leaves no line behind, and a completion interrupted at that cut leaves a line whose copy is not public; a retry finds that line installed as its own and completes through the idempotent line commit, unless the line was renamed away since (`ErrInvalid`) or another line took the name meanwhile (`ErrLineNameTaken`). `HandoffBranch` runs after the run, its workers and its writers exited and the source cleanup completed: it marks the intent ready for the second phase and releases the source seat when the request supplies one; the managed run releases its own seat after the handoff. `MaterializeBranch` is the second phase: it takes the registry lock, the source and the new copy locks in ascending copy order and the project lock per record, creates and confirms every missing container before anything goes into it, materializes the pinned node through the write service, inventories the destination and publishes the new copy with its thread binding in one completion record. `CancelBranch` withdraws the intent before the preparation; after the preparation an ordinary cancellation reports that the materialization started, and a successor that holds every lock of the second phase may still cancel once it proves that no component was created. Nothing is ever deleted on the way.

- **Relocation.** `Relocate` keeps the registration of a directory that was renamed or migrated, or registers a copied directory as an independent copy.

- **Start conflicts.** When the opening scan of a run finds that the head of its line moved, the run records a head conflict, the ordinary admission of the duty closes, the original node and the observed head stay pinned, and nothing executes until the owner decides. `ResolveStartConflict` records the decision under the seat and the project lock before anything executes: only the holder of the duty decides, the caller restates what it saw, a repeated decision ID is a status query, a changed selection is a new decision that names the one it replaces, and a request whose expected state no longer holds authorizes nothing. `HandoffStartConflict` carries a recorded decision into its lane once the original run and its writers exited: the switch for an adoption or a return, the directory branch for a new directory. The entry writes no managed file, delivers no queue and admits no prompt.

- **Binding transfer.** `TransferBinding` moves the binding of a copy — the line it shows, the root it belongs to and the expectation of the thread that drives it — in one frame together with every effect of the move, so a reader never sees half of it. The generation grows exactly once for a line switch, a root switch and a migration; adopting the generation the copy is already at updates the expectation without growing it.

### The notification outbox

A notice is queued inside the binding frame that caused it and never on its own: the pending queue of a copy is the set of notices whose frames are in the log and whose acknowledgement is not, ordered by generation, with at most one notice per generation. `Notifications` lists that durable pending state. The listing states what the log holds and never that the model received anything; consumption into the history of the thread is a fact of the session store, which the host confirms and reports.

`DeliverNext` is one step under the project lock: it selects the head of the queue of the copy, checks the freeze and the opening conflict of the thread the notice names, runs the delivery callback with the destination, the idempotency key and the exact bytes the frame stored, and appends and syncs the acknowledgement or the pause before it returns. The callback runs under the project lock and must not reenter this package. A pause records its reason — the admission budget refused the notice (`ErrNotificationBudgetRefused`), the enqueue ended without a verdict (`ErrNotificationEnqueueUncertain`), or the confirmation of the queue record failed (any other error) — changes no roots and never clears; the paused head itself blocks the queue until an explicit retry. An acknowledgement requires the original notice, the identifier the enqueue returned and a queue record that was confirmed durable, and removes only that head and its pause.

The fact line of a switch is rendered by `RenderSwitchNotice` from the facts of its notice. Template version 1 is `历史操作 {n}：副本 {d} 在代数 {g} 从线 {A} 切到 {B}，目标节点 {v}，变更 {k} 项。`: `n` is the lookup code of the operation (`NoticeCode`, 64 lowercase hexadecimal characters of SHA-256 over the length-prefixed project and operation identifiers), `d`, `g`, `A`, `B` and `v` are six digits of the short alphabet and `k` is the decimal count of the changed items. A value that does not fit is refused, and the rendered line is capped at 187 UTF-8 bytes. The tool result of a model switch uses the same renderer.

The environment line of a round (`EncodeShortEnvironment`) is four six-character codes separated by slashes, 27 bytes in total: the copy, the generation, the line and the node. Every segment carries a checksum of its kind and its value, a value that does not fit fails the request (`ErrShortIDExhausted`), and the line is never wrapped and never truncated. It carries no name, no path and no notice text, and it never enters the history of the thread.

### Resident programs: the adapter contract

`ProgramAdapter` is the contract of one resident modeling program, and it has exactly three methods: `Status` reports the live state of an instance or of one attempt and changes nothing, `Save` exports or replaces the resident state under a credential, and `Load` opens the target of a credential in the program. A cooperating adapter redeems the credential at the actual launch and serializes the mutations of the resident state, the delayed commands included; an adapter that edits or saves the resident state on its own cannot be used by the managed path unless it joins the same dirty-version and writer protocol. A successful call and a reported hash are no proof that the bytes reached the disk: the managed path reads the exported bytes back and rebuilds the tree before it believes a save.

The lanes that drive an adapter all hang off the seat. `StartProgram` redeems the credential of one attempt at the launch gate; the redemption is atomic; a consumed credential presented with the start receipt of the same intent is answered with that intent's saved credential and `Started == false` and starts nothing — the caller must read `Started`; a consumed credential without that receipt is refused without touching the ledger; retirement keeps the consumed entry, so a retired attempt never starts again. `MarkDirty` persists the next dirty version before an operation may modify the resident state; the counter never moves back, and a retry of a bump returns the version the first bump committed. `SaveProgram` commits the intent before the adapter sees the credential, redeems the credential once before any side effect, and commits the verified save only after the bytes were read back and checked; the dirty versions are cleared by the paired commit and by nothing else. `LoadProgram` commits the intent before the program is asked anything, lets the live status decide whether the load runs at all (`CheckProgramStatus` refuses a state outside the six the contract defines, another instance, project or operation, and a dirty version that moved), checks the receipt against the locally read target bytes, and hands the evidence to the committer — this side never commits the binding. `RetireProgram` retires an attempt: an unused credential by comparison under the lock that issued it, a redeemed attempt only with a sealed and drained proof. `LostResident` records the loss of a program: the versions it carried are marked abandoned and stay unsaved, the resident slot is left unloaded and no new paired project is advertised. `CheckProgramCredential` compares the fields of a credential with what the caller expects; an identity number is not a bearer secret, and the check does not authenticate the holder.

### Recovery

**Startup.** The host holds the session store's process ownership first (`OwnStore` before `host.Open`); the workspace then opens the repository — the storage core refreshes its tail and takes over there when the tail is not confirmed — and takes the root registry lock, registers the root under it, the copy locks in sorted copy order and the project lock, verifies and occupies the root and refreshes the ledger. A path lookup made before a seat exists is a hint alone.

**Survey, then advance.** `SurveyRecovery` classifies every pending holder into a step, names the steps each one waits for and orders the steps by those prerequisites, never by the sequence of the records. It reads the folded ledger alone, so the site is not read and a caller never triggers a recovery by inspecting one. `Recover` runs the ordered startup, advances the steps the file side settles on its own — each through the lane that owns it and outside the startup locks — and surveys again. A step is `advance` when the lane settles it, `decision` when it needs an explicit decision, `hold` when a retained hold keeps it open, and `pending` when it waits on another step. `RecoveryReport.Blocking` says whether ordinary work may start: it is true while the report holds any step at all, on any copy or thread of the project.

**What recovery never does.** Nothing here replays a tool. An observation of the site establishes the current state of a path and never its author: a third state — a path whose live bytes match neither the old state the plan expected nor the new state it wanted — is published under the operation's name and the site is left as it is. A receipt of an earlier write is never taken as proof of the bytes on the disk now, and a copied marker, a new owner, a missing PID or an expired deadline is not a stop proof.

**The decisions that need the owner.** Every decision the survey reports carries an identifier derived from its kind, its operation and the state it restates (`decisionID`): the same expected state yields the same identifier and a changed state another one. Recording one is per entry: `RecordRestoreDirection` and `ReleaseRetained` require the caller's decision identifier and answer a retry of the same identifier with the recorded reference before anything else is compared, as long as the retry asks for the recorded direction of the recorded preparation — the same identifier for another direction is `ErrDirectionStale`; `RecordRestoreDirection` compares the site against `ExpectedObservation` only when the request carries it (`ErrDirectionStale` on a difference), and `ObserveRestore` takes no decision identifier at all. The kinds are:

- a direction for a mixed in-place tree of a preparation — forward or reverse — recorded by `RecordRestoreDirection` before any write of the recovery runs (`ErrDirectionUnknown` names no pending preparation, `ErrSiteMixed` means the site holds a third state the direction does not cover, `ErrDirectionSpent` means the direction already met an obstruction and a fresh one is required after the owner removed it, `ErrDirectionStale` means the direction was recorded against another site);
- an observation of the site of a preparation — `ObserveRestore` classifies every row of the sealed plan against the live site and records one observation per row, and a third state over the salvage bound stays where it is and is reported as unsupported;
- the release of a retained hold — a detached source save or a salvaged third state — by `ReleaseRetained`, refused with `ErrRetainedRequired` while unresolved work still needs it;
- a redirect decision, described below.

The report strings name what the owner has to do:

| Report | Meaning |
| --- | --- |
| `需新的显式恢复决定` | a new explicit recovery decision is needed; nothing fills the gap by itself |
| `结算尚未确认落盘` | the settlement is not yet confirmed durable; the redirect stays frozen |
| `通知入队未确认落盘` | the queue record of a notice is not confirmed durable |
| `待决的程序加载` | a program load is pending |
| `丢失的驻留版本` | a resident version was lost and stays unsaved |
| `第三态` | a path holds a third state; the direction or the observation is needed |
| `写者尚未证明停止` | the writers of a run are not proven stopped; the seat stays retained |
| `候选结果保留，等待显式决定` | the candidate result is kept; an explicit decision decides about it |
| `待续的目录分线` | a directory branch awaits its second phase |
| `待续的搬迁` | a relocation is incomplete |
| `已记录的隔离决定生效，等待新的显式决定` | a recorded quarantine is in effect; a new explicit decision is needed |

**The four stages of a cancel-and-redirect.** A redirect freezes a thread, joins its invocation, settles with the original kernel token, confirms the exact session record, finishes the files and unfreezes. The lane has four stages; the first three are frozen, meaning no delivery, no configuration write and no new run reaches the thread, and the deletion and the recreation of the thread are refused.

| Stage | What holds | After a restart |
| --- | --- | --- |
| frozen, waiting for the exit of the invocation (record stage `W`) | `FreezeRedirect` wrote one frame: the thread, the owner, the source copy and generation, the open duty; the seat stays with the run | The thread stays frozen. The exact original token is used only if it is already durable in the record of this invocation's exit; otherwise positive evidence is needed — a natural end (the kernel's own terminal record of this invocation, confirmed before the project confirmation) or a never-established invocation (proved from the sealed launch domain and the admission baseline). A terminal text, another run's Done, a missing callback or an empty history prove nothing: the redirect stays frozen and reports that a new explicit recovery decision is needed. |
| holding the original token, waiting for the settlement (record stage `P`) | `RecordRedirectToken` moved it here; the token preserves the kernel values of the invocation exactly | A successor with no live holder adopts the duty from the ledger as a cold run, reproves the recorded facts under the lock and retries the exact stored tuple; a confirmation that names another record than the one it relies on is refused, and an unconfirmed settlement leaves the stage frozen and reports `结算尚未确认落盘`. A settlement the stored tuple no longer settles — a revision conflict at the kernel, or a settlement the lane reports as needing a decision (`ErrRedirectNeedsDecision`) — comes back from `Recover` as the `redirect.settle` decision with the state it restates; a competing redirect request is refused outright (`ErrRedirectConflict`). |
| settled, waiting for the save of the files (record stage `S`) | `ConfirmRedirect` moved it here; the origin is one of original cancel, decision cancel, natural end, never established or read-only cancel | The old invocation is never settled or run again. `Recover` does not finish this stage: its walk stops at S and the survey reports `redirect.finish` as a decision the owner makes, and which lane then finishes the files is that decision's to name; an old worker cannot finish under a successor's epoch. While the stage lasts the freeze admits exactly one kind of work: the conflict-naming lane of the frozen duty — a switch or a new-directory branch whose request names the recorded start conflict of that duty, its recorded decision and its holder — and only when the confirmation of the redirect carries its proof (a terminal, a no-start proof or an exit). That lane plans, applies and commits under the freeze, and a new-directory choice also finishes the source and hands over; the thread stays frozen throughout, and a lane that names no conflict, a lane of another duty and a new run stay closed. The freeze lifts only in the frame that closes the duty, whichever lane writes it: the `obligation_finish` frame carries the completion, and the `dir_complete` frame that finishes a frozen duty names the confirmation and completes the redirect in the same frame. |
| complete (record stage `D`) | the completion is an effect of the frame that closes the duty; there is no separate unfreeze write | The existing completion stands: no second save and no settlement, and a finished redirect does not adopt another thread's generation. |

The token and decision records are accepted only from the first two stages. **A new explicit decision** is its own record: after the owner inspected the exact still-incomplete original run and its revision, `RecordRedirectDecision` persists a fresh decision identifier and the exact tuple before the settlement, under the project lock the immutable start and the current tuple are verified again, and a target that now belongs to a successor is refused. A decision may also leave the old thread quarantined; it cannot waive the session evidence and declare the old redirect successful.

### Deployment

**Platform.** Linux on a local persistent filesystem, with working `flock`, hard links, file sync and directory sync. The confined staging area needs linux/amd64 as well: user, mount, PID, network, IPC and UTS namespaces, `pivot_root`, seccomp and pidfds. On every other platform the stage entries refuse, and the probe is the one entry that answers instead of failing: its answer is `Neither` with the platform reason, because no confinement being available is a result and not a malfunction. There is no in-process fallback anywhere in the package.

**The writable stage needs a slot the host prepares.** A memory disk is not a slot: when the last reference to a tmpfs goes away the output goes with it. The writable copy of the workspace lives on `Config.StageSlot`, a persistent filesystem of its own — or a dedicated directory on a bounded filesystem that nobody else shares — with a total size of at most 1 GiB, at most 16384 inodes in total (`stageEntriesCap`, so the filesystem itself must be created that small) and, when a service identity is configured, that identity as its owner; outside the workspace and the repository. What is verified is never the free space: the slot must be persistent, bounded and identified by its device, mount source, volume id and the device and inode of the slot directory, and the identity is read again before every use. An ordinary directory on a shared filesystem is refused (`NoBoundedSlot` when the host names none).

**The rest of the machine configuration.** `Config.Executable` is the host binary the sandbox re-executes: an absolute path to a file no one but the service identity and root may write. `ServiceUID` and `ServiceGID` are the unprivileged identity the sandbox runs as, and an unprivileged launcher can only map its own. `VisiblePaths` are the paths the sandbox shows, and every one of them must be unreachable for writing through the identity's supplementary groups: the probe checks reachability item by item, so a login user that happens to sit in `wheel`, `libvirt` or `docker` is judged by what those groups can write, not by membership alone, and a path that does not exist yet is skipped. `ControlDir` holds the durable records of a confined operation (the arming, the receipt of the wait and the seal). `Runtime` is the manifest of approved files a command may run against; the synthetic root carries no host filesystem, so a command that is not in the manifest cannot run at all. `ProbeCommand` is the program the probe measures the confinement with, and it has to be in the manifest. `Workspace` is the repository the pre-image and the candidate objects come from and go to.

**Optional hardening: run the host as a dedicated identity.** The probe judges by reachability, so the groups of the identity matter only where they grant write access to a visible path — and the primary group counts too (`heldGroups`), so an account removes that question only when neither its primary nor its supplementary groups can write a visible path. It is an option of the deployment, not a requirement of the package.

**The capability probe and its reason codes.** `NewStager` returns the staging service of one scope; `Probe` reports the strongest mode — `ReadOnly` or `Neither` in this build; a writable request is always answered `Neither` — that this executable, service identity, target and requested tool can reach on this machine, with `StopMethod` and the `Reason`s that kept it from a stronger mode (several per mode: the writable profile reports the proofs this build does not measure and `WritableNotEstablished`). `StageBacking`, `ProfileDigest` and the system call number of a `Reason` are declared and left at their zero values by this build's probe. The probe runs on every admission and keeps nothing: a cached pass grants no authority. `Requirements` names the tool, the target, and whether it needs a writable stage, network access or a writer outside this process. A writable request is never answered with a read-only mode: it is refused with the reason that says why. Network access is refused, because the confined profile has no network; a remote writer is refused, because its writes cannot be attributed to the staging area.

The probe runs in steps. Step 1 checks the machine and the request: the identity and the reachability of the visible paths, the trusted executable, the registered root, the path conflicts, the crash-handler policy and the requested network and remote behaviour. Step 2 measures the confinement itself with a real run of the real launcher — the re-exec, the identity mappings, the private mounts, the pivot, the descriptor closure and the credential drop, with canaries outside the managed root — and a machine that cannot confine offers `Neither`; a launch that fails is reported as `IsolationUnproven` with its errno. Step 3 checks the slot and the observer; its reasons are then extended with the three proofs this build does not measure. The reason codes:

| Code | The path it refuses |
| --- | --- |
| `Aborted` | the probe's context ended before an answer |
| `UnsupportedPlatform` | a platform without the confined staging area |
| `UnsupportedPrincipal` | an identity the confinement cannot use |
| `UnsafeGroups` | a visible path the identity's own groups can write |
| `UntrustedExecutable` | an executable the sandbox may not re-exec |
| `RootUnverified` | a registered root that is missing, not a directory or not canonical |
| `PathConflict` | a path that collides with a reserved runtime path or reaches into the live tree |
| `CoreDumpUnverified` | a crash handler whose behaviour cannot be verified from this machine |
| `CoreDumpWriteChannel` | a crash handler that can write outside the staging area |
| `NetworkRequired` | a tool that needs network access |
| `RemoteWriterUnproven` | a tool whose writes come from outside this process |
| `WritableNotEstablished` | the writable profile, which this build does not establish |
| `NoBoundedSlot` | the writable stage, because the machine has no bounded persistent slot |
| `ObserverUnavailable` | the logical byte cap, because the syscall observer cannot be established |
| `IsolationUnproven` | every mode, because the confinement itself could not be measured |
| `UserNSDenied`, `IDMapDenied`, `MountDenied`, `PivotDenied`, `ProfileDenied` | declared for a refused step of the measurement; this build's probe emits none of them and reports a failed measurement as `IsolationUnproven` |
| `StopUnprovable` | the stage, because the writers of a run cannot be proven stopped |
| `UncontrolledLiveWriter` | the stage, because a writer is outside the reach of the exclusion |
| `RepositorySyncUnverified` | the stage, because the repository's durable state could not be verified |

Every `Reason` carries the step it came from, a one-sentence detail and the errno when one survived to it (zero otherwise), because `EPERM` alone cannot tell seccomp, a missing permission and AppArmor apart. When the probe answers less than a request needs, `Stager.Create` for that mode returns a `*ConfinementError` carrying the reasons on linux/amd64 and `ErrUnsupported` elsewhere; the request is refused, never run unconfined and never answered with a weaker mode without saying so.

**The stop proof.** The proof that the writers of a confined run stopped is the terminal reap of the exact init process of the command's PID namespace: the kernel kills every process of a PID namespace when its init is reaped, so a reaped init leaves no writer inside it, and a process cannot climb out of its namespace. A signal is not a reap — the proof is the wait, never the send — and a timeout is not a proof either. There are two `ProveStopped` paths: the one on the live `StageRun` waits for the reap up to the independent deadline (10 seconds, `stopProofDeadline`), and its waiter keeps running past `ErrStopPending`; the one on a `Stage` reads the arming and the receipt and returns `ErrStopPending` at once when either is missing, starting no waiter. Recovery uses the second, and only when the caller supplies a stage (`RecoveryOptions.Stage`). Either way the logical seat is retained, and nothing may be extracted, cleaned up or started again. The population of an exclusive cgroup is an addition to the proof and never a replacement for it.

**A successor after a crash.** A successor may act only on facts it established itself; an invisible process entry, a missing cgroup and a changed directory name are no facts at all. Three evidences stay apart: the stop is proven when the operation's stop disposition is joined, the clean result is recorded when the operation-bound result of the stage is clean, and the importable seal is written only once the slot's content and its directory chain are synced. An automatic import needs all three (`AutoImportAllowed`); a missing fact keeps the candidate for an explicit decision (`ErrRecoveryDecisionRequired`). In this build `Reopen` attaches to nothing: on linux/amd64 it validates the operation and the scope and then returns `ErrUnsupported`, and it never launches anything. The recovery lane imports a staged candidate only when the caller supplies a stage resolver (`RecoveryOptions.Stage`) and the extracted plan matches the sealed plan; without one `Recover` keeps the candidate and reports the `takeover.import` decision, and the host's `Recover` supplies no resolver.

**Placement.** The repository must never sit inside the captured scope, and the slot, the control directory and the temporary area must sit outside both. Keeping them there is the host's job, not the package's.

### Limits

One table, so the slot, the profile, the observer and the extraction cannot disagree about the numbers:

| Quantity | Value | Where |
| --- | --- | --- |
| Quota of the bytes under `objects/` | 10 GiB by default, configurable, `-1` removes it | `defaultQuotaBytes`, `SetLimits` |
| One admittable object | 1 GiB by default, configurable | `defaultMaxBlobBytes` |
| Decoding one stored object | 4 GiB absolute, never raised by the admission limit | `maxDecodeBytes` |
| Writable slot: allocated bytes | 1 GiB | `stageAllocatedCap` |
| Writable slot: logical bytes | 2 GiB | `stageLogicalCap` |
| Writable slot: entries of the stage tree | 16384 | `stageEntriesCap` |
| Writable slot: one ordinary file | 64 MiB | `stageFileCap` |
| Writable slot: depth of the stage tree | 64 | `stageDepthCap` |
| Writable slot: length of a relative path | 4095 bytes | `stagePathCap` |
| Synthetic root of the sandbox | 32 MiB, 2048 inodes | `stageRootSize` |
| Temporary area of the sandbox | 8 MiB, 128 inodes | `stageTempSize` |
| Output of a confined command | 1 MiB, standard output and standard error counted together; over it the run is terminated with `ErrStageOutputOverflow` | `stageOutputCap` |
| Standard input of a confined command | 1 MiB | `stageInputCap` |
| One scan | 120 seconds by default; at most three complete attempts sharing one deadline | `scanDefaultTimeout`, `scanMaxAttempts` |
| Wait for the stop proof | 10 seconds; on expiry the seat and the pending state are retained | `stopProofDeadline` |
| One log frame body | 1 MiB | `maxFrameBody` |
| One plan part | 256 KiB | `maxPlanPartBytes` |
| Environment line | four segments of six characters, 27 bytes in total; overflow fails the request | `EncodeShortEnvironment` |
| Notice template | 187 UTF-8 bytes at most | `maxSwitchNoticeBytes` |
| Line name | 200 bytes at most | `index_graph.go` |
| Description text | 256 code points at most | `maxDescriptionCodePoints` |
| Text diff, per side | 4 MiB and 200000 lines | `MaxDiffBytes`, `MaxDiffLines` |
| One version read through the query tools | 1 MiB at most, 64 KiB by default | `MaxQueryReadBytes`, `defaultQueryReadBytes` |
| Meta file | 64 KiB | `maxMetaBytes` |
| Root registry file | 8 MiB | `maxRegistryBytes` |
| Operation identifier | 128 bytes | `maxOperationIDLen` |
| A list a record checks with `boundedList` | 64 entries; a longer list belongs in a content object | `maxTerminalList` |

The dimensions are independent: the entry count and the file size each govern their own dimension, neither stands in for the other, and neither stands in for the logical total.

### How this package talks about facts

- A notice is **queued durably** once its queue record is confirmed durable, and it **entered the history** of the thread only when the session store holds an `input_consumed` record that names that queue record; the host reports the two facts apart (`DeliveredNotice`). Neither says that the model read it: consumption precedes the request of a model, and no report says more than the session store confirmed.
- Every untrusted text in a preview, a detail or a tool result — a path, a description, a line name, a reason — is escaped, because those are the words of the project and a newline in them would break the lines the host renders. The text of a file is handed over as it is up to the byte limit of the read and the output bound of the result, a truncated read carrying its resume offset unless the output bound cuts that line off too; content with a NUL in its first 8000 bytes counts as binary, is named and its bytes withheld.
- The model-facing tools are five, and they live in `fileversion/host`: `list_versions`, `read_version`, `resolve_version_ids`, `version_operation` and `switch_version`. The first four read the versions; the fifth asks for a switch and the owner decides.

### Errors of the upper layers

The storage core's own sentinels (`ErrBusy`, `ErrUnsupported`, `ErrQuotaExceeded`, `ErrOperationMismatch`) are shared with the upper layers; a caller classifies them with `errors.Is` and never by the package they were declared in. A wrapped I/O error and a wrapped context error stay what they are, and a failed sync is reported as the sync failure it is.

| Sentinel | Meaning |
| --- | --- |
| `ErrRecoveryRequired` | the ledger holds pending work or an open obligation; the startup refused to go on |
| `ErrRecoveryDecisionRequired` | a step needs an explicit decision of the owner |
| `ErrPendingWork` | ordinary work may not start while a step is outstanding |
| `ErrFrozen` | the thread is frozen by a redirect |
| `ErrRootChanged` | the physical identity of the root changed |
| `ErrRootOverlap` | the root overlaps another registration |
| `ErrGenerationChanged` | the copy moved to another generation under the call |
| `ErrBindingConfirmationRequired` | the binding needs a confirmation before it moves |
| `ErrReserveUnavailable` | the reserved capacity of an arena is unavailable |
| `ErrLockOrder` | a lock was asked for out of the fixed order |
| `ErrControlProjectConflict` | a second project for the same session store and thread |
| `ErrExplicitThreadRequired` | the entry point is open to an explicit durable thread alone |
| `ErrRunAlreadyStarted` | the run's stream is one-shot and already started |
| `ErrStartScanFailed` | the round-start scan failed |
| `ErrStartConflict` | the opening scan found the head of the line moved |
| `ErrStopUnconfirmed` | the writers are not proven stopped |
| `ErrStopPending` | the stop proof is not available yet; keep waiting, the seat is retained |
| `ErrSavePending` | the save the duty owed is still pending |
| `ErrOutsideScope`, `ErrExcludedPath`, `ErrUnsupportedPathType` | the path is outside the frozen scope, excluded, or not an ordinary file |
| `ErrUnreadablePreimage` | the pre-image of a write cannot be read |
| `ErrStaleRead` | the read credential was issued for another state |
| `ErrWriteConflict` | the live bytes differ from the committed old state; the write is refused and the site is left as it is |
| `ErrApprovalRequired`, `ErrApprovalStale` | the write carries no grant, or a grant that no longer matches |
| `ErrOutputLimit` | a tool wrote more than its bounded output |
| `ErrConfinementUnavailable` | the confinement a request needs cannot be established here |
| `ErrStageOutputOverflow` | a confined command wrote more than the output cap |
| `ErrRetainedRequired` | a hold is still needed by unresolved work |
| `ErrDirectionUnknown`, `ErrSiteMixed`, `ErrDirectionSpent`, `ErrDirectionStale` | a restore direction names no preparation, meets a third state, was already spent, or names another site |
| `ErrNotificationBudgetRefused`, `ErrNotificationEnqueueUncertain` | a notice was refused by the admission budget, or its enqueue ended without a verdict |
| `ErrShortIDExhausted` | a value does not fit its short code |
| `ErrInvalidCursor`, `ErrQueryLimit` | a query cursor names no page; a query limit is above the bound |
