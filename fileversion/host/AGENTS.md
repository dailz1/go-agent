# fileversion/host/ (package `host`)

## OVERVIEW
The agent-facing half of the file-versioning satellite: it owns the session store's process ownership, the managed run, the frozen tool registrations, the approvals and the model-facing tools, and it drives the version layer of `fileversion` without changing the kernel's contracts. The binding contract is fileversion/host/README.md; the version layer's is fileversion/README.md. Dependency direction: this package imports `agent`, `codemode`, `fileversion`, `llm`, `store` and `tool`; `fileversion` imports only the standard library; the kernel (`agent`, `llm`, `store`, `tool`) imports neither. The reference wiring is examples/fileversion.

## WHERE TO LOOK
| Task | Location | Notes |
|------|----------|-------|
| Config and the store | config.go — `DurableStore` :24, `StoreConfig` :34, `OwnedStore` :50, `Config` :72; ownership.go — `OwnStore` :27, `Verify` :63, `Release` :74 | the lease is taken before the store is opened and is proved by the device and inode of its lock file; a platform without an exclusive lock owns nothing (ownership_other.go) |
| Session and startup | session.go — `Session` :54, `Open` :182; session_entry.go — `NewRun` :24, `Status` :60, `WaitOperation` :97, `Close` :117; session_run.go — the mandatory agent options | ownership verified, repository opened (tail refreshed, takeover there when unconfirmed), registry lock with the root registered, copy locks, project lock, root occupied, ledger folded; pending work opens a recovery-only handle whose execution entries stay closed until the explicit `Recover` runs the steps; `startSession` and `buildAgent` are the test seams |
| The run | run.go — `Run` :30, `Stream` :208, `Run` :275, `WaitStart` :314, `ToolHook` :328, `Approval` :344; run_lane.go — the admission; run_opening.go — the round-start opening; run_finish.go — the establishment and the finishing work; run_resume.go — `ResumeThread` :26; exit.go — `RunExited` :50, `WaitSaved` :64; barrier.go — `StartResult` :26, `SavepointResult` :52 | lazy and one-shot; the seat, the duty and the scan happen when the iteration starts; one barrier, one published round-start result |
| The round context | context.go — `RoundState` :32, `RoundContext` :208; run_context.go — the published result and the live context | the environment line is built once per logical round, is transient, and never enters the thread history; switched is sticky for the round |
| Frozen registrations | registry.go — `Registration` :32, `Source` :50, `Registry` :91, `Freeze` :117, `Agent` :173, `Execution` :181; mirror.go — `PolicySet` :35, `HandlePolicies` :52, `Mirror` :90 | frozen by execution handle, never by name (R13); a source that changed under the freeze is refused |
| Policy | policy.go — `Access` :32, `Policy` :108, `PathExtractor` :76, `Stopper` :80, `Stager` :88, `WriteGate` :101 | `NoWorkspace`, `ReadOnly`, `KnownTargets`, `UnknownWrites`; a policy that declares nothing is refused |
| The gate and the operation | inject.go — `RunState` :30, `Gate` :37, `NewGate` :44, `Admit` :88, `Hook` :54; operation.go — `Operation` :26, `WithOperation` :50, `OperationFromContext` :60 | the gate is the kernel's tool execution hook; it never re-resolves a handle |
| The Pre and the Post | hook.go — `PendingCapture` :122, `MarkSwitchCall` :136 | Pre (after the kernel's approval): same-round guard, policy, stopping capability, grant consumption, bounds, `Prepare` last — the ledger and tree refusals run inside `Prepare`; Post seals the writers, proves the stop, then reads; the Post never refuses |
| Approvals and previews | approval.go — `Preview` :69, `WritebackPlan` :150, `WritebackGrant` :209, `ConsumeGrant` :836, `ReadPath` :955, `CheckRead` :988, `ApproveWriteback` :1003, `CheckWriteback` :1050, `ApproveSwitch` :1086, `SwitchLine` :1135, `CheckApprovalDeclaration` :1223, `EscapePath` :1286 | one-use grant consumed by the serial Pre; every path of a preview is escaped and its arguments are the first 2048 raw bytes plus an ellipsis, escaped; the raw bytes stay in the grant |
| The model tools | tools.go — `QueryLimits` :50, `DefaultQueryLimits` :67, `NewQueryTools` :84; tools_switch.go — `NewSwitchTool` :69 | four read-only query tools (`[]tool.Tool`, wrapped by `Open`) plus `switch_version`; soft results for invalid requests, hard errors for persistence failures |
| Codemode | codemode.go — `Codemode` :73, `NewCodemode` :93, `Tool` :106, `ExecuteCodemode` :245, `DispatchCodemodeRole` :326, `CodemodeInstance` :416 | one-shot instance per call; the `Close` that really returns is the stop proof; background mode disabled |
| Nested execution | nested.go — `WithDomain` :70, `DomainFromContext` :78, `ExecuteNested` :105, `ExecuteNestedOn` :126 | inherits the operation and the copy; no seat, no capture; the parent's grant decides the paths |
| Owner operations | control.go — `SwitchPreview` :71, `BranchPreview` :106, `Switch` :844, `RollbackFile` :876, `PlanBranch` :907, `MaterializeBranch` :941, `CancelBranch` :969, `Relocate` :1005; conflict.go — `ResolveStartConflict` :26 | idle operations only — the first three through the idle switch lane, the others under their own locks (`ResolveStartConflict` needs the thread's open duty and this session's holder); the confirm callback of `Switch`/`RollbackFile`/`PlanBranch` sees the exact plan before anything is applied, the other three take none; `WaitOperation` is not wired (`ErrNotWired` for any nonempty ID on an open session) |
| Redirect | redirect.go — `CancelAndRedirect` :337, `RedirectStatus` :360, `LastRedirect` :426, `RedirectFacts` :403, `SettlementInspection` :1321, `InspectSettlement` :1348, `SettleInspected` :1421; storewrap.go — the session store wrapper | freeze, join, token, settlement, confirmation, file finish, unfreeze; positive evidence for a natural end or a never-established invocation |
| Notifications | notification.go — `DeliveredNotice` :42, `BlockedNotice` :75, `DeliveryReport` :104, `DeliverPending` :116, `RetryNotifications` :123; threadproof.go — the exact-record confirmation | one step at a time under the project lock; the report separates committed switch, durable queue record and consumption into history |
| Recovery | recovery.go — `RecoveryNotice` :58, `Recover` :87 | advances what the file side settles, walks the frozen redirect of its own thread (settles `W` or `P`, stops at `S`), reports decisions with their identifiers |
| Description and exit | description.go — `Description` :137, `DescribeRound` :170; exit.go | the final sentence is never invented; the exit credential is copied, the store work happens outside the callback |
| Re-exec roles | role.go — `DispatchRole` :28 | the marker alone selects nothing; the one-shot control pipe authorizes; an error means fail closed |
| Errors | errors.go — the host's own sentinels | `errors.Is`; the version layer's sentinels stay what they are |

## COMMANDS
```bash
go build ./... && go vet ./...
go test -count=1 ./fileversion/host                     # unit; the linux/amd64 stage tests skip with the reason outside a certified run
go test -race -shuffle=on -count=1 ./fileversion ./fileversion/host
go run ./examples/fileversion probe [-writable]         # what this machine can confine, with every reason
go run ./examples/fileversion run -workspace DIR        # the reference wiring
FILEVERSION_CERTIFY=1 go test -count=1 ./fileversion ./fileversion/host   # certified run: an unavailable prerequisite fails, never skips
FILEVERSION_CERTIFY=1 FILEVERSION_TEST_SLOT=/mnt/slot FILEVERSION_EVIDENCE_DIR=DIR go test -count=1 ./examples/fileversion
```

## CONVENTIONS (differs from parent)
- The startup order is fixed and shared with the version layer: store ownership, repository open (tail refresh, takeover there), root registry lock with the root registered, copy locks in sorted copy order, project lock; root occupied and ledger folded before the agent is built. A ledger with pending work opens a recovery-only handle whose execution entries stay closed until the explicit `Recover` advances the steps in prerequisite order.
- Every managed entry point is open to an explicit durable thread alone; ephemeral, thread-less and history-based kernel entries are refused.
- A run is lazy and one-shot: `NewRun` writes nothing; the stream takes the seat, syncs the duty and starts the round-start scan when the iteration starts; one barrier publishes one round-start result.
- The kernel's execution hook cannot replace the context a tool runs with, so the managed execution wrapper injects the `Operation` and a tool reads it back with `OperationFromContext`.
- The Pre checks what it can refuse before the seat's `Prepare`; the ledger and tree refusals run inside `Prepare`; the Post never returns a refusal.
- An approval is a one-use grant for the serial Pre of the very next call, compared byte for byte and fact by fact; its truth value is never a write authorization.
- Every untrusted text in a preview or a tool result is escaped (`EscapePath`, `escapeArgs`); file text is handed over up to the read and output bounds, binary bytes are withheld.
- The gate, the mirror and the registry work with frozen handles: a name resolves only to the registration frozen under it, and its handle and policy are never resolved again from the name; the policy of a replaced tool is never applied to its successor (R13).
- A notice report separates the committed switch, the durable queue record and the consumption into history; it never says the model read anything.
- Confirm callbacks (`SwitchConfirm`, `BranchConfirm`) are shown the exact plan after it was made and before anything is applied.
- Mandatory agent options are installed last and cannot be replaced through managed execution.
- The role dispatch fails closed: a role process without a consumable authorization record is an error, never an ordinary host.

## ANTI-PATTERNS (THIS PACKAGE)
- Do not register a tool whose policy is `UnknownWrites` for the direct lane — the Pre refuses it with `ErrConfinementUnavailable` before it runs; the model reaches it only through a nested execution — a codemode script, or a child agent admitted with `ExecuteNested`.
- Do not call `DispatchRole` from a host program that owns role bodies before those bodies run: the read consumes the one-shot control record the bodies need.
- Do not take the kernel's approval callback as a write authorization, a call number or a context; it carries information and arguments only.
- Do not mirror a source registry by name, resolve a policy from a tool's name or an annotation, or infer a capability from a name.
- Do not re-resolve a tool after the freeze, admit a registration whose policy is missing, or let a nested call take a seat or prepare a capture of its own.
- Do not settle or unfreeze a redirect on a terminal text, another run's Done, a missing callback or an empty history; those prove nothing.
- Do not acknowledge a notice on a digest or on the enqueue's return value alone: the exact `input_queued` record is found in the whole thread log and confirmed through `SyncThreadRecord`.
- Do not say a notice was read by the model, and do not build a report that implies it.
- Do not invent a final sentence for a description: a cut-short reply, an interrupted run and a cancelled read-only resume contribute none.
- Do not hand an unescaped path, argument, description or reason to the owner or the model.
- Do not read the mode of the written file off the plan row's expected state: for a creation that state is the absent entry and its mode is 0. The write gate takes the mode from the wanted state, else from the regular-file default for a creation (`targetMode`).

## NOTES
- `fileversion/host` is the only package that wires the version layer to the kernel; `examples/fileversion` is the only main that wires the host. The kernel is used as it is.
- Test seams are package vars (`startSession`, `buildAgent`, the kernel enqueue seam of the delivery); tests substitute them to observe the startup order around the construction of the agent.
- The host binary is re-executed into the sandbox as the launcher, the wrapper and the measure payload; a program with those bodies supplies the runtime manifest of a stage and must fit the 32 MiB synthetic root with its loader and libraries (a static stripped build does).
- `TestQAQueryToolsWalkTheRealSurface` (the row 35 QA walk) failed 1 in 60 plain runs on one commit with race+shuffle green; a plain-run failure there is that known case, not a regression of the change under test.
- The certified run (`FILEVERSION_CERTIFY=1`) turns every unavailable prerequisite into a failure; the writable stage additionally needs `FILEVERSION_TEST_SLOT`, and the example's PTY scenarios keep their transcripts under `FILEVERSION_EVIDENCE_DIR` (default `.omo/evidence/issue41-fileversion/real/`).
- A cursor of a query tool is checked for format and line; a cursor naming a node the project does not know is answered with a page, not refused.
