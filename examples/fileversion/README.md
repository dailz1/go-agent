# fileversion example

The reference wiring of the file-versioning satellite: a managed directory
whose every agent write is versioned, approved by the owner and written
through the write service of the version layer.

## Build

`go run ./examples/fileversion` is enough for a first look. The binary is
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
offer for a read-only stage; `probe -writable` asks for a writable one.
The probe runs for real: it re-executes this program into the namespaces
and measures the confinement with canaries outside the managed root. The
report prints the `Mode` (`Writable`, `ReadOnly` or `Neither`), the
`StopMethod`, and one line per reason a stronger mode was refused — the
reason code, the probe step it came from, the system call and the errno
when it came from one, and a one-sentence detail. `Neither` with
`UnsupportedPlatform` means the machine is not linux/amd64; `NoBoundedSlot`
means a writable stage needs the slot of `-slot DIR` on a dedicated
bounded filesystem; `UnsafeGroups` names a visible path the identity's own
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

The wrap-up of every round prints three facts apart: whether the reply
switched lines, whether a queued input record landed in the thread, and
whether the prompt entered the history. The savepoint of the round is
waited for even after an interrupt.

## Steps of a session

1. Own the store, then open the workspace. `run -workspace DIR` takes the
   process ownership of `-store DIR` first, then the root registry lock,
   the copy locks in sorted order and the project lock. Under the project
   lock the physical root is registered in `-registry`, the repository
   (`-repository`) is created or taken over, and the ledger is folded.
2. Meet the ledger. Pending work or an open obligation in the ledger —
   what a kill or a crash in the middle of a round leaves behind — makes
   `host.Open` refuse with `recovery required`, and `run` prints that
   error and exits. An interrupt is not such a case: the wrap-up waits
   for the savepoint of the round in flight. This example has no recovery
   command of its own; a client that calls `Session.Recover` of
   `fileversion/host` settles what the file side settles on its own and
   reports the decisions the owner still has to make.
3. Freeze the tools, then build the agent. The `edit_file`, `shell` and
   `codemode` registrations are frozen with their policies before the
   agent is built; the five version tools come through the session.
4. Serve prompts. Every prompt is a managed run over the durable thread
   `-thread`: the round-start scan runs beside the model call, every
   write is approved through the printed plan, and the wrap-up prints
   its facts apart — whether the reply switched lines, whether a queued
   input record landed in the thread, whether the prompt entered the
   history, and the savepoint. This example enqueues no steering input of
   its own, so the queued-input fact is observed only when a
   kernel-level client wrote one.
5. Leave with `/quit` or an interrupt. The session is closed and the
   store's ownership released; the repository, the registry and the store
   stay beside the workspace for the next run.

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

The shell tool probes the machine on every call. A probe that answers
`Neither` is a refusal that names every reason. The direct tool lane of
the host refuses an unknown write set before the tool runs, so the model
reaches the shell through a codemode script that calls it under the
operation of the script's call, with the owner's inner approval. A stage
that the probe offers is materialized from the pinned pre-image of the
call, the tree of its head node, which the managed run owns and hands to
no tool; the example stages nothing on its own and names that seam.

## The certified run

The ordinary test run (`go test ./...`) exercises the refusals and skips
the parts a machine cannot give, printing the reason. A certified run
turns every unavailable prerequisite into a failure and never skips:

```
FILEVERSION_CERTIFY=1 go test -count=1 ./fileversion ./fileversion/host ./examples/fileversion
```

The writable stage needs a slot the deployer prepares with administrator
rights: a dedicated persistent filesystem mount of at most 1 GiB in total
with a bounded number of inodes, outside every workspace and repository.
Name it with `FILEVERSION_TEST_SLOT=/mnt/fileversion-slot`. Without it, or
when it does not verify, the writable-stage certification fails with
`NoBoundedSlot` and the reason is written into the evidence. An ordinary
directory on a shared filesystem is not a slot, and a memory disk is not
one either. The optional hardening is to run the host under a dedicated
service identity with no supplementary groups: the probe judges by
reachability, so the identity's groups matter only where they can write a
visible path.

In a certified run this example drives the real confined shell, the
one-shot codemode and the terminal flow over `/dev/ptmx`; the model
provider is scripted, so no key is needed.

## Where the evidence goes

A certified run keeps its terminal transcripts: one
`pty-<scenario>-<unix-nano>.txt` per scenario under
`FILEVERSION_EVIDENCE_DIR`, by default `.omo/evidence/issue41-fileversion/real/`
of the repository, and the test log names each file. The durable evidence
of a session itself is what the options table places beside the workspace:
the version log of the repository, the root registry and the session store.
Those are what a later run or a recovery reads, and nothing in them is
deleted by the example.
