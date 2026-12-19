# go-agent

[简体中文](README.zh-CN.md)

[![ci](https://github.com/dailz1/go-agent/actions/workflows/ci.yml/badge.svg)](https://github.com/dailz1/go-agent/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/tag/dailz1/go-agent?label=release)](https://github.com/dailz1/go-agent/releases)
[![license](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

An embeddable Go agent runtime, not an orchestration framework. It provides Agents, Providers, Tools, Events, and Stores as small composable building blocks.

## The kernel and its satellites

The kernel is four packages — [`agent`](agent/), [`llm`](llm/), [`store`](store/), [`tool`](tool/) — about 17k lines of production code that import nothing third-party; `scripts/kernel-closure-guard.sh` keeps it that way. Everything else is a satellite that imports the kernel and is never imported by it.

| Package | What it is | Production lines |
|---|---|---|
| [`fileversion/`](fileversion/README.md) (+ [`host/`](fileversion/host/README.md)) | File version management for agent-edited files: every committed version of a managed tree, crash-consistent writes through one service, switching, recovery, and a confined staging area. 69k + 13k lines, stdlib-only below `host`. Design: [FILEVERSION-DESIGN.md](docs/FILEVERSION-DESIGN.md) | 82k |
| [`writer/`](writer/README.md) | The writing agent built on the kernel: a TUI that researches a topic, has you approve an outline, drafts and reviews section by section, and keeps every article's conversation, evidence and progress on disk so an interrupted run resumes. Design: [WRITER-DESIGN.md](docs/WRITER-DESIGN.md) | 11k |
| [`codemode/`](docs/CODEMODE-DESIGN.md) | Lets the model run JavaScript against the tools instead of calling them one by one; the subprocess executor isolates each run in a cgroup v2 leaf. | 9k |
| [`harness/`](harness/) | A reference coding-assistant TUI that wires the kernel together; the business layer, not part of the runtime. | 7k |
| [`mcp/`](docs/MCP-DESIGN.md) | MCP client bridge: remote MCP servers become tools in a registry. | 1k |
| [`toolsearch/`](docs/TOOLSEARCH-DESIGN.md) | Search over a large tool registry, so the model sees the tools it needs rather than all of them. | 1k |
| [`agenttest/`](agenttest/) | Deterministic public test doubles: a scripted provider and record/replay. | 2k |
| [`agenttool/`](agenttool/) | Wraps a child Agent as a Tool. | 0.1k |
| [`skills/`](docs/SKILLS-DESIGN.md) | A directory of SKILL.md files loaded as one distributor tool. | 0.6k |
| [`codexauth/`](codexauth/) | Login and token refresh for the Codex subscription provider. | 0.6k |
| [`modelmeta/`](modelmeta/) | A snapshot of model metadata and the tool that updates it. | 0.7k |
| [`examples/`](examples/) | Runnable mains for each of the above. | 5k |

The two largest satellites are the ones this repository exists for. **fileversion** gives an agent that edits files the guarantees an editor user expects: a write either lands whole or not at all, a crash leaves a state the next startup can classify without guessing, and every version of every file is addressable afterwards. **writer** is a complete agent product on top of the kernel — the proof that the building blocks compose into something a person uses.

## 10-minute streaming quickstart

This is the checkout-based quickstart. It calls a real OpenAI-compatible API and may incur provider charges.

```sh
git clone https://github.com/dailz1/go-agent.git
cd go-agent
export OPENAI_API_KEY='...'
# OPENAI_BASE_URL and OPENAI_MODEL are optional.
go run ./examples/quickstart
```

You should see streaming text on stdout followed by a terminal status line. `OPENAI_API_KEY` is required; `OPENAI_BASE_URL` and `OPENAI_MODEL` select a compatible endpoint and model. Ask for a normal response, or explicitly request the demo tool. A model choosing not to call that tool is not a failure.

## Install as a consumer

Use this separately from the checkout quickstart, from your own Go module:

```sh
go get github.com/dailz1/go-agent@latest
```

The module path is `github.com/dailz1/go-agent` and this repository requires Go 1.26.1. Copy the small building blocks from the examples into your own `main.go`; repository-relative `./examples/quickstart` is not a consumer-module command.

## Core concepts

- **Agent** runs the model/tool loop and can stream events or return a completed result.
- **Provider** is the model boundary. Bring an OpenAI-compatible provider or a deterministic test double. Alternates can be injected with `WithProviders` and switched mid-thread via `SetThreadConfig` (provider+model pair, atomic per record, effective at the next round top); pre-stream setup errors are retried by the loop when the adapter reports them synchronously (openai and glm do).
- **Tool** exposes a JSON schema and returns either a model-visible soft error or a Go hard error.
- **Event** exposes text deltas, tool calls/results, retries, compaction, and the terminal result without hook chains.
- **Store** persists explicit threads for `Run`/`RunStream` with `WithThread` and for `ResumeThread`; without `WithThread` a run is ephemeral even when a Store is configured.

## Stop and redirect a persistent thread

Cancellation alone leaves a run incomplete and resumable. To abandon it, cancel its context, wait for the call/iterator and its owned tools to exit, then call `SettleThread(ctx, token)` with a fresh bounded context. Save the original `SettlementToken{ThreadID, RunID, ExpectedHead}` from `RunInterruptedError.Settlement`, or configure `WithRunExitFn` for early-break and anonymous streams. The synchronous exit callback runs **before ownership release**: only save the value there; do not reenter thread operations. Synchronize callbacks when running concurrently.

Settlement writes one `run_cancelled` record, pairs uncommitted tool calls with outcome-unknown results, and never reruns tools, emits Done, or undoes external effects. Retry uncertain settlement writes with the **same token**. A stale token cannot cancel a successor. `SettlementTarget` is a read-only inspection for a **new explicit recovery decision** after a crash, not a way to refresh an old cancellation request.

After settlement, `ResumeThread` returns `Cancelled=true` with detached canonical `History`, zero `Message` and execution statistics, and no execution or writes. Normal Done still returns `ErrNothingToResume`. Submit the next input through `Run` or `RunStream` with `WithThread`; stopping and accepting that input are separate durable confirmations, not an atomic redirect. Parent settlement is non-recursive: the host collects child tokens and settles children before the parent.

Upgrade notes: consumers must check `RunResult.Cancelled` on successful Resume; `RunInterruptedError` now carries `Settlement`. Custom Stores must support Schema 2. New cancellation records and checkpoints use Schema 2 (checkpoints also carry `codec_version:2`); old logs remain readable without migration, but old binaries cannot read the new format. The seven-event set and nonpersistent history entry points are unchanged.

## Tool execution hook and durability confirmation

`agent.WithToolExecutionHook` installs one synchronous callback and the kernel calls it at two fixed timings: Pre before an admitted tool executes, Post after its execution returns. Installing it forces serial dispatch even when `WithToolConcurrency` is configured higher, and it adds no new events and writes no session-log records; the seven-event set is unchanged. A Pre refusal becomes a soft error result for the model; Post cannot rewrite the returned result. The hook only sees tools this Agent dispatches directly: codemode in-script calls, child agents behind `agenttool`, and background side effects that keep running after the tool returns are not covered.

`(*store.JSONLStore).SyncThreadRecord` confirms that one already-appended record reached disk. It appends nothing: it verifies the record at `want.Seq` (ID, Kind, Schema, Payload), reports a missing thread or record as an error without creating one, reports a content mismatch as `ErrRecordMismatch`, then syncs the thread file and its parent directories. The `Store` interface is unchanged; the method lives only on `*JSONLStore`, and backends without it must not unfreeze a thread after a settled redirect or evict a queued switch notification.

## Optional tool and approval observation

The quickstart includes a simple echo tool. Ask explicitly for it, but treat model tool selection as best-effort manual observation. For deterministic allow/reject behavior, run:

```sh
go run ./examples/approval
go test ./examples/approval -count=1
```

Tools with `RequiresApproval` are rejected when no approval callback is installed. Approval is not sandboxing: do not copy a shell or filesystem tool into production without an appropriate policy boundary.

## Codex subscription provider

`llm/codex` accepts an injected OAuth `auth.Source`; [codexauth](codexauth/README.md)
provides independent file storage and browser/SSH-forwarded login:
`go run ./examples/codexauth login`. It never writes the official CLI's
`~/.codex/auth.json`. Default originator is `go_agent`; official compatibility is
explicit opt-in. Codex omits output-cap fields even for positive `WithMaxTokens`,
so the configured cap is **not guaranteed**. It does not fall back to paid API-key
requests. Live service acceptance is separate from deterministic protocol tests.

Recording v4 preserves `APIError.NonRetryable` and Codex/auth error chains, and
adds `stream_incomplete`/`unexpected_eof` error kinds; its reader remains
strictly compatible with v1/v2/v3 recordings. The added APIError field requires
updating any external unkeyed struct literals.

## Coding assistant harness

The [harness application](harness/README.md) is a same-module satellite consuming the public kernel API. **M1 complete:** the terminal coding harness is usable end-to-end — streaming chat with visible reasoning, code and shell tools behind per-request approval, durable sessions with cancel-and-redirect, and per-write snapshot restore. Run `go run ./harness/cmd/go-agent --help`; non-TTY startup prints help and exits successfully. In a terminal, pass `--provider`, `--base-url`, `--model`, and `--api-key-env` (see the harness README quickstart); press `Esc` when idle or `Ctrl+C` to exit. MCP bridging, agent-as-tool delegation, and mid-session model switching are deferred to M2.

Its [M1 contract](harness/DESIGN.md) covers Linux-first streaming chat, code/shell tools, approval, persistent sessions, cancel-and-redirect, and edit/write snapshots. MCP, agenttool, model switching, and workspace-wide snapshots are deferred. UI dependencies stay outside the stdlib-only kernel closure. `examples/agentcli` remains a demonstration; the application entry point is `harness/cmd/go-agent`.

The [skills satellite](skills/README.md) is a stdlib-only loader that turns a skill directory (one subdir per `SKILL.md`) into a single distributor Tool — the model sees the catalog in the tool description and loads a skill body on demand via `skills.Load` + `Set.Tool()`; refresh is re-`Load` + `Registry.Replace`.

The [fileversion satellite](fileversion/README.md) is the file-versioning layer in two packages. [`fileversion`](fileversion/README.md) is the storage core and the layers above it: content-addressed object store, checksummed node log, lines, descriptions, quota and reachability reclamation, bounded diff, plus the workspace transactions, version switching, the notification outbox, the program adapter contract, recovery, the confined staging area and its capability probe — stdlib-only. [`fileversion/host`](fileversion/host/README.md) is the agent-facing half: the owned session store, the managed run, the frozen tool registrations, approvals and the five model-facing tools. The reference wiring is [examples/fileversion](examples/fileversion/README.md).

## Examples

The gallery is ordered as a learning path. All tests are deterministic and make no network calls; entries marked **manual** require their stated external dependency.

| Need | Example | Coverage / run |
| --- | --- | --- |
| Start with streaming and one tool | [quickstart](examples/quickstart) | **manual**: set an API key, then `go run ./examples/quickstart` |
| Understand approval gates | [approval](examples/approval) | deterministic: `go test ./examples/approval -count=1` |
| Build an interactive, durable CLI | [agentcli](examples/agentcli) | **manual**: set an API key; supports `--resume` |
| Recover a persistent thread | [resume](examples/resume) | deterministic: `go test ./examples/resume -count=1` |
| Execute one response's tools concurrently | [parallel](examples/parallel) | deterministic: `go test ./examples/parallel -count=1` |
| Wrap providers or tools | [middleware](examples/middleware) | deterministic: `go test ./examples/middleware -count=1` |
| Test an agent without a network | [testdouble](examples/testdouble) | deterministic: `go test ./examples/testdouble -count=1` |
| Delegate to a child agent | [agenttool](examples/agenttool) | deterministic: `go test ./examples/agenttool -count=1` |
| Bridge MCP tools | [MCP bridge guide](mcp/README.md) | **manual/reference**: see its transport and lifecycle requirements |

Run the compile and behavior gate for the full gallery with `go test ./examples/... -count=1`.

## Agent as a tool

`agenttool.New` adapts a prebuilt child to a normal parent registry. The parent decides when to delegate and whether the outer call needs approval; the child keeps its own provider, registry, and options.

```go
childRegistry := tool.NewRegistry()
child := agent.New(childProvider, childRegistry, agent.WithMaxIter(2))
researcher := agenttool.New(child, agenttool.Config{
    Name: "researcher",
    Description: "Summarizes bounded research tasks.",
    RequiresApproval: true,
})
parentRegistry := tool.NewRegistry()
parentRegistry.MustRegister(researcher)
parent := agent.New(parentProvider, parentRegistry, agent.WithApprovalFn(approve))
result, err := parent.Run(ctx, "delegate a short research task")
_ = result
_ = err
```

Each returned adapter serializes its own calls and invokes one stateless child `Run`. Separate adapters around the same child do not interlock. Child events, sessions, Store thread IDs, and history are not forwarded; malformed input, a truncated child run, and textless child output are soft tool results, while child `Run` and context errors remain hard errors.

## MCP bridge

The `mcpbridge` package is a client-only tools bridge. Create an official SDK transport, connect it into a fresh unpublished registry, and publish that registry only after success:

```go
registry := tool.NewRegistry()
bridge, err := mcpbridge.Connect(ctx, registry, transport, mcpbridge.Config{
    Namespace: "docs",
})
if err != nil { return err }
defer bridge.Close()
```

Read the [MCP bridge guide](mcp/README.md) before using it. In particular, cancel and join every in-flight agent call before `Close`; close concurrent with tool execution is unsupported.

## Codemode

Connect [codemode](codemode/README.md) with `codemode.Connect(ctx, source, exposed, cfg)` and give the agent the `exposed` registry. Business tools stay in `source`; the model uses `run_code` to call them through the host bridge.

`run_code` and the optional background `wait_code` share an 8192-rune description budget by default. The built-in JavaScript executors report how many declarations were omitted. Use `searchTools(query, limit?)` to search, `listTools()` to browse by page, and `describeTool(name)` for the full declaration before calling `tools["name"] ({…})`. String arguments to `searchTools` and `describeTool` must be plain strings; Goja's concatenated representation (commonly produced by `+` above 32 UTF-16 units) is rejected with `args_invalid` before it is read. Script search and direct toolsearch share `internal/bm25`; direct tool loads do not change the catalog of an accepted script. `WithToolFilter` still limits discovery and calls, and `Refresh` only changes the catalog for later scripts. Raise `DescriptionBudget` if the fixed text does not fit; legacy executors that overflow the budget can be narrowed with `WithToolFilter` or given a larger `DescriptionBudget`; upgrade the Linux subprocess host and guest binary together.

Wire **toolsearch only** for models that struggle with code, a few individually approved direct calls, and no script sandbox. Wire **codemode only** for code-capable models that batch, loop, or filter results in scripts to save tokens. Wire **both** to keep a small set of high-frequency tools directly callable and the long tail in scripts. Both search paths use `internal/bm25` and rank the same candidates identically for queries both accept.

## Production checklist

- Set the actual model, context-window size, and `WithMaxIter` explicitly.
- Choose Store thread ownership and retain thread IDs where recovery matters.
- Instrument provider errors, usage, retries, and events with your metrics/logging policy.
- Gate side-effecting tools with approval and honor context cancellation in every tool.
- Use `agenttest` scripts and tool doubles for deterministic tests.
- Review the public contracts in [docs/DESIGN.md](docs/DESIGN.md).

## Limitations

This runtime deliberately does not provide routing graphs, agent pools, shared child sessions, nested child-event forwarding, or automatic delegation. `agenttool` invokes one child `Run` per call.

The MCP bridge is client-only and tools-only. It has static discovery (no refresh or unregister), no retry/redial, per-tool timeout, shared session, server mode, resources, prompts, sampling, roots, logging, elicitation UI, OAuth policy, automatic installation, or network discovery. Input-required continuation is a soft unsupported result; non-text remote content is represented as placeholders plus live-event Data, while history and Store retain text only. Its full schema/result/approval boundaries are documented in [mcp/README.md](mcp/README.md).

## Project status and contributing

The latest release is [v0.3.0](https://github.com/dailz1/go-agent/releases/tag/v0.3.0); the project is released under the [MIT license](LICENSE). CI runs the verification battery and the kernel closure guard on every push to `main`. The API may still evolve before a separately planned v1.0; contributions should preserve the contracts in [docs/DESIGN.md](docs/DESIGN.md) and keep tests deterministic.
