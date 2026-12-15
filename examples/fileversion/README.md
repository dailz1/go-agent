# fileversion example

The reference wiring of the file-versioning satellite: a managed directory
whose every agent write is versioned, approved by the owner and written
through the write service of the version layer.

## Subcommands

```
go run ./examples/fileversion probe [-writable]
go run ./examples/fileversion run -workspace DIR [options]
```

`probe` prints the confinement this machine can offer (`Mode`, the
measured mechanism and the `Reasons` for every stronger mode it refused).
`run` opens one managed session over `DIR` and serves prompts until
`/quit` or an interrupt.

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
| `/delete vN` | delete `vN`; a line head is refused by the protection rules |
| `/sweep` | reclaim the bytes of the deleted versions |
| `/quit` | leave |

## The confined shell

The shell tool probes the machine on every call. A probe that answers
`Neither` is a refusal that names every reason. On this build the direct
tool lane of the host refuses an unknown write set before the tool runs,
and the import of a staged run needs the seat, the capture handle and the
pre-image of the call, which the managed run owns; the example stages
nothing on its own.
