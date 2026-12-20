# fileversion example

The reference wiring of the file-versioning satellite: a managed directory
whose every agent write is versioned, approved by the owner and written
through the write service of the version layer.

## Build

`go run ./examples/fileversion probe` is enough for a first look. The binary is
also the host program of the confined staging area — re-executed into the
sandbox as its launcher, wrapper and measure payload — and it has to fit
the synthetic root of the stage (32 MiB) together with its loader and
libraries. The static stripped build does; a default `go run` product
(about 30 MB) sits at the bound and may not:

```
CGO_ENABLED=0 go build -ldflags='-s -w' -o fileversion-example ./examples/fileversion
./fileversion-example probe
./fileversion-example run -workspace DIR
```

Build from the module root. The default paths of a run are placed beside
the workspace directory, never inside it.

## Subcommands

```
go run ./examples/fileversion probe [-writable]
go run ./examples/fileversion run -workspace DIR [options]
```

`probe` prints the confinement this machine can offer (`Mode`, the
measured mechanism and the `Reasons` for every stronger mode it refused).
`run` opens one managed session over `DIR` and serves prompts until
`/quit` or an interrupt.

## Probe

`probe` asks the version layer's capability probe what this machine can
offer for a read-only stage; `probe -writable` asks for a writable one, which
this build always refuses.
The probe runs for real: it re-executes this program into the namespaces
and measures the confinement with canaries outside the managed root. The
report prints the `Mode` (`ReadOnly` or `Neither`), the `StopMethod`, the
backing and profile fields as `(not measured)`, and one line per reason —
the reason code, the probe step, the syscall number (zero in this build),
the errno when one survived to the reason, and a one-sentence detail.
`Neither` with
`UnsupportedPlatform` means the machine is not linux/amd64; `NoBoundedSlot`
means a writable stage needs a slot the deployer prepares
(`FILEVERSION_TEST_SLOT` for the certified tests; `probe` takes no slot
flag and supplies none); `UnsafeGroups` names a visible path the identity's own
groups can write. The full table of reason codes is in
[fileversion/README.md](../../fileversion/README.md). A probe that
answers less than a call needs refuses that call before it runs, and the
shell tool prints the same reasons. When the `go run` product does not fit
the synthetic root, the measurement reports `no space left on device`;
probe with the static binary instead.

## The run

The first run turns the managed directory into a project: the repository
is created, the live files are committed as the first version of the line
`main`, and the ledger records the project, the physical copy and the
thread. Every later run opens the same project.

The session freezes the tools of the run before the agent is built: the
known-target `edit_file` tool, the confined `shell`, the one-shot
`codemode` and, through the session, the five version tools
(`list_versions`, `read_version`, `resolve_version_ids`,
`version_operation`, `switch_version`). Every write needs the owner's
approval: the exact plan is printed (paths, action, old and new size,
source and target version, the captured manual edits) and one line is
read; `y` approves.

The wrap-up of every round prints three observations apart, each computed
by this example and weaker than the host's own report: whether a tool
result of the round carried the switched-lines text (`ErrReplan`, matched
as a substring), the run reports a switch or the savepoint reason says
the reply switched lines; whether this example's
`SyncThreadRecord` wrapper confirmed an `input_queued` record during the
run; and whether the final reply's history holds the prompt as a user
message. The savepoint of the round is waited for even after an interrupt.

## Steps of a session

1. Bootstrap the project, then own the store, then open the session. The
   first `run -workspace DIR` creates the repository, opens the workspace
   — which opens the repository, takes the root registry lock and
   registers the physical root in `-registry` under it, then the copy
   locks in sorted order and the project lock — and commits the first
   version; only then does `run` take the process ownership of
   `-store DIR`, and `host.Open` opens the workspace again under that
   ownership.
2. Meet the ledger. Pending work or an open obligation in the ledger —
   what a kill or a crash in the middle of a round leaves behind — does
   not stop `run`: `host.Open` absorbs `recovery required`, opens the
   session as a recovery-only handle and still builds the agent, and
   `run` reaches its prompt. Every prompt of that session is then refused
   with `the session recovers; run Recover and settle its decisions
   first`, until a client calls `Session.Recover` of `fileversion/host`,
   which lifts the block once nothing else is pending; the orphaned duty
   of the killed run is then adopted and finished by the next admitted
   run. This example does not call `Recover`, so leave with `/quit` — the
   close is refused while the duty is still owed and the example exits
   with 1 — settle with a client that calls `Recover`, and run again. The
   refusal line appears only after the two-minute savepoint wait
   (`savepointTimeout`): the example waits for the finishing work of the
   round even when the run was refused before it started, and `WaitSaved`
   returns only when that wait ends. An interrupt is not such a case:
   the wrap-up waits for the savepoint of the round in flight.
3. Freeze the tools, then build the agent. The `edit_file`, `shell` and
   `codemode` registrations are frozen with their policies before the
   agent is built; the five version tools come through the session.
4. Serve prompts. Every prompt is a managed run over the durable thread
   `-thread`: the round-start scan runs beside the model call, every
   write is approved through the printed plan, and the wrap-up prints
   its three observations apart (computed as described under The run) and
   the savepoint. This example enqueues no steering input of
   its own, so the queued-record observation is made only when a
   kernel-level client wrote one.
