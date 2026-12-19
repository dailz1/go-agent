# go-agent

[English](README.md)

[![ci](https://github.com/dailz1/go-agent/actions/workflows/ci.yml/badge.svg)](https://github.com/dailz1/go-agent/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/tag/dailz1/go-agent?label=release)](https://github.com/dailz1/go-agent/releases)
[![license](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

一个可嵌入的 Go agent runtime，不是 orchestration framework。它以小而可组合的构件提供 Agent、Provider、Tool、Event 和 Store。

## 内核与卫星

内核是四个包——[`agent`](agent/)、[`llm`](llm/)、[`store`](store/)、[`tool`](tool/)——约 1.7 万行生产代码，不引入任何第三方依赖；`scripts/kernel-closure-guard.sh` 守着这一点。其余每个包都是卫星：它们引用内核，内核从不引用它们。

| 包 | 是什么 | 生产代码行数 |
|---|---|---|
| [`fileversion/`](fileversion/README.md)（含 [`host/`](fileversion/host/README.md)） | 为 agent 编辑的文件做版本管理：托管目录树的每一个已提交版本、经单一服务的崩溃一致写入、切换、恢复，以及一个受限的暂存区。6.9 万 + 1.3 万行，`host` 以下只依赖标准库。设计：[FILEVERSION-DESIGN.md](docs/FILEVERSION-DESIGN.md) | 8.2 万 |
| [`writer/`](writer/README.md) | 建在内核上的写作 agent：一个 TUI，先收集资料，由你批准大纲，再逐节写稿与审校；每篇文章的对话、证据和进度都在磁盘上，中断后可继续。设计：[WRITER-DESIGN.md](docs/WRITER-DESIGN.md) | 1.1 万 |
| [`codemode/`](docs/CODEMODE-DESIGN.md) | 让模型用 JavaScript 一次性操作多个工具，而不是逐个调用；子进程执行器把每次运行隔离在一个 cgroup v2 叶子里。 | 0.9 万 |
| [`harness/`](harness/) | 把内核接起来的编码助手 TUI 参考应用；它是业务层，不属于 runtime。 | 0.7 万 |
| [`mcp/`](docs/MCP-DESIGN.md) | MCP 客户端桥：远端 MCP server 变成注册表里的工具。 | 0.1 万 |
| [`toolsearch/`](docs/TOOLSEARCH-DESIGN.md) | 在很大的工具注册表上做搜索，模型只看到需要的工具，而不是全部。 | 0.1 万 |
| [`agenttest/`](agenttest/) | 确定性的公开测试替身：脚本化 provider 与录制/回放。 | 0.2 万 |
| [`agenttool/`](agenttool/) | 把子 Agent 包成一个 Tool。 | 0.01 万 |
| [`skills/`](docs/SKILLS-DESIGN.md) | 把一个 SKILL.md 目录加载成一个分发器工具。 | 0.06 万 |
| [`codexauth/`](codexauth/) | Codex 订阅 provider 的登录与令牌刷新。 | 0.06 万 |
| [`modelmeta/`](modelmeta/) | 模型元数据快照及更新它的工具。 | 0.07 万 |
| [`examples/`](examples/) | 上述每一项的可运行入口。 | 0.5 万 |

最大的两个卫星是这个仓库存在的理由。**fileversion** 给一个会编辑文件的 agent 提供编辑器用户习以为常的保证：一次写入要么完整落地要么不发生，一次崩溃留下的是下次启动能无歧义分类的状态，每个文件的每个版本之后都可寻址。**writer** 是内核之上一个完整的 agent 产品——证明这些构件能组合成一个人真正使用的东西。

## 10 分钟流式快速开始

这是基于 checkout 的快速开始。它会调用真实的 OpenAI-compatible API，可能产生供应商费用。

```sh
git clone https://github.com/dailz1/go-agent.git
cd go-agent
export OPENAI_API_KEY='...'
# OPENAI_BASE_URL and OPENAI_MODEL are optional.
go run ./examples/quickstart
```

应能在 stdout 看到流式文本，最后看到终态状态行。必须设置 `OPENAI_API_KEY`；`OPENAI_BASE_URL` 和 `OPENAI_MODEL` 用于选择兼容端点和模型。可以请求普通回答，或明确要求使用 demo tool。模型没有选择该工具不代表失败。

## 作为消费者安装

此流程和 checkout 快速开始分开；请在自己的 Go module 中执行：

```sh
go get github.com/dailz1/go-agent@latest
```

module path 是 `github.com/dailz1/go-agent`，本仓库要求 Go 1.26.1。将示例中的小构件复制到自己的 `main.go`；仓库相对路径 `./examples/quickstart` 不是消费者 module 的命令。

## 核心概念

- **Agent** 执行模型/工具循环，可流式输出事件或返回完成结果。
- **Provider** 是模型边界。可接入 OpenAI-compatible provider 或确定性的 test double。可通过 `WithProviders` 注入备选 provider，并用 `SetThreadConfig` 在线程中途切换（provider+model 对按记录原子切换，下一轮顶部生效）；适配器同步返回的流前建立错误会进入循环层重试（openai 与 glm 如此）。
- **Tool** 暴露 JSON schema，并返回模型可见的 soft error 或 Go hard error。
- **Event** 暴露文本增量、工具调用/结果、重试、压缩和终态结果，不引入 hook chain。
- **Store** 为带 `WithThread` 的 `Run`/`RunStream` 与 `ResumeThread` 持久化显式 thread；不带 `WithThread` 时即使配置了 Store 也是一次性运行。

## 停止并改向持久线程

仅取消 context 会保留 incomplete、可恢复的 run。要放弃它，先取消 context，等待调用/iterator 及其 owned tools 退出，再用新的有界 context 调 `SettleThread(ctx, token)`。从 `RunInterruptedError.Settlement` 保存原 `SettlementToken{ThreadID, RunID, ExpectedHead}`；early-break 和匿名 stream 应配置 `WithRunExitFn`。同步退出回调在 **ownership release 之前**运行：仅保存值，不重入线程操作；并发运行时由宿主同步回调。

结算只写一条 `run_cancelled`，把未提交工具调用配成 outcome-unknown 结果，不重跑工具、不产生 Done、不撤销外部副作用。写入结果不确定时使用**同一 token**重试；过期 token 不能取消后继 run。`SettlementTarget` 是崩溃后供**新的显式恢复决策**使用的只读检查，不可用来刷新旧取消请求。

结算后，`ResumeThread` 返回 `Cancelled=true`、独立深拷贝的 canonical `History`、零值 `Message` 与执行统计，不执行、不写日志。正常 Done 仍返回 `ErrNothingToResume`。通过带 `WithThread` 的 `Run` 或 `RunStream` 提交下一输入；停止与接受输入分别持久确认，不是原子改向。父结算非递归：宿主收集子 token，先结算子再结算父。

升级说明：调用者须检查成功 Resume 的 `RunResult.Cancelled`；`RunInterruptedError` 新增 `Settlement`。自定义 Store 必须支持 Schema 2。新取消记录和 checkpoint 使用 Schema 2（checkpoint 另带 `codec_version:2`）；旧日志无需迁移仍可读取，但旧二进制不能读取新格式。七种事件与非持久 history 入口不变。

## 工具执行 hook 与落盘确认

`agent.WithToolExecutionHook` 安装一个同步回调，内核在两个固定时机调用它：Pre 在获准的工具执行前，Post 在工具执行返回后。装了它即强制串行派发，`WithToolConcurrency` 配置更高也按串行；不新增事件、不写会话日志，七种事件不变。Pre 拒绝的文字以 soft error result 交给模型；Post 不能改写已返回的结果。回调只看到本 Agent 直接派发的工具：codemode 脚本内调用、`agenttool` 包装的 child agent、以及工具返回后仍在运行的后台副作用都不在覆盖范围内。

`(*store.JSONLStore).SyncThreadRecord` 确认一条已追加的记录确实落盘。它不追加任何记录：在 `want.Seq` 位置比对记录（ID、Kind、Schema、Payload），线程或记录缺失按错误返回且不创建，内容不符返回 `ErrRecordMismatch`，然后同步线程文件及其父目录。`Store` 接口不变，该方法只存在于 `*JSONLStore`；没有该方法的后端不得解冻已结算改向的线程，也不得出箱清除排队的切换通知。

## 可选的工具与审批观察

quickstart 包含一个简单的 echo tool。请明确要求使用它，但将模型的工具选择视为 best-effort 的手工观察。要获得确定性的 allow/reject 行为，请运行：

```sh
go run ./examples/approval
go test ./examples/approval -count=1
```

未安装 approval callback 时，带 `RequiresApproval` 的工具会被拒绝。审批不是 sandbox：没有合适的策略边界时，不要把 shell 或文件系统工具复制到生产环境。

## Codex 订阅 Provider

`llm/codex` 显式注入 OAuth `auth.Source`；[codexauth](codexauth/README.md)
提供独立文件存储及浏览器/SSH 转发登录：
`go run ./examples/codexauth login`。不会写官方 CLI 的
`~/.codex/auth.json`。originator 默认 `go_agent`，官方兼容标识必须显式
启用。即使 `WithMaxTokens` 为正数，Codex 也省略输出上限字段，因此
**不保证输出低于配置值**。不会回退到按 API-key 计费的请求。
真实服务验收与确定性协议测试分开。

录制 v4 保留 `APIError.NonRetryable` 及 Codex/auth 错误链，并新增
`stream_incomplete`/`unexpected_eof` 错误类别；新 reader 继续严格兼容
v1/v2/v3。APIError 新增字段要求外部无字段名的结构体字面量同步调整。

## 编码助手 harness

[harness 应用](harness/README.md) 是同 module 的卫星，消费内核公开 API。**M1 已完成：**终端编码助手可端到端使用——流式聊天（推理可见）、逐次审批的代码/shell 工具、可取消改向的持久会话、逐次写入的快照恢复。运行 `go run ./harness/cmd/go-agent --help`；非 TTY 启动打印帮助后成功退出。终端中按 harness README 快速上手传 `--provider`、`--base-url`、`--model` 与 `--api-key-env`；空闲时按 `Esc` 或 `Ctrl+C` 退出。MCP 桥接、agenttool 委派与会话中途换模型推迟到 M2。

[M1 契约](harness/DESIGN.md) 覆盖 Linux-first 流式聊天、代码/shell 工具、审批、持久会话、取消改向和 edit/write 快照。MCP、agenttool、模型切换和全工作区快照延后。UI 依赖不进入 stdlib-only 内核编译闭包。`examples/agentcli` 保留演示身份；应用入口为 `harness/cmd/go-agent`。

[skills 卫星](skills/README.md) 是 stdlib-only 的技能目录加载器：把技能目录（每个子目录一个 `SKILL.md`）变成单个分发工具——模型在工具描述里看到目录，按需通过 `skills.Load` + `Set.Tool()` 加载技能正文；刷新 = 重新 `Load` + `Registry.Replace`。

[fileversion 卫星](fileversion/README.md) 是分成两个包的文件版本层。[`fileversion`](fileversion/README.md) 是存储核心及其上层：content-addressed object store, checksummed node log, lines, descriptions, quota and reachability reclamation, bounded diff，再加上工作区事务、版本切换、通知出箱、程序适配器契约、恢复、受限暂存区及其能力探测——只依赖标准库。[`fileversion/host`](fileversion/host/README.md) 是面向 agent 的一半：持有会话库、受管运行、冻结的工具登记、审批与五个面向模型的工具。参考接线见 [examples/fileversion](examples/fileversion/README.md)。

## 示例

gallery 按学习路径排序。所有测试均为确定性且不访问网络；标记为 **manual** 的项目需要其说明的外部依赖。

| 需求 | 示例 | 覆盖 / 运行方式 |
| --- | --- | --- |
| 从流式和一个工具开始 | [quickstart](examples/quickstart) | **manual**：设置 API key 后运行 `go run ./examples/quickstart` |
| 理解审批 gate | [approval](examples/approval) | 确定性：`go test ./examples/approval -count=1` |
| 构建交互式、持久化 CLI | [agentcli](examples/agentcli) | **manual**：设置 API key；支持 `--resume` |
| 恢复持久化 thread | [resume](examples/resume) | 确定性：`go test ./examples/resume -count=1` |
| 并发执行同一响应中的工具 | [parallel](examples/parallel) | 确定性：`go test ./examples/parallel -count=1` |
| 包装 provider 或 tool | [middleware](examples/middleware) | 确定性：`go test ./examples/middleware -count=1` |
| 无网络测试 agent | [testdouble](examples/testdouble) | 确定性：`go test ./examples/testdouble -count=1` |
| 委派给 child agent | [agenttool](examples/agenttool) | 确定性：`go test ./examples/agenttool -count=1` |
| bridge MCP tools | [MCP bridge 指南](mcp/README.md) | **manual/reference**：参见其中的 transport 和 lifecycle 要求 |

完整 gallery 的编译和行为 gate：`go test ./examples/... -count=1`。

## 将 Agent 作为工具

`agenttool.New` 将预先构造的 child 适配为普通的 parent registry 工具。parent 决定何时委派以及 outer call 是否需要审批；child 保持自己的 provider、registry 和 options。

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

每个返回的 adapter 只串行化自己的调用，并为每次调用执行一次无状态的 child `Run`。围绕同一 child 分别创建的 adapter 不会互锁。child event、session、Store thread ID 和 history 都不会转发；错误输入、child 截断和无文本输出是 soft tool result，child `Run` 与 context error 仍是 hard error。

## MCP bridge

`mcpbridge` package 是 client-only、tools-only 的 bridge。创建官方 SDK transport，将其连接到一个新建且未发布的 registry，并只在连接成功后发布该 registry：

```go
registry := tool.NewRegistry()
bridge, err := mcpbridge.Connect(ctx, registry, transport, mcpbridge.Config{
    Namespace: "docs",
})
if err != nil { return err }
defer bridge.Close()
```

使用前请阅读 [MCP bridge 指南](mcp/README.md)。特别是，在 `Close` 前必须 cancel 并 join 所有进行中的 agent 调用；工具执行期间并发 Close 不受支持。

## Codemode

通过 `codemode.Connect(ctx, source, exposed, cfg)` 接入 [codemode](codemode/README.md)，再把 `exposed` registry 交给 agent。业务工具留在 `source`，模型通过 `run_code` 和宿主桥调用它们。

`run_code` 的常驻声明默认与后台 `wait_code`（启用时）共享 8192 runes。内置 JavaScript 后端会标出省略数；脚本用 `searchTools(query, limit?)` 搜索或用 `listTools()` 分页找工具，再用 `describeTool(name)` 查完整声明，照常通过 `tools["name"] ({…})` 调用。`searchTools` 和 `describeTool` 的字符串参数须为平字符串：Goja 的拼接表示（常见于用 `+` 拼出且超过 32 个 UTF-16 单元的值）在读取前即被拒收，抛 `args_invalid`。脚本搜索与直连 toolsearch 共用 `internal/bm25`；直连装载不会改变已接纳脚本的目录。`WithToolFilter` 仍限制发现和调用，`Refresh` 只让后续脚本看到目录变更。固定说明装不下时请调高 `DescriptionBudget`；legacy 执行器超限时可用 `WithToolFilter` 筛选目录或调高 `DescriptionBudget`；Linux 子进程后端须与 guest 二进制同版升级。

**只接 toolsearch**：适合代码能力较弱的模型、少量逐次审批的直连调用，无需脚本沙箱。**只接 codemode**：适合能写代码的模型，在脚本里批量调用、循环或筛选结果，减少 token 开销。**两者都接**：少量高频工具保留直连，长尾交给脚本。两条搜索路径共用 `internal/bm25`，在候选集合和双方都接受的查询相同时，排名一致。

## 生产检查表

- 显式设置实际模型、context window 大小和 `WithMaxIter`。
- 选择 Store thread 所有权；需要恢复时保留 thread ID。
- 用自己的 metrics/logging policy 记录 provider error、usage、retry 和 event。
- 用 approval gate 保护有副作用的工具，并让每个工具遵守 context cancellation。
- 使用 `agenttest` script 和 tool double 编写确定性测试。
- 审阅 [docs/DESIGN.md](docs/DESIGN.md) 中的公开契约。

## 限制

本 runtime 有意不提供 routing graph、agent pool、共享 child session、嵌套 child-event 转发或自动委派。`agenttool` 每次调用只执行一次 child `Run`。

MCP bridge 是 client-only、tools-only。它使用静态发现（没有 refresh 或 unregister），不提供 retry/redial、per-tool timeout、shared session、server mode、resources、prompts、sampling、roots、logging、elicitation UI、OAuth policy、automatic installation 或 network discovery。input-required continuation 会得到 soft unsupported result；非文本远端内容会表示为 placeholder 加 live-event Data，而 history 和 Store 只保留文本。完整的 schema/result/approval 边界见 [mcp/README.md](mcp/README.md)。

## 项目状态与贡献

最新发布为 [v0.3.0](https://github.com/dailz1/go-agent/releases/tag/v0.3.0)，项目采用 [MIT 许可证](LICENSE)。CI 在每次 push 到 `main` 时自动运行验证电池与内核闭包守卫。在独立规划的 v1.0 之前 API 仍可能演进；贡献应保持 [docs/DESIGN.md](docs/DESIGN.md) 的契约，并确保测试为确定性的。