5. Leave with `/quit` or an interrupt. The session is closed — refused
   with `ErrPendingWork` while it still owes a duty, and the example then
   exits with 1 — and the store's ownership released; the repository, the
   registry and the store stay beside the workspace for the next run.

## Options

| option | default | meaning |
| --- | --- | --- |
| `-repository DIR` | `.<name>-fileversion/repository` beside the workspace | the version repository |
| `-registry FILE` | `.<name>-fileversion/roots.json` | the root registry |
| `-store DIR` | `.<name>-fileversion/store` | the session store (owned by the process) |
| `-slot DIR` | none | the bounded persistent slot of a writable stage |
| `-project`, `-copy`, `-thread` | `main` | the ledger, the physical copy and the thread |
| `-quota BYTES` | the default of the repository | the quota of a new repository |
| `-max-iter N` | the kernel default | the iteration cap of a run |
| `-codemode-paths a,b` | `codemode.out` | the paths a codemode script may write |

The model provider is the OpenAI-compatible adapter of the kernel:
`OPENAI_API_KEY` is required, `OPENAI_MODEL` and `OPENAI_BASE_URL` are
optional.

## Cleanup commands

When a commit would cross the quota, the repository refuses it whole and
nothing is deleted by the library or by this example. The owner chooses:

| command | meaning |
| --- | --- |
| `/usage` | the usage, the quota and the versions of every line |
| `/estimate vN` | what deleting version `vN` would reclaim, with every refusal |
| `/delete vN` | delete `vN`; a line head and a named version are refused by the protection rules |
| `/sweep` | reclaim the bytes of the deleted versions |
| `/quit` | leave |

## The confined shell and the sandbox roles

The program is the host program of the confined staging area: re-executed
into the sandbox, it runs the launcher and the wrapper bodies the library
owns, and as the command of the capability probe it runs the measure
payload. It supplies the runtime manifest of a stage — itself with its
loader and libraries — so the probe measures the confinement of the
machine instead of reporting that nothing was given to measure with.
The synthetic root is a bounded 32 MiB memory disk: a default `go run`
binary (about 30 MB) with its loader and libraries sits at that bound
and may not fit, which the measurement reports as `no space left on
device`; a static stripped build (`CGO_ENABLED=0 go build
-ldflags='-s -w'`, about 22 MB) fits with room. On this machine the
program measures a read-only stage
(`Mode: ReadOnly`, `StopMethod: namespace-init-reap`); a writable stage
needs the bounded slot of `-slot DIR` and the proofs this build does not
measure.

The shell tool refuses every call in this build: a malformed call, a call
without an operation or with a failed scope binding is refused before any
probe; an admitted call probes for a writable stage, and whether the
probe answers `Neither` with its reasons or would offer a stage, the call
is refused — the stage of a call would come from the pinned pre-image of
its head node, which the managed run owns and hands to no tool, so the
example creates none and names that seam. The direct tool lane of the
host refuses an unknown write set before the tool runs, so the model
reaches the shell only through a nested execution — a codemode script, or
a child agent admitted with `ExecuteNested` — under the operation of the
parent call, with the owner's inner approval.

## The certified run

The ordinary test run (`go test ./...`) exercises the refusals and skips
the parts a machine cannot give, printing the reason. A certified run
turns every unavailable prerequisite into a failure and never skips:

```
FILEVERSION_CERTIFY=1 go test -count=1 ./fileversion ./fileversion/host ./examples/fileversion
```

The writable stage needs a slot the deployer prepares with administrator
rights: a dedicated persistent filesystem mount — or a dedicated
directory on a bounded filesystem nobody else shares — of at most 1 GiB
and at most 16384 inodes in total, owned by the service identity when one
is configured, outside every workspace and repository. Name it with
`FILEVERSION_TEST_SLOT=/mnt/fileversion-slot`. Without it the
writable-stage certification fails with `NoBoundedSlot`; a slot that is
set but does not verify fails with its own reason — a shared filesystem,
a memory disk, more than 1 GiB, more than 16384 inodes or an owner other
than the service identity — and the reason is written into the evidence.
An ordinary directory on a shared filesystem is not a slot, and a memory
disk is not one either. The optional hardening is to run the host under a
dedicated service identity; the probe judges by reachability and counts
the primary group too, so the identity's groups matter where they can
write a visible path.

In a certified run this example drives the one-shot codemode and the
terminal flow over `/dev/ptmx`; the model provider is scripted, so no key
is needed. The shell is not driven: `shellStager.Create` refuses every
stage in this build (`ErrConfinementUnavailable`), the shell tool never
asks it for one and refuses every call itself — naming the probe's
reasons without a stage, the seam with one — and
`TestCertifRealConfinedShell` fails a certified run in both directions: no writable slot on the machine, or a
writable slot this build carries no shell for. A certified run is a
failure detector for the prerequisites, not a working writable-shell
deployment.

## Where the evidence goes

A certified run keeps its terminal transcripts: one
`pty-<scenario>-<unix-nano>.txt` per scenario under
`FILEVERSION_EVIDENCE_DIR`, by default `.omo/evidence/issue41-fileversion/real/`
of the repository, and the test log names each file. The durable evidence
of a session itself is what the options table places beside the workspace:
the version log of the repository, the root registry and the session store.
Those are what a later run or a recovery reads, and nothing in them is
deleted by the example except by an explicit `/delete` or `/sweep`.
