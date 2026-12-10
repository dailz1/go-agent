# go-agent 设计文档

> 状态：v0.1（2026-09-10）
> 本文档是项目的设计契约：定位、目标、原则、路线图。改接口先改这里。

## 1. 项目定位

**go-agent 是一个可嵌入的 Go agent 运行时**：一个零依赖的库，负责把"大模型思考 → 调用工具 → 结果回填 → 继续思考"这个循环跑对、跑稳，让使用者在自己的进程里构建可靠的 AI agent。

与相邻事物的边界：

- **不是框架**：不提供编排图、工作流引擎、记忆系统——这些是上层或扩展包的事；
- **不是云服务**：与云托管 agent 运行时（Claude Managed Agents、Codex cloud 等）互补——它们跑在云上，我们跑在用户进程里；
- **不绑定模型厂商**：任何 OpenAI 兼容 API、GLM 均可即插即用；
- **不含入口程序**：内核没有 `package main`；`examples/` 目录下的演示客户端独立于内核，仅供演示与上手，不是库的一部分。

`harness/` 是同仓库、同 module 的交互式编码助手应用卫星，消费内核公开 API，不属于内核；契约见 [harness/DESIGN.md](../harness/DESIGN.md)。依赖仅从 harness 指向内核，终端 UI、审批策略、会话展示缓存和文件快照留在卫星内部。harness 可引入 Bubble Tea 等 UI 依赖，但 `agent`、`llm`、`store`、`tool` 的完整编译闭包仍为 stdlib-only，MCP SDK importer 边界不变；M1 不修改内核 API，恢复展示缺口由应用显式降级。

## 2. 设计目标

按优先级排列，冲突时后者让位于前者：

1. **稳定**：模型断流、工具崩溃、超长返回、任务失控——库必须兜住。该重试的重试，该截断的截断，该刹车的刹车。用户程序不能挂，花费不能失控。
2. **可替换**：换模型供应商、换工具实现，使用者的业务代码一行不改。
3. **小**：内核只放"不管做什么产品都必须有"的机制；"看产品而定"的能力放扩展包。`agent`、`llm`、`store`、`tool` 的完整依赖闭包不得含第三方 module；SDK source import 只允许出现在根 module 的 `mcp/` packages。CI 用 `go list -deps` 断言该闭包，并逐字节断言根 `go.mod` 直接 require `github.com/modelcontextprotocol/go-sdk v1.7.0`。`tool` schema codec/Registry 只使用标准库（JSON 工具限 `encoding/json`、`fmt`，cycle identity 可用 `reflect`），不引入 validator。
4. **好用**：四个核心概念（Agent / Provider / Tool / Event）即可上手；全程事件流可观测、可录制、可回放；出问题不用猜。
5. **留口子**：今天存储的每笔数据（完整对话、每次工具调用与结果）都为明天的功能（记忆、自进化、审计、训练数据导出）保持完整可取。今天多守的规矩，就是明天新功能的入场券；工具结果按截断策略后的轨迹保存，超长原文不保留（稳定目标的代价，截断时记 Warn 日志）。

## 3. 架构总览

```
┌─────────────────────────────────────────────┐
│ 使用者的应用（业务逻辑、system prompt、工具实现） │
├─────────────────────────────────────────────┤
│ go-agent 内核（本库）                          │
│  agent  自主循环 + 事件流 + 审批 + 重试      │
│  llm    消息模型 / 事件模型 / HTTP·SSE / 重试│
│  tool   工具接口 + 注册表                   │
├─────────────────────────────────────────────┤
│ 适配器：openai（兼容接口）/ glm（智谱，JWT）      │
│          openairesponses（Responses 协议）        │
└─────────────────────────────────────────────┘
```

核心契约（一旦发布不再轻易变更）：

| 契约 | 作用 |
|---|---|
| `llm.Provider` | 接入任意模型供应商 |
| `tool.Tool` | 注入任意能力（自研函数、MCP 工具、子 agent）；参数 schema 为递归 typed fields 加按名称排序的完整词汇 carrier。`agenttool` 是内核外的 satellite composition surface：固定 `input:string`，每次只 `Run` 一次子 Agent、只回传最终文本，不转发子事件；不改 Tool interface。remote bridge 将 SDK `map[string]any` canonical-marshal 后交 `ParameterSchema.UnmarshalJSON` 重建 presence state；fidelity 限 SDK decode surface，Registry 只作 typed graph structural checks、从不解释 carrier，whole-schema raw escape hatch 禁止。`Info()` 按注册时刻冻结入注册表（见 P2-5），`List` 只返回冻结副本，不再回调用户代码。 |
| `AgentEvent` 事件流 | canonical agent 行为的观测入口；观测 / UI / 审计 / 回放的唯一入口 |
| `RunOption` | `RunWithMaxIter` 支持 ephemeral 与 durable 的 Run／RunStream；`RunWithLLMOptions`、`RunWithSystemPrompt` 仅支持 ephemeral，组合限制与错误顺序见 P1 逐调用配置 |
| `Store`（建设中） | 会话持久化与崩溃恢复：`WithStore` 构造选项 + `Run`/`RunStream` 的 `WithThread` 逐调用选项路由到持久线程，提交点先落库后行动；WithThread 与 ephemeral 专属覆盖的冲突限制见 P1 |

现有事件类型：`text_delta` / `thinking_delta` / `tool_call` / `tool_result` / `retry` / `done` / `compaction`（与 OpenAI Agents SDK 等业界分类一致）。

## 4. 设计原则

三层归属与逐调用准入（issue #28，implemented）：

| 层级 | 身份与资源归属 | 修改通道 |
|---|---|---|
| Agent 实例 | provider 集合、registry、Store 句柄、logger、服务生命周期与策略默认值 | New 构造资源与策略，运行中通过显式控制入口修改 |
| Run 调用 | 线程路由与本次策略覆盖，不取得共享服务所有权 | Run／RunStream 的 RunOption 在入口选定配置 |
| Thread | 可重放日志、历史、持久配置、冻结的 system prompt 与 steering 队列 | WithThread 路由、SetThreadConfig 持久更新，轮首读取 |

Agent 不保存对话进度，Run 不修改构造策略；实例允许诊断缓存在锁保护下更新。宿主不得在 New 后修改保留的 options 数组与函数捕获状态，共享 provider、tool、compactor、回调与 Store 仍须遵守各自并发合同。关联公开符号为 New、WithProviders、WithStore；隔离验证见 `agent/run_options_concurrency_test.go`，子任务共享边界见 `agenttool/agenttool_concurrency_test.go`。

新 RunOption 须同时满足三条准入规则：不改变引擎资源归属；策略值可形成隔离配置视图，不能临时修改共享服务；涉及 durable 时明确恢复来源。每项选项填写“适用入口／默认来源／合并方式／生效点／恢复来源”五元组，具体定义集中在 P1 逐调用配置及恢复段。

- **Agent 构造契约（issue #27）。** `agent.New(provider, registry, opts...)` 要求位置参数 provider 和 registry 非 nil；检查在创建 Agent 默认配置、执行 opts 和归一数值之前完成。provider 为 nil 时 panic 值为 `"agent: nil provider"`，registry 为 nil 时为 `"agent: nil registry"`；两者均为 nil 时先报告 provider。检查使用直接 nil 比较，不检测 Provider 接口中携带的 nil 指针（typed-nil），调用方须保证具体实现可用，构造过程仍会调用其 `Name()`。无工具配置使用非 nil 空注册表 `tool.NewRegistry()`，nil registry 不表示关闭工具。`WithProviders` 中为 nil 的接口元素继续跳过，其他注册顺序和同名覆盖行为保持不变。
- **内核装机制，扩展包装策略。** 压缩算法、记忆整理、进化方法都是策略；存储接口、事件模型、截断边界都是机制。
- **观察用事件，改行为用包装。** 事件流只读；要改变行为就包装 `Tool` 或 `Provider`（中间件模式），不给 hook 随意改写流量的权限。
  - 包装器守则（P2-1）:
    - 观察型包装器默认透传完整 `ToolInfo`（名称、schema、`RequiresApproval`）。允许有意改名，但注册与广播都按包装体最终 `Info().Name`，注册名与模型可见名必须一致。
    - `Execute` 传递原 `ctx` 与 `args`；软错误 `ToolResult` 不得提升为 Go error，Go error 也不得降级为软结果；包装错误必须 `%w`，保持 `errors.Is/As` 对哨兵与 `*llm.APIError` 的识别（尤其不得吞 `ErrStreamingNotSupported`，否则非流回退与重试分类失效）。
    - Provider 包装器原样传递 messages/tools/options/usage 与外层、迭代内错误；流式包装器不得预先 range，保持 `iter.Seq2` 对消费者的惰性与早退安全（本守则约束的是 range 迭代器，不禁止适配器在 ChatStream 调用时同步完成建连）；限流许可横跨迭代器生命周期（自然结束与早退都要释放）。
    - 日志示例只记元数据（名称、ID、长度）或显式截断/脱敏载荷，不逐字复制 prompt/参数/结果。可运行示例见 `examples/middleware`。
    - `agenttool` 是行为包装器：原样传递 ctx；malformed input、子 Agent 截断或无最终文本是软 `ToolResult`，子 `Run` 的 Go error 必须 `%w` 硬传；外层与子层 approval 各自生效，禁止注入子事件。每个 `New` 返回的 adapter 用 context-aware 单槽 gate 串行其子 `Run`；同一 child 的多个 adapter 不互锁，调用方负责共享 Provider、Compactor、Store、Registry 与子 Tool 的并发安全。
- **ChatStream 建连两形态契约。** 适配器可选择在 ChatStream 调用时同步建连（eager），或推迟到首次 range（lazy）；建连/鉴权/非 2xx 等流前失败 SHOULD 以同步 error 返回，使循环层 pre-stream 重试覆盖它们（同步失败沿用既有策略；带内失败仅允许下列零交付例外）；迭代器 yield 的错误默认是终态；零交付时有两项例外：网络分类错误共享本轮传输重试额度与通知；分类超长沿既有反应式恢复处理。反应式恢复要求主 Provider 边界 `errors.Is(llm.ErrContextOverflow)` 确认分类超长，且本次请求尚未交付任何 chunk——"已交付"按本次调用收到的任何非 nil `llm.Chunk` 判断（typed-nil 指针、包装与未知 chunk 都算，chunk 与 error 同次返回按已有 chunk 处理，未映射为 chunk 的原始 SSE lifecycle 帧不算），不按原始 payload 是否含文字猜测；此时可在当前调用内走反应式恢复（契约见 P1「Provider 超长分类与反应式恢复」），强制交接顺序：消费循环内仅记录 started/原错误/失败请求基线估算 → 退出 range → 原 iterator 与全部同步包装器完成退出与资源释放（响应体关闭、许可释放）→ 复检取消 → 才允许持久化恢复标记、调用 Compactor 或发起下一次请求，其中任何后段不得在 yield 回调或尚未退出的 range 内启动（修订：评审 F4）；完成后尾部读流、解析或显式协议失败由适配器停止上报，父 ctx 取消优先，usage 只保留已收到部分；有效非空 finish 或 response.completed 才表示完成，usage-only 不算，缺完成的 EOF/`[DONE]` 返回包装后的 `llm.ErrStreamIncomplete`（GLM 同样检查）。其余中流错误照旧终止、永不重试。openai、glm、openairesponses 与 codex 四家仓内适配器固定 eager（codex 的 OAuth 解析与一次性 401 恢复随同步建连完成）；lazy 形态仍是对第三方 Provider 实现开放的合法选择。eager 形态下 ChatStream 成功返回即持有打开的响应体：调用方必须 range 至完成或早退（早退安全），或取消 ctx；推迟首次 range 会持续占用连接并消耗客户端超时预算，从不 range 且不取消会悬挂连接与看门狗 goroutine。
- **ToolResult 三通道契约。** `tool.ToolResult` 的 `Content` 是模型可见文本；`Images` 是模型可见图片（`tool.Image{URL}` 或 `{MIMEType, Data}`，可并存多张）；`Data` 是调用方 UI/结构化载荷、从不发给模型。`NewTextResult`/`NewDataResult` 语义不变，新增 `NewImageResult(content, images...)`。模型侧块 `llm.ToolResultBlock` 相应增加可选 `Images []llm.ImageBlock`（`json:"images,omitempty"`）——零值时 JSON 字节与现状逐字节一致。
- **流是执行原语，同步执行是衍生物。** 只维护一条模型/工具执行路径，`Run` 与恢复 active run 的 `ResumeThread` 是事件流的归并。`SettleThread` 是持久生命周期控制操作；`ResumeThread` 在最后一个 run 已 cancelled 时只读取终态快照，不执行循环，不制造 DoneEvent。
- **默认安全。** 危险工具须审批；工具 panic 不外泄；结果截断；预算可设。
- **每步可靠胜过整体聪明。** 每步 95% 可靠，连跑 10 步只剩 60%（误差复利）。内核的每一分投入都优先花在"每一步更可靠"上。
- **内核不变小、不变胖，只变稳。** Tool schema codec 以 nullable null-first、空值归一和 presence state 作确定性投影；`Properties`/`Items`/AP-schema/composition 的 active-stack cycle 失败关闭。carrier 是有序 `SchemaKeyword` 值，保留非 typed keyword，自己的 raw-JSON 路径拒绝重复键，但绝不解释其 JSON Schema 语义；whole-schema raw escape hatch 禁止。adapter 不得静默降级 schema。remote MCP 的 fidelity 限 SDK decode surface（duplicate key、encounter order 和精确 numeric token 已在 SDK 边界丢失），本地 agenttest v2 raw parser 保持 token 严格。

  外部 keyed construction 的语义：

  | 构造值 | presence / wire 语义 |
  |---|---|
  | `BooleanSchema != nil` | bare boolean schema（`true`/`false`） |
  | `Ref != ""` / `Ref == ""` | 前者输出 `$ref`；后者在无 codec state 时 absent |
  | `Type != ""` / `Type == ""` | 前者输出 type；后者在无 codec state 时维持旧模型零值 wire 行为 |
  | `Nullable:true`、非空 `Properties`、`Items`、AP、composition、carrier | presence；空容器按 omission 处理 |

  `UnmarshalJSON` 是唯一产生 explicit-empty type/description/`$ref` 等 pathological exact-presence state 的路径。

  事件交付契约：七种 sealed 事件是单消费者、同步、单播投递（`iter.Seq2`，break 即停止投递），首次 delta 前允许 Retry 与 Compaction 按实际请求顺序交错；随后 delta* → TC 连续批 → TR 配对批 →（下一轮或）Done（issue #18，2026-11-20：Compaction 由轮内至多一次放宽为多次——主动压缩与各次恢复压缩各自交付 CompactionEvent，多次之后才是成功回复的 delta/TC/TR/Done；RetryEvent 仍专属传输重试，包含零交付带内网络重试，不表示恢复压缩；已交付 chunk 的超长半条流永不续接或拼接，恢复只出现在下一次 Resume 的新流中）；durable-before-visible（事件到达即状态可回放）；DoneEvent 只保证投递给完整消费流，`DoneEvent.History` 是权威快照；唯一 precommit 例外是 maxIter 终端 skip 批（break 只停投递，线程已 closed）。完整逐事件契约表见 docs/EVENT-CONTRACT.md。

## 5. 路线图

### P0 结构统一（已完成 2026-09-10）
- 合并 Run/RunStream 为单一执行路径（`Run` = 事件流归并）
- 修复 OpenAI 流式重复 `DoneChunk`
- 事件与完整 history：Text/Thinking/ToolCall/ToolResult events 提供实时观察；同一成功 Done 中的 maxIter 工具请求按 declaration order 发出连续 ToolCallEvent，并各有一条 iteration-limit soft-error ToolResultEvent。`DoneEvent.History` / `RunResult.History` 是完整、无损的权威 history snapshot；因为 Responses `ReasoningItemChunk` 当前不映射为 AgentEvent，consumer 不得仅靠增量 events 重建含 reasoning items 的 assistant，必须在 Done 时以该 snapshot reconciliation。普通 Chat-only history 可作 event-only diagnostic fold，但不是通用完整-history 契约。

### P1 运行时安全
- 逐调用配置（issue #28，implemented）：`RunWithMaxIter(n int) RunOption`、`RunWithLLMOptions(opts ...llm.Option) RunOption`、`RunWithSystemPrompt(prompt string) RunOption` 与 `WithThread(threadID string) RunOption` 共用 `newRunConfig`，Run 与 RunStream 仍进入同一执行循环。配置用 thread、maxIter、llmOpts、systemPrompt 各自的 set 标记区分未传与显式空值，选项按顺序应用后统一归一；WithThread、预算与 prompt 重复时后者胜，LLM options 重复时最后一批替换此前整批，空批次也表示显式设置。

  | 选项 | 适用入口 | 默认来源 | 合并方式 | 生效点 | 恢复来源 |
  |---|---|---|---|---|---|
  | RunWithMaxIter | Run／RunStream 的 ephemeral 与 durable | 未传继承构造值；构造未设为 25 | 整值替换后归一；构造及运行的无效值 `<1` 均静默归一为 25 | 调用入口 | 不落日志；Resume 使用当前构造值 |
  | RunWithLLMOptions | ephemeral Run／RunStream | 构造 LLM options | 最后一批替换前批，再追加至构造批次，同字段后者胜；空批次保留构造参数 | 入口选定批次，每轮求值并冻结请求 | 不进入 durable |
  | RunWithSystemPrompt | ephemeral Run／RunStream | 构造 system prompt | 整值替换，后者胜；空串产生显式的 `llm.SystemMessage("")` | 调用入口 | 不进入 durable |

  WithThread 空串生成线程、非空指定线程，缺省时即使配置 Store 也零访问；持久线程 system prompt 从初始日志冻结，SetThreadConfig 负责持久配置。当前日志没有一次性执行配置快照，无法确定中断后是否延续 LLM 参数与 prompt 覆盖，因此这两项与任何 WithThread 组合都同步返回 `ErrRunOptionConflict`，空批次和空 prompt 同样冲突。验证顺序固定为 ErrNoStore、ErrRunOptionConflict、生成线程或 validateThreadID，失败返回 nil result／sequence，尚未访问 Store 或 provider。RunOption 在入口确定，线程配置与请求冻结的后续时点见“运行中控制面”；覆盖、空值与同步错误验证见 `agent/run_options_test.go`，公开请求验证见 `agent/run_options_external_test.go`。

- 工具结果截断：按有效窗口占比设上限（约 30% 规则，W 见「模型上下文窗口声明与有效窗口」），掐头留尾，入库前执行（已落地，见 §7）
- 模型上下文窗口声明与有效窗口（issue #17，2026-11-20）：上下文窗口资料由宿主经 Provider 提供，内核只查询、不维护模型目录、不做探测。`llm` 定义可选接口 `ContextWindowProvider interface { ContextWindow(model string) (int, bool) }`（实现时定稿命名）：主 `Provider` 接口不扩展，未实现该接口的 Provider 合法。四个仓内适配器以各自构造选项登记多模型窗口映射（构造时拷贝、后写覆盖、非正数视为未登记）；模型名匹配策略（精确、别名、快照家族）归适配器所有，内核不做任何名字归一。第三方 Provider 用 `llm` 提供的包装 helper 携带同一接口；普通包装器若不转发该接口，则该 Provider 的声明失效（退回构造值，不报错）。每轮顶部在配置投影解析与 provider 解析之后、压缩之前查询一次：线程生效 provider 实现接口且 `ContextWindow(生效模型)` 返回真 → 声明窗口 M；否则未声明。有效窗口 W = min(构造值 C, M)，未声明时 W = C 并记一条可见日志（含 provider 与模型名；频率控制为实现细节）。W 是本轮所有预算推导的唯一窗口来源，逐轮重算、轮内固定：全部 retry attempt 与非流式回退复用同一 W，从不写回 Agent 共享字段；线程切换与 checkpoint 吸收的新配置只在下一轮顶部生效。反应式恢复同样不改写 W（issue #18，2026-11-20）：恢复目标 B 自 min(W, 压缩目标 T, 被拒历史估算 H[, 上次恢复目标 Bprev]) × 75% 向下取整派生，只是传给 Compactor 的更紧目标，不写回窗口、不写回共享字段（推导与进展判据见 P1「Provider 超长分类与反应式恢复」）。
- 默认模型的未声明窗口警告归因（issue #23）：`llm` 新增独立可选接口 `DefaultModelReporter interface { DefaultModelName() string }`，不扩展 `Provider` 或 `ContextWindowProvider`。该接口只报告未显式配置模型时供诊断使用的默认模型名称；空返回表示无法报告名称。实现须支持并发调用且不执行 I/O。四个仓内适配器分别返回各自构造默认模型，允许为空，不做名称归一。
  - 当轮未取得有效窗口声明且模型选择值为空时，内核可从当轮 Provider 查询该接口，以返回名称填入未声明窗口 Warn 的 `model` 属性及去重键；接口缺失或返回空字符串时，保留 `model=""`。选择值非空或已取得有效声明时，不查询该接口。诊断能力与窗口能力相互独立，没有窗口能力的 Provider 也可报告诊断名称。
  - 原始模型选择值仍原样传入 `ContextWindow`。诊断名称不得用于再次查询窗口、构造请求、修改 options、用量身份或持久记录；窗口和请求各自沿用既有默认模型解析。警告按同一 Agent 实例内的 provider 名称与最终警告模型名称组合去重；默认 A 与显式 A 共用一项，默认 A 与显式 B 分别计数。
  - `modelmeta.Catalog.Guard` 显式转发此诊断能力，目录过期不影响名称报告；底层不支持时返回空字符串。`llm.WithContextWindows` 实际创建的包装器仅保留 Provider 与精确窗口查询能力，不转发诊断能力，字面量空键的声明语义不变；空表或全部过滤后直接返回原 Provider 的路径保持原对象能力。其他包装器未转发时按接口缺失退化。
- 用量锚定预算（issue #19，2026-11-20）：主动预算以估算 token 数与有效窗口 W 比较。有有效用量锚点时，估算值等于该次主请求的 InputTokens + OutputTokens，加上锚点之后消息的 rune 增量；没有有效锚点时，沿用 estimateRunes(history) 的数值。两种估算都不保证请求一定能被 Provider 接受。反应式恢复的 B、H 和 Bprev 仍按既有 rune 规则推导，不改为混合估算。
- 历史预算管理：`Compactor` 策略接口 + 最简实现；`Compact` 调用面携带当轮生效 provider 与请求 options：循环内由内核自线程配置投影解析注入（线程热切换 provider 后，摘要压缩跟随新 provider 与线程生效模型）；手动调用者显式传参，摘要策略对 nil provider 走既有类型化错误并按非致命路径降级。对应 Go 契约：`Compactor.Compact(ctx context.Context, history []llm.Message, budget CompactionBudget, provider llm.Provider, opts []llm.Option) (CompactionResult, error)`；`NewSummarizationCompactor()` 不再收 provider 参数。压缩单位是"消息组"（工具调用与其结果不可拆分，system 不可动）。输入隔离契约（issue #9，2026-11-18）：循环内调用时 `Compact` 收到内核 history 的深拷贝，实现可自由修改与持有，改动不回流运行态；system 前缀校验对内核持有的原始 history 进行，改写必被拒收（Warn 后按非致命路径继续）；`Changed=true` 采纳时内核对 `result.History` 深拷贝后替换运行态，实现返回的内存不被内核继续持有；内核无法深拷贝的块类型（克隆白名单外，含用户嵌入内建块的自定义类型）不再可能出现在循环内压缩输入中（issue #25 入口校验保证运行历史仅含内建块）；出现于压缩器结果则拒收该结果（同校验失败路径，不采纳不写 checkpoint；拒收判定先于 durable 路径的 JSON 规范化、按压缩器原始返回值执行，与恢复路径同序，2026-11-27 修复，见 issue #33）（已落地，见 §7）。压缩链（CompactorChain）对每个候选结果在采纳前施加与最终结果一致的结构校验（分区合法、system 前缀与当前运行态逐字节一致、且不含克隆白名单外的块类型——复用 validateCompacted 与克隆白名单），校验失败的候选记录为策略错误并继续后续阶段，不采纳、也不因它触发预算提前退出（issue #13，2026-11-18）；采纳时对候选深拷贝，链内已采纳历史不与策略保留的内存共享可变数据；`Changed=false` 的候选是无操作声明，一律不替换运行态；`Changed=true` 且 History 为空按异常记录诊断后跳过。链在阶段边界处理取消与诊断（issue #14，2026-11-18）：每个阶段调用前后检查真实 `ctx.Err()`，阶段输入拷贝后复检一次；确认取消立即返回 `(result, ctx.Err())`，不再调用后续阶段。真实 `ctx.Err()` 的优先级高于阶段返回的错误——阶段自身报告的取消类错误（如阶段内部自有超时上下文的 DeadlineExceeded）在真实上下文存活时按普通策略错误处理，后续阶段照常运行；调用者取消期间阶段报告的同哨兵错误不会掩盖调用者自身的取消错误。嵌套链的 `CompactionResult.Errors` 在每次阶段返回后无条件并入外层结果，与候选采纳决策无关；阶段返回的错误若与该阶段候选已记录的是同一错误对象则不重复记录——按对象同一性判定而非 errors.Is 语义包含（join 或包裹的私有超时会部分命中哨兵但携带独立原因，独立原因必须保留）；嵌套链的 `CompactionResult.Errors` 在每次阶段返回后无条件并入外层结果，与候选采纳决策无关；阶段返回的错误若与该阶段候选已记录的是同一错误对象则不重复记录——按对象同一性判定（sameErrorObject，不可比较的错误类型无法判定同一性时两条都保留，不因比较技术性丢弃诊断），而 errors.Is 语义包含不用于去重（join 或包裹的私有超时会部分命中哨兵但携带独立原因，独立原因必须保留）。调用者自身的取消记录仅在候选显式标记 `RecordedContextCancellation`（本包边界检查置位）且返回了同一错误对象时去重；成功阶段的同哨兵私有诊断不代替调用者自身的取消记录。调用者自身的取消记录仅在候选显式标记 `RecordedContextCancellation`（本包边界检查置位）且返回了同一错误对象时去重；阶段自身的返回错误仅在候选以 `ReturnedError` 显式声明该错误时去重——同哨兵的两次私有尝试是不同事件，都保留。预算内的提前返回同样检查取消。采纳门之后、最终返回前再查一次真实 `ctx.Err()`，门内取消走取消路径。普通策略错误与超预算哨兵的阶段边界语义不变；压缩失败不终止运行、下一轮重试的契约不变。主动压缩的触发线为有效窗口 W × threshold%，启用逐轮环境上下文时再取 canonicalCap 上限（issue #17）。内核以混合估算 E 判断是否越线（P1「用量锚定预算」）；CompactionBudget.MaxRunes 仍表示 estimateRunes(candidate) 的上限，不表示 token 数（issue #19，2026-11-20）。无锚点时传入原目标 B；有锚点且 E > B 时传入 Q = min(B, R − 1, floor(R × B / E))，R 为当前完整 canonical history 的 rune 估算；计算须避免整数溢出，Q 非正时按压缩预算不足处理，该换算只是缩减目标、不承诺 token 精确等价。成功采纳 Changed=true 的替代历史时立即清除锚点，后续预算使用替代历史的 rune 估算，直至新的主请求报告有效用量；Changed=false 不更换历史或锚点。已消费 steering 的 carry 保留既有宽限：替代历史同时满足 min(W, Q + carry) 的 rune 上限与 min(W, B + carry) 的回退估算上限，无替换时以 E 检查 min(W, B + carry)；启用环境上下文时仍无条件检查 canonicalCap，不用 carry 放宽该上限。内建摘要压缩器构造的摘要请求受同一预算约束：待摘要 span 超出预算时按预算截断（掐头留尾加标记，记 Warn），保证摘要请求总量不超过 target。主动与反应式的降级条件不同（issue #18，2026-11-20）：主动压缩失败按既有非致命路径 Warn 后继续——彼时远端尚未拒绝；反应式恢复携带远端明确拒绝的证据，必须用同一 Compactor 在严格更小的恢复目标下取得强制进展，同一预算下的重压空操作不再合法：采纳判据为 `Hafter ≤ B` 且 `Hafter < Hbefore`（`Changed=true` 但同大小同样失败），重发前完整 outbound 的 estimateRunes 值还须严格小于被拒请求保存的 RejectedOutboundRunes（同一消息序列化 rune 口径，不使用随锚点失效而改变基准的混合 token 估算，issue #19）；恢复中的摘要请求自身再报超长按本次压缩器失败处理（blocked），不递归启动恢复器（契约见 P1「Provider 超长分类与反应式恢复」）。
- 用量锚点生命周期（issue #19，2026-11-20）：用量锚点属于一次运行及其线程重放投影，不写入 Agent 的共享可变字段。只采纳主请求成功结束、assistant 组装通过后的有效 Usage；持久线程须先确认携带该回复的记录落库。InputTokens 必须为正，计数不得为负，CachedTokens 不得大于 InputTokens，求和不得溢出；nil、全零或失败请求的用量不能建立锚点；缓存 token 已包含在 InputTokens 中，ReasoningTokens 不另加到 InputTokens + OutputTokens。锚点边界包含对应回复的完整 assistant 消息，之后新增的消息才按 rune 增量估算；后续请求未报告有效用量时，若请求身份未变，保留旧边界并累计其后的全部消息。压缩或任何历史替换都清除锚点，不从保留下来的旧 assistant 再找回锚点；摘要请求的 Usage 不参与主会话估算。当轮生效 provider/model 改变，或冻结 options、工具定义的指纹改变时，在预算判断前清除锚点；记录保存实际完成请求的冻结身份，不使用写入时吸收的新配置替换该身份。模型选项为空时，只允许同次调用内复用锚点，跨调用恢复回退 rune 估算；宿主在同名 provider/model 下更换不可见配置仍可能造成估算偏差。持久配置记录中的 provider/model 显式值与已有锚点不一致时，吸收和重放都清除该锚点，待提交工具轮中的候选锚点同样适用；即使队列中的 A→B→A 尚未发出 B 请求，也不恢复旧 A 锚点；旧请求 A 的回复记录排在 B 配置记录之后时仍记录其真实身份 A，但当前显式配置不匹配时不激活该锚点。带非 nil Thinking 的配置记录也清除已有和待提交的锚点，不区分同值写入；未形成持久记录的失败请求或宿主配置变化不构成日志中的失效证据，恢复时只按持久记录和当前请求身份判断，可能重新使用正文未变、身份再次匹配的测量值。
- 用量锚点身份补充（issue #19 评审修订）：provider 名称和模型选项允许为空，描述记录仍可重放；任一为空时，锚点只在同次调用内复用，跨调用恢复回退 rune 估算。首次从默认 provider 转为显式命名路由时，即使名称与模型相同，也清除已有及待提交的锚点，避免同名注册实例切换后复用旧测量。
- Provider 请求历史隔离（issue #12，2026-11-18）：
  - 主循环每次直接调用 `Provider.ChatStream` 或 `Provider.Chat` 前，均从当轮运行历史构造该次调用独立的消息副本。流式 `ChatStream` 与非流式回退 `Chat` 直接返回的可重试错误均进入同一重试循环，按既有次数和取消约束决定后续尝试；每次直接调用重新复制历史。重试和 `ErrStreamingNotSupported` 后的非流式回退均不复用曾交付给 Provider 的请求，也不把请求副本采纳回运行历史。此处仅纠正重试来源的描述，不改变实现或重试语义。
  - 重试延迟单次解析契约（issue #16，2026-11-18）：`RetryInfo.Delay` 与重试睡眠出自同一次解析（`llm.ResolveRetryDelay`：APIError.RetryAfter 优先、否则抖动抽取一次、按 ctx 截止时间封顶），播报值即实际等待的计划值，`llm.WaitForRetry` 为该解析加睡眠的兼容组合。`MaxRetries` 在选项构造器按 maxRetryCap=math.MaxInt−2 钳位（保护周边 +1 算术不溢出，不施加更小的政策上限）；`Backoff` 在浮点转时长前按 maxDelay 饱和。非流式回退的块合成（synthesizeChunks）覆盖全部 6 种块类型（指针形态，nil 指针跳过）。
  - 深拷贝先于该次 `roundContextOutbound` 构造。未启用环境上下文或 callback 返回空字符串时，返回的仍是本次副本；非空 overlay 仍仅存在于本次请求，不进入 history、事件、Store 或 checkpoint。环境快照仍逐次重新生成，Attempt、预算、截断和错误处理沿用逐轮运行环境上下文契约。
  - 完整隔离范围为 `*TextBlock`、`*ReasoningBlock`、`*ReasoningItemBlock`、`*ToolUseBlock`、`*ToolResultBlock`、`*ImageBlock` 的指针形态（2026-11-23 issue #24：marker 收紧为指针接收者，值形态不再满足密封接口）。消息与 Content 切片、块指针、工具调用 Input、推理条目 Summary、图片 Data，以及工具结果 Images 和逐图 Data 均与运行历史及其他调用分离。字符串按不可变值共享。保留现有复制器的空切片处理。2026-11-27 issue #25：RunWithHistory 与 RunStreamWithHistory 在入口校验导入历史的全部内容块，命中内置六型之外的类型即在进入运行循环前拒绝（errors.Is 判定 ErrForeignBlock，错误信息含消息序号、块序号与类型名），外来块不再透传。
  - 运行历史的内容块输入面为 RunWithHistory 与 RunStreamWithHistory 两入口：入口白名单校验与 clonableBlock 同源，非内置类型一律在运行开始前拒绝，运行循环与 Provider 边界不再见到外来块。其余入口结构上不产生外来块：Run/RunStream 与 steering 只接受字符串，持久线程回放经 Message.UnmarshalJSON 按 type 字段重建，外来具体类型不能存活。压缩边界处理相应调整（2026-11-27 issue #25）：运行历史经入口校验后不含外来块，循环内压缩不再做输入侧跳过；压缩器结果在采纳前先按原始返回值拒收外来块、再做 JSON 规范化（与恢复路径同序，防止线形与内置块相同的包装类型被规范化洗成内置类型后蒙混采纳，issue #33）；直接使用 Compactor 接口的调用方不经内核，自行负责其输入与结果。本条撤销此前“内核无法识别的外来块保留原类型继续传递”的容忍条款，属有意的行为变更：配自定义 provider 的自定义块场景不再受支持，需要扩展时应另行设计官方自定义内容通道。四家适配器的出站转换错误语义不变。
  - 内建摘要压缩器每次直接调用 Provider 时，也深拷贝它构造的摘要请求，使其中的 system 块与压缩输入、待采纳结果分离。自定义压缩器内部自行发起的 Provider 调用不由内核自动拦截。
  - 反应式恢复周期的每次 Provider 调用（主请求重发与摘要请求）同样获得独立深拷贝（issue #18，2026-11-20）；provider helper 不得在内部消化恢复相关失败，错误须原样返回恢复控制层分类处置，包装器守则的透传义务不变（尤其不得吞 `ErrStreamingNotSupported` 与 overflow 标记，见「ChatStream 建连两形态契约」）。
  - Provider 必须把消息、嵌套内容及工具定义视为只读，保留引用后亦不得修改；需要可变工作数据时由实现自行复制。内核复制是防御措施，不免除该义务。此保证针对内核拥有的请求消息，不保证 Provider 内部、自定义块、返回结果或外部直接调用 Provider 的代码自动具备并发安全，也不新增工具定义或 options 的逐调用深拷贝保证。
- 会话持久化 `Store`：**逐调用显式持久化**（`WithStore` 构造选项 + `Run`/`RunStream`（`WithThread`） / `ResumeThread` / `SettleThread` / `SettlementTarget` 线程入口；`WithThread` 三态语义：缺省=一次性运行、空串=内核生成新线程、非空=续接（首调即创建）既有线程；不带 `WithThread` 零开销：即使配置了 store 也不生成线程 ID、不触碰持久化路径，单一执行路径不变；`RunOption` 是与构造 `Option` 独立的逐调用选项类型，在 `newRunConfig` 归一——重复 `WithThread` 后者胜）。数据形状：线程 = 规范记录日志，生命周期记录链每条带稳定 `run_id` / `round_id`：
  - `run_started`：运行输入（逐字节保留，不规范化）+ 线程初始系统提示词（回放以落库为准，与重启后 `WithSystemPrompt` 配置无关，防止历史上下文被静默篡改）；
  - `round_declared`：**原子**轮次宣告——完整助手消息（文本/推理 + 全部有序工具调用），先落库再执行任何工具、先于审批回调；
  - `round_result`：普通可执行工具轮的单调用结果记录，schema=1；载荷为 `{run_id, round, index, result}`，`round` 与 `index` 均为零基，`result` 是先截断后的单个 role=tool 消息。记录 ID 为 `<run_id>-r<round>-<index>`。结果按声明索引形成连续前缀，必须匹配该槽位的调用 ID；先确认单结果记录落库，再 append history，再交付对应 `ToolResultEvent`。串行和并行共用这一结算顺序；并行仍在排空后结算，不按完成顺序保存或交付。
  - 普通持久工具轮在 settle 写边界、单结果序列化与 history 插入之前，通过 `deepCopyMessages` / `cloneImageBlocks` 隔离结果消息的嵌套可变数据，包含每张图片的 Data 字节；事件 Result 另行复制 Images、逐图 Data 和 live Data，与工具原结果及持久消息互不共享可变存储。构造侧隔离（issue #11，2026-11-18）：`llm.ToolResultMessage` 构造即对每张图片 Data 克隆（nil 保持 nil，空切片保持空），非持久运行的历史隔离由构造期承担；事件 Result 克隆升级为持久与非持久运行一律执行。消费者原地修改事件中的已有图片字节，不得影响单结果记录、history、轮末批记录或工具原结果；不能用轮末 `copyMessages` 代替此写边界隔离。
  - `round_committed`：轮关闭记录，仍保存按宣告顺序的全部模型可见结果（含成功、软失败与恢复合成结果），schema=1、载荷与固定 `-c<round>` ID 不变。已有 `round_result` 的位置必须与批结果一致；重放只追加一次完整 declaration/results。没有单结果记录的旧批提交继续有效。普通轮的单结果先截断后落库，history 与批结果使用同一份消息快照；maxIter terminal skip 和恢复补齐仍可直接写完整批结果。成功终态（无工具调用的回复、或 maxIter 截断）在 `DoneEvent` 发出前落库；`ToolResultBlock.Images` 为加性可选字段：旧日志解码不受影响，旧版本二进制读新日志会静默丢弃该字段（未知 JSON 字段），与 `ReasoningItemBlock.Summary` 的历史加法同一兼容等级。
  - `run_cancelled`：调用方明确放弃当前未终结 run 的终态，schema=2、固定 RunID 与 record ID。若仍有 open declaration，该单条记录同时保存全部声明调用的有序结果：已存在 `round_result` 的前缀原样保留，仅对未记录调用合成 outcome-unknown error；重放原子地追加完整 declaration/results 并关闭 run。没有 open declaration 时只关闭 run。已记录或已提交结果不改写；不追加假的 assistant 最终回复、不写 Done、不重执行工具、不回滚外部副作用。普通错误/ctx cancellation 不自动产生本记录。
  - `context_recovery`（issue #18，2026-11-20）：schema=4，恢复状态记录——只更新当前 run 当前逻辑轮的恢复投影，不携带对话消息；`provider/model/config_seq` 保存原失败请求的冻结身份与配置投影版本，`step` 只计同一 episode 的本类记录且从 0 连续（载荷与状态机见 docs/OVERFLOW-RECOVERY-DESIGN.md）；
  - `history_replaced`（issue #18，2026-11-20）：schema=4，原子历史替换记录——单条记录同时完成"以完整 History 替换 canonical history"与恢复状态推进（overflow 压缩的采纳与转 ready 在同一条记录内生效），是唯一提交单位，不得拆成必须同时成功的两条记录；所有成功采纳的主动压缩也经此写入口落库，再按需生成可选 checkpoint，"压缩结果只存 checkpoint"的旁路废除；`reason` ∈ `proactive_compaction` / `overflow_compaction` / `legacy_anchor`，`legacy_anchor` 用于把旧 v3 快照承载的压缩视图固定为规范起点（不要求变小）；两类记录只允许 active run、无 open declaration 且 RunID/round 匹配；
  - 用量边界元数据（issue #19，2026-11-20）：`round_declared`（含 terminal_text）与非截断 `agent_event` Done 记录增加请求身份、用量来源与 measured prefix 边界，使用 schema=5；`round_declared` 的 `context_measurement` 保存 nullable usage，Done 使用既有 Usage 字段并以 `usage_reported` 区分缺失和零值。边界按含冻结 system 前缀的 canonical history 计数，重放必须核对边界与记录位置一致；无有效用量也保留请求身份，避免跨 provider/model 延用旧锚点；截断 Done 不重复携带 measurement，复用先前 declaration 的记录；`run_closed` 仍使用 schema=2，关闭时不移动用量边界；不新增独立用量记录 kind；
  - 回复用量的配置来源（issue #19）：schema=5 的 declaration 与非截断 Done 的 `context_measurement` 必须携带 `capture_config_seq`（int64，无配置记录时为 -1）。它保存实际成功请求冻结的配置序号。激活新锚点时，该序号必须等于回复记录所在位置已折叠的配置序号；否则只保留回复和身份描述，不激活该次用量。每条 `config_changed` 都推进序号，包括相同值的更新。此规则让写入期间的 A→B→A 或 Thinking 更新在运行与重放时得到相同结果。checkpoint 不重复保存该字段，其锚点由规范日志重放核验。
  - 版本化事件信封：显式 DTO 编解码（sealed 接口直接 JSON 不可逆）；未知记录类型 / 信封版本 → 类型化兼容性错误，不静默忽略；
  - `round_result` 的首版使用 schema=1，不增加全局 schema 版本；旧记录、`round_committed`、`run_cancelled` 与 checkpoint 的既有 schema 不变。新 reader 对没有 `round_result` 的旧日志保持原行为。旧 agent 对尚未被完整 checkpoint 覆盖的新记录返回 `ErrIncompatibleLog`，不得忽略新结果继续运行；本次不提供向旧二进制降级写入。
  - 检查点是可重建加速器，定位在自身 Seq；携带 canonical history、线程冻结 system、run_active、run_id、last_round；issue #18（2026-11-20）起新增 nullable `recovery` 投影与显式 `config_seq`，压缩视图的规范载体是 `history_replaced` 记录，checkpoint 只复制投影。issue #19（2026-11-20）起新增 nullable `context_anchor` 投影，新写 checkpoint 使用 schema=5 与 `codec_version:5`；schema=1-4 快照仍可读，但旧快照须先确认其覆盖前缀不含比自身更新的 schema 记录（如 v4 快照前缀出现 schema=5 记录）才可按原语义采用，含此类记录必须全量重放，不得借旧快照隐藏恢复状态或用量边界语义；非空 `context_anchor` 必须能与 canonical 日志前缀重放结果对账，不一致的已支持快照回退全量重放；旧 v3 压缩视图仍先经 `legacy_anchor` 固定为规范历史再写入新回复记录（迁移规则见 docs/OVERFLOW-RECOVERY-DESIGN.md）。checkpoint 只在 active 且无 open declaration 的压缩边界写入，不在取消结算后新增快照。读取先校验记录与 payload 版本；未知未来版本返回类型化兼容错误，已支持版本的解码/结构校验失败经 `History(ctx, thread, fromSeq)` 全量回退。版本标记不得让旧 reader 通过新 checkpoint 绕过取消记录。日志仍全量保留，checkpoint 不是生命周期真相，也不承担文件系统回滚。
- 恢复语义：重放日志重建状态，**不向新流重放历史事件**（新消费者只看本次运行的事件）。中断轮 = 有 `round_declared` 无 `round_committed`：按宣告顺序保留已落库 `round_result` 的连续前缀，仅对其余未记录调用合成 role=tool、`IsError=true` 的"结果未知"消息，每个调用最终恰好一条结果；普通 Go 硬错误、ctx 取消、消费者中断与进程崩溃留下的 open declaration 均采用此规则。全部单结果已记录但轮未关闭时，补一条完整 `round_committed`，不制造 unknown。没有单结果的旧日志仍为全部调用补 unknown。恢复在再次请求模型前先保存完整的合并批结果并关闭该轮。maxIter 截断 = **确定未执行** → 合成"因达到迭代上限未执行"软结果（非"未知"）。绝不盲目重执行工具。悬挂输入：日志中未终结 run 存在时，`Run` / `RunStream`（`WithThread`）仍拒绝新输入（`ErrRunIncomplete`），不得以放宽此保护实现改向。调用方可选择 `ResumeThread` 继续原输入，也可在执行者已收敛后通过 `SettleThread(ctx, target SettlementToken)` 明确结算原 run 为 cancelled，再提交新输入；target 必须在原 session 释放 ownership 前绑定其 ThreadID、RunID 与最后确认的 durable head，不得在释放后从 Latest 选择当前 run。恢复 active run 时仍先修复结果配对、继续旧输入、不追加 user message；恢复最后一个已 cancelled 的 run 时只返回 `RunResult{Cancelled:true, ThreadID, History}` 与 nil error，不调用模型、工具、审批、overlay、退出回调或 compactor，不写日志，不产生事件。该结果 Message 与本次执行统计为零值，不代表旧任务成功或历史费用为零。此快照可重复读取，后续新 run_started 一旦提交便成为新的恢复目标。无记录、最后 run 为正常 Done/maxIter Done/兼容 KindError 时仍返回 `ErrNothingToResume`。旧日志中没有单结果的兼容 KindError 保持原重放行为；若 KindError 关闭含单结果的 open declaration，先保留已记录前缀并补齐其余 unknown，再关闭 run。崩溃先于终态落库的模型回复可能丢失并在恢复时重新生成（at-least-once，显式记录）；普通工具副作用完成后、对应 `round_result` 落库前仍存在如实报"结果未知"的窗口，不承诺外部副作用 exactly-once。结果记录已落地但尚未投递的调用，恢复同样保留其结果。日志存在活动恢复状态时（issue #18，2026-11-20），`ResumeThread` 在配置解析与 W 计算之后、普通压缩触发线之前先处理恢复投影：不检查普通触发线、不先 drain，按 pending/preparing/ready/dispatched 的持久状态强制缩小历史后再请求；恢复名额（每 episode 至多两个）与已保存的压缩结果跨崩溃、跨 Resume 保留，重启不重新获得名额，重放遇 preparing/dispatched 未确认完成状态时保守消耗剩余名额。状态机与载荷详见 docs/OVERFLOW-RECOVERY-DESIGN.md。
- 逐调用预算与恢复（issue #28，implemented）：maxIter 按模型轮计数，父子运行分别计数；预算不落日志，也不从已完成轮数扣减恢复预算。ResumeThread 使用当前 Agent 构造预算，未设置或无效时为 25；RunWithHistory 与 RunStreamWithHistory 同样使用构造值，三者均不增加 RunOption 入口。工具终局在全部 precommit 成功后仍关闭运行，恢复返回 ErrNothingToResume；截断 Done 写入失败时已提交的 skipped 结果保留，恢复以新的构造预算继续。恢复、历史入口与截断记录验证见 `agent/run_options_test.go`，父子预算透传见 `agenttool/run_options_test.go`。
- 消费者中途断开：普通可执行工具轮在 TC/TR delivery 中断时保持 incomplete/resumable；已交付 TR 对应的单结果必已保存，恢复保留该前缀，仅为未记录调用补 unknown。即使最后一个 TR 已交付，消费者在它上面 break 仍可能使轮尚未关闭；恢复只补完整轮关闭，不重复结果。唯一例外是已经完整 durable precommit 的 `maxIter` terminal skip batch：它在首个 terminal TC 前已写 declaration、all skipped results、commit、Done；consumer 在 TC 或 TR break 只停止该 consumer 的 delivery，thread 已 closed，`ResumeThread` 返回 `ErrNothingToResume`。普通 early-break 不自动结算，且没有 RunInterruptedError 可交付；配置 WithRunExitFn 后，内核在 iterator unwind 完成且 ownership 尚未释放时同步交付本 session 的 SettlementToken，controller 保存后等 iterator 退出再结算。不增加 AgentEvent，不在 release 后回填 token；无 session/未 range 不回调。未配置回调的 early-break 不承诺交付原 run 身份，ThreadID 本身不能替代结算凭据。匿名持久 stream 同样可用退出回调取得原 token。消费者在 CompactionEvent 上 break（issue #18，2026-11-20）同样适用上述规则：压缩结果与恢复状态（ready）已 durable-before-visible，Resume 直接沿用已保存结果继续，不重复摘要、不另占名额、不产生假的 Done。
- 并发：每线程非阻塞运行所有权——第二个并发运行在**任何模型调用之前**即得类型化冲突（单纯加锁等待是串行化，不是冲突）；乐观版本号追加 + record_id 幂等重试作为其他写者的后盾。不可变记录批次与 ID 只生成一次，重试逐字节同一内容。SettleThread、SettlementTarget 和 cancelled 快照读取必须使用同一（Store 实例，ThreadID）所有权；仍有执行者时 ErrThreadBusy，不等待、不抢占。结算与随后同线程新 run 是两个所有权区间。退出 token 的 RunID/head 在原 session 持有 ownership 时冻结；新写结算必须同时匹配 replay 的 runID 与 current head。revision 或身份不符即 ErrRevisionConflict，不自动刷新。唯一例外是原 ExpectedHead 处已存在同一原 RunID 的合法取消记录，此时只读确认、不追加。即使后继 run 已启动或已 incomplete，迟到请求也不得改变它。
- 线程 ID：调用方 ID 非空、有界、不规范化（转义后须满足文件名边界）；内核生成 = crypto-random 128 位，走 **rev=0 保留语义**：目标线程已存在即视为保留冲突，换新 ID 重试（绝不污染既有线程），重试仅限该次冲突。`RunResult` 与 `DoneEvent` 暴露 `ThreadID`；无 store 时不生成。`WithThread`（空串或非空）要求已配置 Store，否则返回 `ErrNoStore`，不静默降级为非持久运行；不带 `WithThread` 的 `Run`/`RunStream` 为一次性运行，即使配置了 store 也不生成线程 ID。head=0 即"新建"，无"线程不存在"语义；调用方 ID 复用即"追加到既有线程"。`RunWithHistory` / `RunStreamWithHistory` 保持非持久（一次性导入语义，不入线程）。运行所有权按（Store 实例, 线程）全局登记，不按 Agent 实例；Store 值必须可比较（指针式实现，两个内置后端均满足），否则所有权登记返回类型化错误而不 panic。SettleThread 不创建线程。目标 RunID/head 匹配且已终结时返回 ErrNothingToSettle；原取消记录的幂等确认除外。无记录或身份/revision 不符的旧 token 返回 ErrRevisionConflict。只读 SettlementTarget 在 ownership 下检查当前 active run 并于释放前形成完整 token；无 active 返回 ErrNothingToSettle。它只用于新的显式恢复决策，不用于把旧“取消 A”请求自动改成取消当前 run。RunWithHistory/RunStreamWithHistory 始终不持久化，不交付退出 token，不能通过结算隐式导入。Store.Delete/重建线程不与运行控制并发，重建后丢弃旧 token。
- 失败、ctx 取消与消费者中断默认保留可恢复的未闭合 run，绝不写假的 Done。原 session 在释放 ownership 前冻结其 SettlementToken，调用方等合作收敛并释放后，才用新的有效且有界 context 和这个原 token 调 SettleThread。结算不发送取消信号、不调用模型或工具。新的显式恢复决策可针对崩溃或其他错误留下的精确 run，不改写旧错误原因；旧请求不得借恢复检查自动换目标或更新 revision。结算确认前的写入错误可能已落地，保留原 RunID/head 幂等重试；退出前执行写入结果不确定时，最后确认的 head 可能落后，必须冲突失败而不是猜测。冲突失败不是死局：run 仍 incomplete 时，调用方重新发起一次新的显式恢复决策（SettlementTarget 后以新 token 结算）即为合法出口——这与被禁止的“旧请求换目标或更新 revision”不同，后者指拿旧请求的身份去触碰一个较新的 run；run 已终结则返回 ErrNothingToSettle，线程无需恢复。结算与下一个 run_started 之间存在独立窗口：旧 run 已取消不等于新 input 已持久接受。maxIter terminal skip 的既有规则不变：preparation 前或 precommit 中的取消/失败仍可恢复或显式结算；已提交 skipped results 原样保留；完整 Done 一旦提交，后续 delivery 的取消/break 不撤销终态，也不能再结算为 cancelled。恢复属于持久过程而非内存计数（issue #18，2026-11-20）：先保存恢复状态、后有成本动作，写确认前不越过该动作；写入结果不确定时以实际 replay 为准（不确定的 dispatched 视名额已消耗），不猜测是否已发送。同配置恢复 blocked 后的人工出口只有两条：显式 `SettleThread` 放弃原 run 后开启新 run，或显式切换 Provider/model 经恢复入口证明后 `ResumeThread`；新增用户输入与 steering 不构成重置。恢复周期内的普通 Provider 故障只结束本次调用（原错误链与 RunInterruptedError 外层保留，名额不归还、历史不原样重发），不升级为永久 blocked，也不在当前调用内自动续压；下一次显式 Resume 可消耗剩余名额以严格更低目标恢复。
- **Provider 超长分类与反应式恢复**（issue #18，2026-11-20）：模型明确拒绝请求超长时，内核把历史真正缩小、持久保存，再有限次重发；完整状态机、记录载荷、配置证明、checkpoint 迁移与验收矩阵见 docs/OVERFLOW-RECOVERY-DESIGN.md。分类归适配器所有：各适配器在协议解析处对已核验的精确信号返回统一标记——`llm.ErrContextOverflow` 哨兵与可 Unwrap 的 `llm.ContextOverflowError{Code, Err}`（`%w` 包装，原 APIError/codex.Error 保留在原因链；APIError 仍是 leaf、不新增 Unwrap、Retryable 不变），第三方 Provider 确认语义后可返回同一类型或以 `%w` 保留哨兵；内核只在主 Provider 调用边界以 `errors.Is` 识别，不导入适配器、不对 Error() 文本做子串或正则匹配；只有主请求的直接 Provider 错误与 iterator 错误进入分类，callback/工具/压缩器自行返回的 overflow 标记不触发恢复。已核验正例：openai HTTP 400 + `error.code=context_length_exceeded`；GLM HTTP 400 + `error.code=1261`（整数码有界兼容）或 finish_reason=`model_context_window_exceeded`；openairesponses `response.failed`/error 事件的精确 code；codex 原始 Code 精确命中且 HTTP 400。负类一律不标记：输出限制（`max_tokens_exceeded`/`max_output_tokens`/finish_reason=`length`）、429 限流与 quota、鉴权失败、413、无精确 code 的笼统 400/invalid_request、`response.incomplete`（reason=`max_output_tokens` 是输出未完成原因）；message 子串匹配禁止。恢复形态：已确认超长且零 chunk 时可在当前调用内恢复（唯一 iterator-error 例外与交接顺序见「ChatStream 建连两形态契约」）；已交付任何 chunk 后不续流，保存标记并结束本次调用，由下一次 `ResumeThread` 强制压缩——绕过普通压缩触发线、不重新 drain、不增加 maxIter 计数、不重新调用 FinishRound。恢复用既有 Compactor 传更紧目标（B = floor(75% × min(W,T,H,Bprev))），每 episode（run + 逻辑轮 + 冻结 provider/model）至多两个名额，先持久占名额后有成本动作，名额与结果跨崩溃、跨 Resume 保留；进展判据、`pending→preparing→ready→dispatched`（+`blocked`/`superseded`）状态机与身份核验清除见 docs/OVERFLOW-RECOVERY-DESIGN.md。开关与错误类型：默认启用，`WithOverflowRecovery(false)` 关闭全部自动恢复（含 ready 的直接 dispatch，返回 disabled，不重置名额；关闭不关闭分类，Resume 不忽略已保存标记）；nil Compactor 只表示缺少新一次压缩能力（返回 unavailable、在占新名额前停止），不阻止合格 ready 使用已保存结果（修订：评审 F6）；失败经 `ErrContextRecoveryFailed` 与 `ContextRecoveryError{Reason, Attempts, Err}` 报告，原因链保留原 overflow/compactor/Store 错误并照常套 RunInterruptedError 外层。本期不做发请求前的无条件硬检查（#21 边界）；发布前须以脱敏真实厂商超长正例与相邻负例核对相应 endpoint 的字段形态，作为对该厂商宣告支持的发布条件（issue #18 决5）。

| 退化路径 | 契约级行为 |
|---|---|
| recovery 已禁用 | 首次失败仍保存 pending；已有状态（含 ready）原样保留、不 dispatch；返回 disabled，不重置 attempt、不占新名额（修订：评审 F6） |
| nil Compactor 且确需新压缩 | 返回 unavailable，在 preparing/占新名额之前停止，保留最后确认状态（修订：评审 F6） |
| nil Compactor 且 ready 满足保存 B、新 W/target 与 outbound 检查 | 沿 ready→dispatched 使用已有结果，不重跑摘要、不占名额（修订：评审 F6） |
| 缩窗后 ready 需进一步压缩且无 Compactor | 保留 ready 返回 unavailable，不占名额；恢复 Compactor 后按剩余名额决定（修订：评审 F6） |
| 无进展 / 非法压缩 / Changed=false / H 不下降 / 保护组不达 B / 压缩器错误 / 摘要再超长 | blocked，无重发；主动路径原有 skip/warn 保留，恢复路径已有远端拒绝证据 |
| 恢复周期普通 Provider 故障 | 本次以原错误结束，保留已占名额；显式 Resume 可用剩余名额以更低目标恢复（修订：评审 F5） |
| 持久化失败 | 立即返回原持久化错误；未确认的历史不采纳、不重发 |
| 取消 / consumer break | 立即停止，保留已确认状态；不自动结算 run |
| 无 Store 且已有 chunk 后超长 | 返回原错误；无跨调用恢复承诺 |

#### 取消结算与日志兼容性

`SettlementToken{ThreadID, RunID, ExpectedHead}` 绑定单个 run 与 revision。
`SettleThread(ctx context.Context, target SettlementToken) error`
仅在二者都匹配时以单条 `run_cancelled` 完成持久结算。记录包含 `run_id`、
nullable `open_round` 和有序 `results`；所有键必需，无 open 时为
null 与空数组。记录 ID 为该 RunID 的固定 `-cancel` 后缀。
有 open 时，结果必须按位置逐一匹配全部 declared calls；
已有 round_result 的连续前缀必须与记录中的完整工具结果一致，
其余位置必须是对应调用的 canonical outcome-unknown。
无 open 时不得携带工具结果。错 run/round、错误配对、额外内容、
改写已记录结果、为未记录调用伪造结局、重复 terminal 或非 active run
的取消记录均为 ErrIncompatibleLog。没有单结果的旧取消日志保持全 unknown 校验。

Store 新增 SchemaV2=2 和 KindRunCancelled，不改变 Store 接口、
sequence、fsync 与完整内容幂等合同。unset schema 仍规范化为 1；
旧 kind/payload 保持旧版本，新取消记录必须 schema 2。
新版 checkpoint 采用 schema 2 与显式 codec_version=2。
旧日志无需迁移；老二进制不保证读取新取消日志，必须报兼容性错误，
不得借未知 kind、KindError 或 checkpoint 隐藏新终态。
JSONL 多记录 Append 不被当作断电事务；R07 的 unknown 修复与
cancelled 终态放在同一条记录内。

sealed AgentEvent 仍为七种，不增加取消事件，不把取消快照伪装成
DoneEvent。RunResult 新增 Cancelled，仅 Resume 的终态读取分支
为 true；实际执行完成的 RunResult 与 DoneEvent 仍保持对应，
但取消快照不是从事件流归并得到的执行结果。

（issue #18，2026-11-20）新增 SchemaV4=4 与 `context_recovery` / `history_replaced`
两个 kind（schema 恰为 4，不得让 Schema=0 默认成 1）；新写 checkpoint 为
schema/codec 4（issue #19，2026-11-20 起升为 schema/codec 5，见下方用量锚定条目），旧 reader 对 schema=4 记录与 codec=4 checkpoint 必须报兼容性
错误，不得借未知 kind、KindError 或旧 checkpoint 隐藏恢复状态与新历史替换。
`run_cancelled` 按既有 RunID/稳定 ID 校验通过后清除该 run 的恢复投影；无身份
载荷的 legacy KindError 失败终态沿用旧语义清除 recovery，是唯一兼容例外，
新恢复 writer 不得用它绕过身份检查。settlement 确认路径（confirmSettlement）
与 replayThread 使用同一有限区间配置证明上下文（修订：评审 N1）：以原 token
的 ExpectedHead 界定前缀，superseded 记录按其冻结版本 `o < Seq ≤ s` 幂等重验，
不跳过证明、不借 h 之后的记录或最新配置补证。

（issue #19，2026-11-20）新增 SchemaV5=5：仅 round_declared（含 terminal_text）、非截断
agent_event Done 记录与 checkpoint（codec_version=5）允许 schema=5；
context_recovery / history_replaced 仍恰为 schema=4，新上限不放开任意
kind/schema 组合；旧 reader 对 schema=5 记录与 codec=5 checkpoint 必须报兼容性
错误，不得静默跳过用量边界语义。

（issue #41，契约先于实现）JSONL 后端新增落盘确认方法，签名 `func (s *JSONLStore) SyncThreadRecord(ctx context.Context, thread string, want Record) error`。它填的是"记录在文件里"与"已经落盘"之间的缝：`Append` 的幂等重试在发现同序号记录与批次完全一致时直接返回成功，不重新 `Sync`；`EnqueueInputWithID` 的同键确认可以不经过 `Append`。这两条路径都可能在一次结果不明的 `Sync` 之后，把"页缓存里有"当成"已经落盘"。该方法不追加任何记录：持有该线程的锁，读取并核验日志的有效前缀，在 `want.Seq` 位置比对 ID、Kind、Schema 与 Payload 全文；线程或该序号的记录缺失返回错误（不创建线程、不写记录），记录存在但内容不符返回哨兵 `ErrRecordMismatch`。比对通过后对现存线程文件执行 `Sync`，再把日志目录及可能新建的父目录逐级同步到已知已持久的祖先（实现可以无条件逐级同步到根目录来满足本条）；任一步失败都返回包裹底层错误的错误，只有页缓存命中不得跳过同步。结构损坏沿用 `ErrCorruptLog`，未封口的尾行按既有规则先截断修复再比对。该方法挂在 `*JSONLStore` 上，不扩 `store.Store` 接口，不改记录种类、schema 与 codec；跨进程排他仍由宿主持有的 Store 进程所有权保证。没有该方法的后端，调用方不得推进依赖该确认的状态：取消改向结算之后的解冻，以及切换通知投递后的出箱清除。

#### 父子线程的取消结算

SettleThread 非递归，仅结算指定 Agent/Store 中原 token 绑定的 run。
父结算不关闭或删除子线程；子结算不向父 declaration 提交结果。
父未提交的 child 工具调用在父结算时仍为 outcome-unknown，
不根据子成功/取消状态伪造父已提交结果；子悬挂调用由子负责配对。

agenttool 每次 Execute 只调用一次 child.Run，不保有可续跑的子
session；配置 Store 的 child 经宿主传入 `agenttool.Config.RunOptions`（`WithThread("")`）后，每次
Execute 生成一条独立持久线程（父子结算链所依赖的形态）。父 ctx 取消
传给子执行，但不等于父、子 durable run 已结算。宿主必须先等待
所有 child owned work 和 parent 调用/iterator 退出，保存各自
退出前捕获的 SettlementToken 与对应 Agent/Store，再从子到父显式
清理，父结算确认后才开始新输入。任一 child 清理失败不得报告
整个委派已清理，也不得换用它的最新 run 身份重试。

嵌套 RunInterruptedError 的外层 token 属父、内层属子；不能只取
一次 errors.As 就假定已经收齐所有 child。并行 child 的完整目标
集合由宿主接线各自退出观察回调并关联工具调用；回调不递归结算。
子正常终态不重写；只有子结算时父仍 incomplete，只有父结算时
子仍可能 incomplete。后续 agenttool 调用新建 child run，不恢复
旧子线程，但新建不代表旧子线程已清理。

R07 不提供跨 Store 事务、durable 委派关系或匿名 child 的跨崩溃
发现。进程在 child token 交付前崩溃可能留下无宿主索引的
incomplete 子日志；宿主必须标记清理未确认并负责后续发现/处理。
最小 one-shot child 可不配置 Store；承诺持久子线程崩溃清理的
产品须另行提供 durable 子调用身份索引，不得声称父结算已涵盖。

#### 逐轮运行环境上下文（冻结契约）

`WithRoundContextProvider(RoundContextProvider)` 允许宿主在每次直接
`Provider.ChatStream` 或 `Provider.Chat` 调用前产生当前运行环境快照。
callback 接收原始 `context.Context` 和 `{Round, Attempt, ThreadID}`：
Round 为逻辑模型轮（Resume 延续 durable 序号），Attempt 为该轮直接
Provider method invocation 的一基序号，故不同于计同步失败与零交付带内
网络失败所共享传输尝试的 `RetryInfo.Attempt`，两者不可互换。Attempt 的作用域是每个逻辑轮（issue
#18，2026-11-20；修订：评审 F1）：同一逻辑轮内跨 overflow 恢复周期、
transport retry 与非流式回退的直接调用连续递增；进入下一逻辑轮的首次
调用与 Resume 的首次调用重新为 1。不设 run 级计数器，该展示计数不是
持久恢复名额；摘要调用不计入主请求 callback 计数。同步可重试失败和
零交付带内网络分类失败共享本轮传输重试额度、退避及通知；已交付 chunk
的带内失败继续终止。分类超长且零交付仍走既有恢复（见 P1「Provider
超长分类与反应式恢复」）。overflow 纠正与 Chat 回退各自照常递增
request.Attempt，每次直接调用前执行一次 callback；这些额外直接调用
不消耗或重置传输重试额度。
callback 在单次 run 内串行；同一 Agent 的并发 run 由宿主保证 callback
并发安全。

非空快照以固定来源标识包装为本次 outbound request 末尾的 role=user
message。它是**瞬态 request overlay**：不进入 canonical history、
`DoneEvent.History`/`RunResult.History`、AgentEvent、Store 日志或
checkpoint；不改变 sealed 7-event set。canonical history 的 system 前缀
是 kernel grammar/checkpoint 冻结契约；Responses 又会把 system 提升为
单个 instructions，故中途 system 没有统一语义。所有现有 adapter 保留
trailing user，故它是共同 carrier。每次 callback 返回完整有效快照，内核
不按内容去重；空字符串表示该次无 overlay。每一次实际重发（含恢复周期）
前 callback 重新生成快照（issue #18，2026-11-20），且完整 outbound 的 estimateRunes 值必须严格小于被拒请求保存的
RejectedOutboundRunes——同一消息序列化 rune 口径，不使用随锚点失效而改变
基准的混合 token 估算（issue #19），不满足即停止本次重发，不静默删改
overlay 凑进度。

预算使用「Provider 报告的历史用量 + 未测消息的 rune 增量」（issue #19，
2026-11-20），没有有效锚点时沿用 estimateRunes(history)。Provider 报告值
可能包含工具定义、wire 包装与上一次瞬态快照，这些部分没有独立 token
计数，内核不按猜测值扣除；当前快照按完整消息的 rune 增量另计，因此边界
轮可能同时计入上次快照的已报告成本与本次快照的估算成本，但不会将历次
快照无限累加（下一次有效报告替换旧锚点）。该预算不使用真实 tokenizer，
也不预留 reserved output。启用时令 overlayCap 为有效窗口 W 的 20%，
canonicalCap 为其余部分（issue #17 修订：原文 window 一律指 W）；compaction
后无条件以混合估算检查 canonicalCap（包括 nil/error/invalid compactor
路径），超限即在 callback 前以 `ErrCompactionBudgetExceeded` 失败。随后以
完整 outbound candidate 的实际估算（有锚点时为 E 加当前 overlay 的 rune
增量，无锚点时为 estimateRunes）计入 envelope/JSON 开销；只有 envelope、
marker、首尾 rune 都可容纳才截断，否则以同一预算错误失败。若 tiny window
连 envelope 也容不下，同样在 callback 前失败，绝不发送破碎 overlay。
压缩后的新历史因锚点已清除，按 rune 回退估算检查。
压缩/checkpoint/`CompactionEvent` 只处理 canonical history；因此 callback
failure 前可能已有合法 CompactionEvent/checkpoint，但绝无 overlay、
provider-response 或 Done event。

只要持久 session 已成功确认 `run_started`，`threadSession` 最外层就将
**所有**向调用方交付的非 nil error 包成可 Unwrap 的
`RunInterruptedError{ThreadID, Err}`；round-top cancel、Compactor/
checkpoint、预算、callback、Provider/iterator、工具、commit/Done 都适用，
既保留 `errors.Is/As` 原因，也让匿名 `Run` 总能 `ResumeThread`。仅
`openSession` 成功前的错误保持原样；消费者主动 early-break 没有 error，
不属于本契约。每个 session boundary 均无条件新套当前 session 的
ThreadID；嵌套 child 的 inner wrapper 因此保留为 cause，而 caller 的
第一个 `errors.As(*RunInterruptedError)` 始终是可 Resume 的 parent。
`errors.Is` 仍透过完整链识别 `ErrThreadBusy`、`ErrNothingToResume`、
`ErrRunIncomplete`；但 generated-thread 的重试只接受**无**
RunInterruptedError 的 reservation/setup `ErrThreadBusy`，不会把
post-session cause 误当作安全重建。callback 专有错误则在该外层内部保留
`RoundContextError{Round, Attempt, Err}`；callback 前取消不伪造该内层。
Resume 先重放 canonical history 和可恢复的用量边界，再执行 live callback；
旧快照正文不重放、不进入历史，上一次已报告总量中无法拆出的快照成本按
预算规则保留（issue #19）。

RunInterruptedError 保留 ThreadID、Err 与 Unwrap，新增
Settlement *SettlementToken；执行错误交付前，在原 session 仍持有
ownership 时捕获其 RunID 与最后确认 head。外层包装必须携带父
session 的 token，内层 child token 保留在原因链，二者不可替换。
它不是取消终态，不自动触发 SettleThread，errors.Is/As 保持原义。
WithRunExitFn(func(SettlementToken)) 在成功建立的 session unwind
之后、ownership release 之前交付 token，覆盖 early-break 且不造错误
或事件；callback 仅保存值，不重入线程、不等待持锁操作。
调用方必须等原调用/iterator 退出后再使用 token。等待只消除并发窗口，不消除写入结果不确定性：不确定写可使该 token 落后于日志，SettleThread 据此冲突失败时，按失败/取消条目的新显式恢复决策出口重新取 SettlementTarget，不得改用旧 token 重试。无 session 的 setup
错误保持无 wrapper；没有原 token 时只能做新的显式恢复检查，不能
依据 ThreadID 自动认领当前 run。SettlementTarget、SettleThread 与
cancelled 快照读取都不启动执行，不新增该包装或退出回调。

### 运行中控制面（docs/CONTROL-PLANE-DESIGN.md v3，分批建设中）

逐调用与线程配置的生效时点（issue #28，implemented）：RunOption 在调用入口确定值与选定的 option 批次，llm.Option 函数仍每轮求值；durable 配置在每轮顶部 refreshConfig 后解析，单次请求及其全部重试、非流式回退复用冻结后的参数。恢复周期沿用原轮冻结值，继续遵守本节热切换与恢复边界。关联公开符号 Run、RunStream、SetThreadConfig、ConfigChange；请求传播验证见 `agent/run_options_external_test.go` 与 `agent/run_options_context_test.go`，既有轮首与冻结验证见 `agent/provider_hotswap_test.go`、`agent/llm_options_test.go`。

原则：**运行中来自外部的意图——插话、改配置、叫停——一律走线程日志，在回合边界的 drain 点生效；接受即持久化。**裁决记录与完整设计见 docs/CONTROL-PLANE-DESIGN.md v3。三个契约：① 运行时配置热更新（已落地）；② durable steering 队列（已落地）；③ FinishRound 回合末决策钩子（已落地）。事件面不变：sealed 七种事件不增不减。

#### ① 运行时配置热更新（本批）

新记录 kind `config_changed`（schema=2）：payload `{model,thinking,provider}` 均为 nullable 字符串；不带 `provider` 的记录逐字段 nil = 不变；自记录的 replay 位置起线程生效配置按字段覆盖、后写赢，无记录时 = Agent 构造时的 `WithLLMOptions` 对应字段与默认 provider。字段域 Model + Thinking + Provider（各 adapter 的实际支持差异由适配器文档如实承载，openairesponses 忽略 Thinking）。**provider+model 成对切换语义**：携带非空 `provider` 的记录必须同时携带非空 `model`（写面拒绝该缺失形态；解码面视其为不合契约记录，`ErrIncompatibleLog`），两者同记录原子生效；provider 置位时 `thinking` 仍为可选覆盖。线程模型记录一经写入即权威：agent 级 `WithLLMOptions` 的模型设置被线程覆盖机械遮蔽（选项后写胜、适配器 options 模型优先），无抑制规则；`WithThinking` 与跨厂商选项（Stop/JSONMode/MaxTokens/Temperature）跟随线程、由目标适配器按既有契约处置——做热切换的 harness 不应在 agent 级放置这些调参。切换在下一轮顶部生效，永不打断在飞请求；同轮全部 retry attempt 复用同一 provider。解析到未注入的名字时该轮以 `ErrUnknownProvider` fail-closed 中止，线程可由后续配置记录修复。`agent.New` 位置参数 provider 为默认；`WithProviders(...llm.Provider)` 追加备用 provider（键 = `Provider.Name()`，重名后者胜）。跨 provider 回放的历史不改写：各适配器出站转换对厂商特定推理块按各自降级表处置（native 回放 / 外来静默跳过），用户侧文本与图像永远携带，工具结果图片按下行契约表降级；工具调用与结果的携带以目标适配器既有校验为前提（codex 要求 tool call ID/Name 非空且 arguments 为合法 JSON，零参调用历史在其上每轮硬错直至压缩丢弃）。摘要压缩跟随线程生效 provider 与线程生效 options（`Compactor.Compact` 调用面扩展，见「P1 运行时安全」历史预算管理；失败按既有非致命路径降级）。旧二进制遇含 `provider` 字段的记录按 strict-decode 纪律 fail-loud（`ErrIncompatibleLog`）。

新 API `SetThreadConfig(ctx, store, thread, ConfigChange) error`：外部写者，接受即落库——Append 前重读 head、同幂等键重试（bounded，超限 `ErrThreadBusy`）；全字段 nil 拒绝（`ErrEmptyConfig`）；未配置 Store 的调用返回 `ErrNoStore`。要求 Store 值可比较（同所有权登记规则）。

runner 写点吸收协议（D6-a）：runner 不再盲信 session 缓存 head；每个写点（declare/commit/checkpoint/终态）Append 前重读日志尾，发现尾部的新 `config_changed` 则吸收进生效配置投影，遇白名单外的未知记录仍按冲突失败。生效读取点在每轮顶部：**读配置 → provider 解析与有效窗口 W 查询 → 压缩 → drain（②③批生效）→ 预算检查 → 请求**，本轮请求的 options = 叠加后配置覆盖 `a.llmOpts`，按轮快照不回写 `a.llmOpts`。W 由当轮生效 provider 与生效模型派生（契约见 P1「模型上下文窗口声明与有效窗口」），轮内固定，全部 retry attempt 与非流式回退复用；checkpoint 吸收的新配置同样只在下一轮生效。
用量锚点与控制面（issue #19，2026-11-20）：配置解析后、压缩前先核对用量锚点的请求身份，不匹配即在预算判断前清除。steering 入队仍按单消息 rune 大小检查，drain 以当前混合估算扣除已用额度，再按未测消息的 rune 成本消费 FIFO 前缀，接受入队仍不保证本轮消费。run_closed 的 Usage/TotalUsage 继续用于用量记录，不单独据此恢复测量边界。

checkpoint：codec_version 升至 3，快照新增 `effective_config` 投影；旧版本快照遇含新 kind 的日志按既有规则回退 `History(ctx, thread, fromSeq)` 全量重放，不得借旧快照绕过新语义。

provider 热切换与降级契约（本批）：切换通道即 `SetThreadConfig`（`ConfigChange.Provider`），粒度为线程级持久记录；`configState`/checkpoint 配置投影扩展 `Provider` 字段（codec_version 不变，新读旧零影响）。降级规则落点在适配器出站转换层，内核 loop/store/重放零参与；契约表：openai 对 `ReasoningItemBlock` 跳过、对 `ReasoningBlock` 透传（reasoning_content）；glm 对两种推理块均 strip；openairesponses/codex 回放自有 `ReasoningItemBlock`（加密内容 + ID 原样、保序），丢弃/跳过外来 `ReasoningBlock`；任何适配器不因外来推理块硬错误（codex 对缺 ID 自有条目的既有严格性除外——该严格性针对的是我们自身 native 块的畸形形态，不是对外来块的拒绝，与本段外来块静默降级契约不冲突）；工具调用载荷方面，codex 对 ID/Name 缺空或非法 JSON arguments 的既有校验照旧 fail-loud（含 GLM 零参调用历史，可由压缩恢复）。**rs_ 条目保序约束**：截断/压缩丢弃历史时，Responses 族的 `ReasoningItemBlock` 必须与其后配对的 message/function_call 条目一起按序保留或丢弃，孤儿 rs_ 项会被 OpenAI 400（openclaw #1540 根因）；中立压缩按消息组工作天然满足，手工裁剪路径必须遵守。agent 级跨厂商选项（Stop/JSONMode/MaxTokens/Temperature/Thinking）随线程跨 provider 生效，目标适配器按其既有契约接受、显式拒绝（openairesponses 与 codex 对 Stop、codex 对 Temperature 类型化硬错）或静默忽略（codex 对 JSONMode；openairesponses 与 codex 对 Thinking）。模型设置是唯一例外：线程模型记录一经写入即机械遮蔽 agent 级 `WithModel`（provider+model 成对语义），无抑制规则。工具结果图片通道契约（本次新增）：openai(CC)/glm 对 `ToolResultBlock.Images` 降级为文本占位（`[N image attachment(s) omitted: not supported on this wire]` 追加进 tool 消息 content，不硬错误）；openairesponses/codex 以 `function_call_output.output` 的 typed-parts 数组（`input_text` + `input_image`）原生回传。

反应式恢复与热切换边界（issue #18，2026-11-20；修订：评审 F2）：恢复周期沿用原轮已冻结的 provider/options/W，运行中到达的 `config_changed` 不刷新恢复请求，也不改写已冻结请求保存的证据；显式 Provider/model 修复只在下一次恢复入口生效，且须按有限日志区间 `o < Seq ≤ s` 证明 pair 变化确由显式记录得出（`model_change_seq` 为区间内最后一次实际改变 pair 的记录 Seq；证明规则见 docs/OVERFLOW-RECOVERY-DESIGN.md）。证明通过时旧 episode 结束、缩减结果保留；不能证明时返回 `ContextRecoveryError{Reason:"config_mismatch"}`、保留恢复状态，不请求、不占名额。

#### ② durable steering 队列（本批）

新记录 kind：`input_queued`（schema=2，payload `{input}`，逐字节保留）为意图记录，不改 history；`input_consumed`（schema=2，payload `{inputs:[{id,input}]}`）为 D1 drain 的消费记录，必须逐项匹配当前队列 FIFO 前缀（ID+文本），消费项作为 role=user 消息按位置插入 canonical history。

新 API：`(*Agent).EnqueueInputWithID(ctx, thread, idempotencyKey, input) (QueuedInputID, error)`（注：实现为 Agent 方法而非设计稿早期的包级函数，以获取 contextWindow 语义与 Store 绑定）。幂等键由调用方提供，**操作身份 = 调用意图**：同键重试跨重启、跨 checkpoint 确认（含 ErrInvalidRecord 时全量日志回查），不产生重复注入；不同键同文本是两条消息。哨兵：`ErrNoStore` / `ErrEmptyInput`（空 input 或空键）/ `ErrInputTooLarge`（超过序列化硬限制——有效窗口 W 或 canonical cap，把物理不可行的超长输入挡在承诺之前）。准入顺序（issue #17，2026-11-20）：幂等确认先于准入——同键已落库（含位于 checkpoint 之前的记录，即 ErrInvalidRecord 全量日志回查路径）先确认成功；新输入的准入上限从当前线程配置快照派生的 W 计算（入队路径读取日志尾并折叠配置），追加冲突后按新 head 重算再准入。缩窗后队首永久装不下时保留延期语义：配置切回更大窗口即解锁（文档化修复出口，不新增 API）。同键命中只确认操作身份，不证明该记录已经落盘；宿主在别的日志里记下"已投递"之前（例如版本卫星的通知出箱），须先用 `SyncThreadRecord` 确认该 `input_queued` 记录落盘（见「取消结算与日志兼容性」，issue #41）。

drain 点全循环唯一：每轮顶部顺序 = 读配置 → 压缩 → **drain** → 预算检查 → 请求；drain 以单条 `input_consumed` 记录原子落库后注入。run 结束时残留队列由下一 run 首轮消费（follow-up 语义）。吸收白名单扩展：runner 写点冲突与轮顶扫描同步吸收 `input_queued`（并入队列投影）；`input_consumed` 仅 runner 自写，不在白名单。checkpoint 快照新增队列投影（含未消费项），旧快照回退规则同①。匿名（无 store）run 不支持 steering。恢复周期不重新 drain（issue #18，2026-11-20）：已消费并落库的 steering 属于历史，恢复期间新排队的输入保留到下一逻辑轮。

#### ③ FinishRound 回合末决策钩子（本批）

新记录 kind `run_closed`（schema=2，payload `{run_id,tool_calls,usage,total_usage}`，不携带消息）：FinishRound-End 的合作式终态，与 run_cancelled 对称——声明与结果已在日志中，关闭 run 不重携带、不伪造消息；重放层要求 active run、无 open declaration、RunID 匹配。

新 API `WithFinishRound(fn(ctx, FinishRoundContext) (FinishRoundDecision, error))`：FinishRoundContext 携带 `{ThreadID, Round（零基）, Assistant, Results}`（深拷贝）；FinishRoundDecision 三值——零值 Default 维持既有调度、Continue 保证再发一次 provider 请求（受 maxIter 约束）、End 合作式收尾（正常 Done，Truncated=false，不产生 run_cancelled、不需要 SettleThread，DoneEvent.Message = 本回合 assistant）。调用点在终态判定之前，覆盖工具回合（commit 之后）与无工具回合——后者先以 `terminal_text` 子状态持久宣告（round_declared 的 kind 字段泛化：空 = 传统工具回合；重放层接受无工具调用的 terminal_text 宣告并并入 history，其余无工具宣告仍拒绝）。Continue 后崩溃：宣告已 durable，重放不丢回合。钩子错误以 `FinishRoundError{Round,Err}` 包装（fail-closed，已提交回合保留，run 可 Resume）；无效 Action 值同错误路径。最后一片允许迭代（maxIter 熔断圈）不咨询钩子——熔断优先级最高，Continue 不可延长预算护栏。无 store 的匿名 run 同样可用（纯内存回调）。恢复不重新调用 FinishRound、不重取动态工具、不增加 maxIter 计数（issue #18，2026-11-20）。带活动恢复状态时，成功助手 declaration/普通 Done 只能从身份匹配（recovery.run_id = 当前 active run 且 recovery.round = 该成功回复逻辑轮）且无 provider_error 失败备注的 dispatched 到达（修订：评审 F3；修订：评审 N2）；`terminal_text` 宣告在进入提前 continue 前清除该轮恢复状态；truncated Done 一律不得清除活动恢复状态（合法 maxIter 路径已在匹配 declaration 清除）。

### OpenAI Responses 协议适配器（`llm/openairesponses`，建设中）

独立子包实现同一 `llm.Provider` 接口（`Name` 为 `openai_responses`），与 glm/openai 平行；协议差异是条目级的，不做双协议混包。已裁决（2026-09-11）：D1 独立子包；D2 状态策略 A（`store:false` + 手动回放）；D3 新增条目级 reasoning 块；D4 内建工具不做；D5 Chat+ChatStream 全量、mock SSE 单测 + e2e。

- 状态策略：`store:false` + 手动全量回放 items——历史由调用方持有，与 Compactor/截断/Store 完全正交；不使用 `previous_response_id` 与 Conversations API（B 方案留作未来可选模式）。
- 输入映射：system 消息 → 顶层 `instructions`；user/assistant 消息 → `message` item；assistant 的 `tool_use` block → `function_call` item；`tool_result` → `function_call_output`（`call_id` 关联）；`reasoning_item` block → `reasoning` item（`encrypted_content` 原样透传，置于其 `function_call` 之前，保持声明顺序）。
- 输出映射：`message.output_text` → `TextBlock`；`reasoning` → `ReasoningItemBlock`；`function_call` → `ToolUseBlock`（`call_id` 即块 ID）；未知输出 item 类型忽略（debug 日志，向前兼容）。
- 流式映射（保序）：`response.output_text.delta` → `TextDeltaChunk`（携带 output_index）；`response.reasoning_summary_text.delta` → `ReasoningDeltaChunk`；`response.output_item.added`(function_call) → `ToolCallStartChunk`（index = output_index）；`response.function_call_arguments.delta` → `ToolCallArgsChunk`；`response.output_item.done`(reasoning) → `ReasoningItemChunk`（携带加密推理项与其 output_index）；`response.completed` → 补发未交付的 reasoning 项 + `DoneChunk`（usage）；`response.failed`/`response.incomplete`/`error` → 错误。未知流式事件类型忽略。装配按 output_index 跨类合并（reasoning 项与 function_call 交错时保持宣告顺序）；CC 协议无 reasoning 项，维持原分桶装配。
- `llm` 新增 `ContentBlock` 变体 `ReasoningItemBlock{ID, EncryptedContent, Summary}`（type `reasoning_item`）：条目级推理项，与 `ReasoningBlock`（CC 协议内嵌推理文本）语义不同；持久化原样承载（深拷贝含 Summary 切片；指针形态妥善处理——issue #24 后唯一形态）。既有适配器转换时跳过该 block，不产出也不出错。
- `llm` 新增 `Chunk` 变体 `ReasoningItemChunk{OutputIndex, Item}`：流式交付加密推理项；`TextDeltaChunk` 增加 `OutputIndex`（CC 适配器恒为 0）。装配器在有 reasoning 项时按 output_index 跨类排序，否则维持 CC 分桶。
- 公共选项映射：`WithMaxTokens` → `max_output_tokens`；`WithTemperature` → `temperature`；`WithStop` 在 Responses 中无对应参数——显式返回类型化错误，不静默丢弃。非流式 `Chat` 对 `status != completed`（incomplete/failed）返回错误，不把部分输出当成功。默认 HTTP 客户端带 120s 超时。
- v1 不支持：内建工具（web_search/file_search/code_interpreter/computer/MCP）、结构化输出（`text.format`）、`previous_response_id`、WebSocket 模式。ToolInfo 只产 function 定义，内建工具无法被请求。
- SSE 复用 `llm.DoStreamRequest`/`llm.ScanSSEEvents`；非 2xx 用 `llm.APIError`；Chat（非流式）解析 `output` items 组装最终消息。ChatStream eager 建连：setup 错误同步返回并进入 agent 的 pre-stream 重试；空载荷 SSE 帧在事件解析入口跳过。
- 错误结构化保留与超长分类（issue #18，2026-11-20）：`error.code/type/param` 结构化字段逐入口解析保留——HTTP 非 2xx envelope、非流式失败 envelope、SSE `response.failed` 的 `response.error.code`、SSE 顶层 `error` 事件自身 code 四个入口分开解析与测试（顶层 streamEvent 现缺 Code/Param 字段，单独扩展）；`response.failed` 与 `response.incomplete` 保持不同事件类型，不得共用错误分类入口——`incomplete_details.reason=max_output_tokens` 是输出未完成原因，不是超长，字段携带 context 字样也不得标记；精确 code 判定与统一 `llm.ContextOverflowError` 包装见 P1「Provider 超长分类与反应式恢复」。

### Codex 订阅适配器（`llm/codex`）

`codex.NewProvider(model, codex.WithAuthSource(source))` 实现既有 Provider，
Name 为 `codex`。仅使用 ChatGPT 订阅 OAuth；API-key 模式使用
`openairesponses`，不自动发现凭据或切换计费方式。内核只依赖标准库。
交互登录、文件读写、默认路径与占用锁在 `codexauth` 卫星；
`llm/codex/auth` 只实现非交互协议与注入式持久化。

#### 认证与凭据归属

`auth.Source` 提供 `Token(context.Context) (Token, error)` 与
`Refresh(context.Context, *Token) (Token, error)`。Token 含 AccessToken、
AccountID、ExpiresAt；State 另含 RefreshToken、IDToken、LastRefresh。
Token 仅复制最近发布的快照，不联网、不保存、不等待刷新；Refresh
独占到期判断、401 恢复、single-flight 和持久化。Refresh(nil) 在剩余
有效期大于 60 秒时直接返回，否则主动刷新；Refresh(&used) 只使相同
AccessToken+AccountID 的当前代失效，迟到旧 401 不强制刷新新代。

刷新锁不跨 I/O。首个调用者的 ctx 控制刷新，等待者可独立取消；同批
等待者共享成功或失败结果，不逐个重试。账户固定，刷新不得偷偷换账户。
新凭据先 Persist 后发布；保存失败保留 pending State，后续 Refresh
只重试保存，Token 仍返回旧快照。已发送刷新但结果不确定时要求重新登录，
不能盲目复用可能已经轮换的 refresh token。invalid_grant、撤销与
账户改变匹配 ErrLoginRequired；失败后不得放行已拒绝的旧 token。

固定 PKCE profile（2026-09-22 Owner 根据 invalid_client 实测纠正，
并以独立实现与 Codex CLI 二进制交叉核对；原 client/scope 来自其他上下文）：
issuer `https://auth.openai.com`，client_id
`app_EMoamEEZ73f0CkXaXp7hrann`，redirect
`http://localhost:1455/auth/callback`，scope 原文
`openid profile email offline_access`。授权 URL 另含
`id_token_add_organizations=true`、`codex_cli_simplified_flow=true`、
`originator=go_agent`。推理必须发送 `chatgpt-account-id`，
来自 access-token JWT 的 `https://api.openai.com/auth.chatgpt_account_id`。
使用 `/oauth/authorize`、`/oauth/token`、S256 与随机 state/verifier。
先绑定 loopback，再展示 URL；自动浏览器启动仅在 main。无头模式采用
`ssh -L 1455:127.0.0.1:1455 user@server`，不自动换端口或提供 device flow。
真实登录、refresh、go_agent 请求与独立授权并存仍需真实服务验收；
发现 profile 漂移停止报告，不自行改参数或冒充官方客户端。

默认独立文件 `~/.go-agent/codex/auth.json`，版本化 envelope 保存
auth_mode、tokens、expires_at、last_refresh；目录 0700、文件 0600，
同目录临时文件 sync/rename 后同步目录。FileSource 用 O_EXCL 占用锁，
记录随机 owner 与 PID，Close 校验 owner 后释放；不按时间抢遗留锁。
同进程共享一个 Source；不承诺跨进程 broker。官方 auth.json 只允许
显式 access-only 读取，永不写入、永不使用其 refresh token；临期、
未知到期或 401 均要求登录。API-key 文件明确提示使用 openairesponses。

#### 传输、映射与流

默认地址 `https://chatgpt.com/backend-api/codex/responses`，POST
完整 typed input、store:false、stream:true，include
reasoning.encrypted_content；Chat 归并同一 SSE 路径。请求和认证均在
首次 range 后才发生，提前 break/取消关闭响应体。默认推理超时 120 秒，
OAuth 30 秒；自定义 client 也通过副本禁止 redirect。

system 只接受文本，按声明顺序用空行合并 instructions（无 system
也发送空字符串），这与旧 openairesponses 最后覆盖策略有意不同。
user 文本/图片映射 input_text/input_image；assistant 文本映射
output_text，ReasoningItem 原样保留 id/encrypted_content/summary，
ReasoningBlock 不回传；function_call 的 call_id 使用 ToolUse.ID，
function_call_output 的 call_id 使用 ToolResult.ToolUseID。多结果逐项
映射，软错误 Content 原样保留，IsError 仅留本地历史。仅指针形态（密封接口单一形态，issue #24），
nil/非法角色组合拒绝；入站 reflect 归一化已随形态统一删除。工具使用扁平 function、strict:false，
ParameterSchema codec 原样传递递归结构和扩展字段，不修剪 schema。

SSE 按 output_index 跟踪文本、refusal、工具参数与 reasoning。
工具 start 恰好一次且使用 call_id，不使用 item id；delta 必须在 start
之后，done 与已有 delta 核对，无 delta 时只补全一次。completed 校验
status；终态 output 可以省略、为空或只重述部分已流式交付的项。
以已累积的 output_index/items 为基础，按 item id 核对终态提供的项，
从已收到的文本、refusal、参数、reasoning 中补足缺项或缺失字段，
只交付尚未发出的内容，再发唯一 DoneChunk。不得重复追加 delta，
不得用终态的稀疏数组位置重排已有 item。相互矛盾的内容或身份、
消息内无法补齐的内容索引空洞、非法完整工具参数仍是协议错误；
已观测的 output_index 可不连续，原值与相对顺序必须保留。缺终态、
incomplete、failed、未知有内容的 item、矛盾终态或非法 JSON 参数
均是 protocol 错误，无 Done，不重试半条流。行上限 1 MiB、单项累计
及完成响应上限 10 MiB。Usage 保留 nil/零区别，reasoning_tokens
已计入 output_tokens，不重复加总。所有工具只在完整成功回复后执行。

#### 错误、配置与输出限制

`llm.APIError.NonRetryable` 默认 false，Retryable 先检查该标记再按
429/5xx 判断，仍为 leaf；新增公开字段会影响外部 unkeyed literal。
`codex.Error{Kind, Code, RetryAt, Cause}` 保留错误链，Kind 区分
auth/quota/capability/protocol；quota 使用真实 HTTP 状态且
NonRetryable=true，未知 429 仍可重试。OAuth 不伪造推理 APIError。
`auth.Error{Stage, Code, Temporary, LoginRequired, Message, Cause}`
保留脱敏原因与 errors.Is(ErrLoginRequired)/context 身份。
首次 HTTP 401 关闭响应后 Refresh(&used) 并最多重发一次（恢复随
ChatStream 调用同步发生，不依赖 range）。建连/鉴权/非 2xx 错误同步
返回：网络与未知 429/5xx 进入外层 pre-stream retry（Retry-After 被
消费）；quota 类仍 NonRetryable 不重试；迭代器 yield 的错误默认带内
终态，唯一例外是零交付网络分类错误共享本轮传输重试额度、已交付
chunk 后仍终止（见 §4「ChatStream 建连两形态契约」。）

超长分类与统一包装（issue #18，2026-11-20）：overflow 判定只接受原始
`serverError.Code` 精确命中（`classifyServerError` 的 Code→Type fallback
不参与判定，也不得从包装后的 codex.Error.Code 反推原始 Code）；HTTP 通道
要求原始 Code 与真实 HTTP 400 同时匹配。命中时以 `llm.ContextOverflowError`
包装原 codex.Error/APIError，errors.Is/As 对原链的识别与 Retryable 行为
不变。其余 quota/auth/capability 分类与输出限制契约（请求结构完全不含
max_tokens/max_output_tokens）不变；`response.incomplete` 即使携带 context
字样的干扰字段也不得借共用入口归类为超长。

WithAuthSource 必填；WithBaseURL 校验地址无 userinfo/query/fragment，
默认 HTTPS，允许显式 loopback HTTP。WithHTTPClient、WithLogger、
WithOriginator 可配置；originator 默认 go_agent，User-Agent 为
go-agent/codex，codex_cli_rs 仅显式 opt-in，不根据 403 自动切换。
model 原样透传，空 model/source 在本地准备阶段报错。
Temperature/Stop 不支持；MaxTokens 接受零或正数，但请求结构完全
不含 max_tokens/max_output_tokens，负数报错。首次消费正数上限时
每个 Provider 最多一次结构化 warning：
configured_max_output_tokens 与 output_limit_mode=server_default。
消费端启动通知也必须披露配置不是远端硬上限，保持全局正数校验，
不引入 sentinel。需要强制硬上限的业务不能选择此模式。

#### agenttest 录制 v3 错误扩展（v4 继承）

当前 writer 写 v4，reader 明确接受 1/2/3/4（v4 新错误见公开测试替身节）。v1/v2 grammar 与旧 fixture
保持不变，旧 APIError 的 NonRetryable=false；v3 继承 v2 schema。
v3 api error 必填布尔 non_retryable；codex error 必填 category、
code、retry_at（RFC3339Nano 或 null）、cause；codex_auth 必填
stage（token/refresh/persist）、code、temporary、login_required、
message、cause。wrapper 优先于 API/context 扁平化识别，保留
errors.As/Is 和 Retryable/IsRetryableError，覆盖 chat/outer/stream
三种错误位置。直接 ErrLoginRequired 编为 stage=token 的 codex_auth。
仅允许 codex→api/auth/既有叶/null、auth→既有叶/null，最多三层；
循环、过深、不能忠实编码的 wrapper 使 Recorder.Bytes 明确失败。
逐版本严格校验白名单、必填、类型、枚举和层级；旧版本偷带新字段
仍拒绝，旧 reader 不承诺读取 v3。旧录制丢失的分类不从 body 猜回。
agenttest 可依赖 llm/codex/auth 和 llm/codex，内核不得反向依赖。

### P2 扩展面
- `Tool` / `Provider` 中间件（包装器模式）——已落地（P2-1，docs+example，见 `examples/middleware`；不加内核类型或链式 API）
- 工具并行执行（默认串行保证确定性；历史按调用顺序追加，完成可乱序靠 ID 配对）——已落地（P2-2，冻结契约见下）
- 工具执行 hook（工具派发前后各一个固定时机的同步回调，执行前可拒绝）——契约先于实现（issue #41，冻结契约见下）
- 公开测试替身包（脚本化 Provider、录制回放），让使用者零成本测试自己的 agent——已落地（P2-3，冻结契约见下）
#### 工具并行执行（P2-2 冻结契约）

`WithToolConcurrency(n int)` 设置同一模型回复内的工具执行并发度；`agent.New` 将 `n <= 0` 归一为 `1`，默认也是 `1`。`n=1` 逐调用进行 live `Get -> Info -> approval -> Execute`，每个已找到的调用在执行阶段读取一次 `Info`。`Info()` 或 approval callback panic 在对应调用边界转为 hardError，错误消息与并行规划边界一致。`n>1` 是显式 opt-in，工具的同轮副作用可重叠。

默认（未开 `WithDynamicTools`）所有并发度下，模型可见的 tools 都是一次 run 开始时 `registry.List()` 取得的快照，后续模型轮不得刷新该列表。开启 `WithDynamicTools()` 后，该快照改为每轮迭代顶部（compaction 之前）重新获取；同轮内的全部 provider attempt 复用同一快照，单次请求进行中永不刷新。执行解析与并发度无关：`n=1` 逐调用 live `Get`，`n>1` 在每个工具轮规划时冻结执行 handle 和 `Info`；规划后注册/替换/移除的工具不影响本轮，后续工具轮的 live `Get` 按注册表现势解析。Registry 的 `Unregister`/`Replace`/`Apply` 与执行并发安全：在飞 Execute 自然跑完、结果如实入史，变更在下一个解析点生效；对已消失名字的调用是软错误 ToolResult，不是 Go error。

`n>1` 在任何 dispatch 前按声明顺序完成 handle/`Info` 规划和整批 approval。unknown tool、无 callback 与拒绝是对应声明槽位的软结果；callback 或 planner `Info()` panic 在该边界 recover 为 hardError，停止后续规划和全部 Execute。`n=1` 保留逐调用审批与执行的交错顺序，准备阶段 panic 结束当前 run，已结算结果继续保留。

每个声明有一个槽位，终态为 resolved、hardError 或 missing。worker 与预计算软结果在发布槽位前立即执行 `applyToolResultLimit`；完成顺序绝不泄漏到 history、事件或 Store。共享 settlement/materialization routine 供两种模式使用，只有规划/dispatch 不同：

- hardError：选取最低声明索引的 hardError，仅 materialize 它之前连续 resolved 前缀；持久运行对该前缀逐项先写 round_result，再 append history、交付 TR。返回带 iteration/name 上下文的错误，不写 round_committed；已记录前缀在恢复或显式结算时保留，其余调用 unknown。
- missing：无 hardError 时仅 materialize 第一个 missing 前的连续 resolved 前缀，同样逐项先记录结果再交付，返回 `ctx.Err()`，不写 round_committed；未记录调用恢复为 unknown。
- 全部 settled：按声明顺序逐项 materialize 全部结果，持久运行每项先写 round_result，再 append history、交付 TR，随后单次 commitRound 保存完整批结果并关闭轮；结果位置必须逐项对应 declaration，满足 validateResultBatch，且不得改写已有单结果。

round_result 写失败立即通过错误通道终止；失败槽位不入 history、不交付 TR、不执行后续串行调用，不进入下一模型轮或 FinishRound。写入沿用结算的 commitCtx：串行为原 ctx，并行为 WithoutCancel(ctx)。单结果序列化和 history 插入前，以 deepCopyMessages/cloneImageBlocks 隔离消息的嵌套可变数据，并为事件 Result 单独复制 Images、逐图 Data 与 live Data；轮末批结果取自交付前已隔离并保存的 history 消息快照，消费者原地修改事件图片字节也不得改变批记录。

hardError 优先于 missing。`n=1` 每完成一个槽位即走共享 settlement，以保留 c1 在 c2 派发前 materialize 的旧时序；`n>1` 停止派发并排空已启动任务后才结算。并行调度使用最多 `min(n, len(calls))` 个 worker；每调用在 dispatch 前检查 ctx，取消停止派发、把 ctx 传给已启动工具并排空。排空没有人为上界：工具必须 honor ctx，内核不以泄漏 goroutine 伪造终止。

TC-first 与 materialization：普通轮的全部 TC 连续宣布后才执行；break 在 TC/TR 期间停止后续 materialization，不自动写 round_committed，线程仍可 resume。已交付 TR 的 round_result 必已落库，恢复保留已记录前缀并仅补未记录调用的 unknown；全部结果已记录但未关闭的轮只补关闭。非持久运行保持原 history/TR 时序。maxIter terminal skip round 是唯一已知结局的例外：无 planner/approval/worker/Execute，先整体 durable close（Store）或构造完整 terminal history（non-Store），再同步 TC → skipped TR → Done。其 break/cancel 规则见 P1。

#### 工具执行 hook（冻结契约，issue #41；契约先于实现）

`WithToolExecutionHook(fn ToolExecutionHook) Option` 为这个 Agent 设置一个可选的同步回调，内核在自己派发工具调用的唯一执行入口前后各调用它一次。回调只认工具调用，不认文件、版本或任何卫星的概念。类型定义：

```go
type ToolHookPhase int

const (
	ToolHookPre ToolHookPhase = iota
	ToolHookPost
)

// ToolHookCall 是一次工具调用在固定时机交给回调的事实。Args 与 Result 是隔离副本，
// 回调改写不影响执行与入史。Post 时工具正常返回则 Result 非 nil、Err 为 nil；
// 工具返回 Go error 则 Err 非 nil、Result 为 nil。
type ToolHookCall struct {
	Phase    ToolHookPhase
	ThreadID string          // 临时运行为空
	Round    int             // 零基逻辑轮号，与 RoundContextRequest.Round 同口径
	CallID   string          // 模型给出的调用 ID，不作跨运行的持久操作 ID
	Name     string
	Args     json.RawMessage
	Result   *tool.ToolResult // 仅 Post
	Err      error            // 仅 Post
}

type ToolExecutionHook func(context.Context, ToolHookCall) (refusal string, err error)
```

回调为空时，串行与并行的原行为逐字不变：取消检查、审批、派发、结果限额与结算都照 P2-2 既有契约。装了回调时有效并发度为 1（`WithToolConcurrency` 配置大于 1 也按串行），走逐项审批与执行路径，不启动并行 planner 或 worker。找到且获准的工具在共享执行入口先调用 Pre；未知工具、审批拒绝与迭代上限跳过的调用不进 hook。Pre 返回非空拒绝文字时，内核产出带该文字的软结果交给模型，工具不执行；Pre 返回 Go error 时按工具硬错处理，走 P2-2 的 hardError 结算。Pre 成功后内核再查一次原执行 ctx 的取消状态，已取消则不执行，也不发 Post。

`Execute` 只由内核调用，用原执行 ctx 恰好调用一次；回调拿不到工具句柄、续执行函数或替换上下文的入口，所以不能改参、重试、推迟到回调返回之后执行，也不能绕开原取消链。执行返回或工具 panic 展开之后，内核立即同步调用 Post 一次，原 ctx 已取消时同样调用；工具 panic 与空成功沿用现有规则转成非空软结果，工具 Go error 的原因保留。Post 不能改写结果，也不能拒绝一次已经发生的调用；Post 返回非空拒绝文字、回调 panic 或回调 Go error 都算硬错，与已有工具硬错按最低声明索引合并。需要在取消之后收尾的回调自行派生有界的收尾 ctx，工具始终使用原取消链。

Post 返回后进入原结果限额与结算：持久运行先记单项 `round_result`，再交付 `ToolResultEvent`。break 语义沿用 TC-first 规则：普通工具声明批次内 break 不执行本轮工具；装了 hook 的串行路径在单项结果处 break 时，该项的 Post 已经完成，后续项不启动。未装 hook 的并行模式按本节原有顺序派发与排空。恢复运行时 Pre 与 Post 携带的轮号是 `i + sessionRoundBase(sess)`，内核不再把这个值叠加到持久记录的轮号上。

`ToolHookCall` 是回调入参，不新增 `AgentEvent`，不写会话日志，七种事件不变。接口没有回调链、优先级或按工具名匹配的配置；它只覆盖这个 Agent 直接派发的工具，不传播到其他 Agent：codemode 脚本内的调用、`agenttool` 起的子 Agent、工具返回后仍在运行的后台副作用，由各自的宿主或卫星接线。

- 公开测试替身包（脚本化 Provider、录制回放），让使用者零成本测试自己的 agent

#### 公开测试替身（P2-3 冻结契约）

`agenttest` 是公开、stdlib-only 的测试替身包；它只 import `llm`、`tool` 与标准库，绝不反向 import `agent`。它提供全局严格有序的 `ScriptedProvider`、`Recorder`/`Replayer` 和最小的 `ToolFunc`。`Request` 深拷贝并严格比较 messages、按名称排序的 tools 与 `llm.ApplyOptions` 后的 options；函数型 option 的身份不是契约。Chat 与 ChatStream 共享一个全局 Exchange 顺序，方法交替也必须匹配。成功的 ChatStream 在调用时保留步骤，迭代自然结束、已交付的 terminal stream error 或 nil-error chunk 后的 early break 才释放；保留期间的任意调用返回 `ErrConcurrentScriptUse`。脚本耗尽返回带方法和一基 step 编号的 `ErrScriptExhausted`；不匹配返回含零基全局 step、expected/actual method 的 `RequestMismatchError`（`ErrScriptMismatch`）；`Verify` 对未消费或 active stream 返回含 Next、Remaining、Active 的 `ScriptVerificationError`（`ErrUnverifiedScript`）。

录制 bytes 的 **v1 grammar** 固定不变：顶层 `version` 与全局有序 exchanges；每项有 canonical Request、method discriminator，以及 chat 或 stream response。stream 记录 chatstream outer error 与 iterator stream error 的独立位置和 completion 状态。六个 chunk DTO 都有 `type` discriminator（DTO 为形态无关的 JSON；录制编码与回放解码自 issue #24 起在内存中使用指针形态，grammar 字节不变），并保留 TextDelta 的 Text/OutputIndex、ReasoningDelta 的 Text、ToolCallStart 的 Index/ID/Name、ToolCallArgs 的 Index/ID/Delta、ReasoningItem 的 OutputIndex/Item、Done 的 FinishReason/Usage；Done Usage 的 nil 与非 nil 必须可区分。自然 iterator exhaustion 总是 COMPLETE（不要求 DoneChunk，Agent 以已装配工具调用判断终态）；已交付 terminal StreamErr 是可回放的 COMPLETE-WITH-ERROR；只有 nil-error chunk 后消费者 early-break、abandoned iterator 或 recorder read failure 是 INTERRUPTED，`NewReplayer` 必以 `ErrInterruptedRecording` 拒绝，绝不可将其回放成成功。`Bytes` 在 active recording 时返回 `ErrActiveRecording`。chunk 一律指针形态（issue #24），照原动态形式交付下游并正常编码进录制；`UnsupportedChunkError`/`ErrUnsupportedChunk` 已随值形态收紧删除。

error DTO 依次编码和重建 `context.Canceled`/`DeadlineExceeded`、`llm.ErrStreamingNotSupported` 哨兵身份、带 StatusCode/RetryAfter/Body 的 `*llm.APIError`、`llm.ErrStreamIncomplete` 与 `io.ErrUnexpectedEOF` 身份、`llm.IsNetworkError` 所认定的 timeout/temporary `net.Error`、`url.Error` 包装与 ECONNREFUSED/ECONNRESET/EPIPE，以及最后的仅 message generic error。回放必须保留相应 `errors.Is`、`errors.As` 或 `llm.IsNetworkError` 分类，包括 Codex 错误外层的 Kind/Code/RetryAt 与递归 cause 中的新身份。取消、capability 与 APIError 的分类优先级保持不变，Client.Timeout 与父 ctx timeout 仍排除；普通 io.EOF 不加入网络分类。未知 schema version、chunk/error type 或字段、非法 DTO 字段，均以 `ErrIncompatibleRecording` 类型化拒绝；多个 DoneChunk 原样回放；没有 Done 且没有 tool calls 的流按自然 exhaustion 成功。Replayer 同样严格执行全局 exchange 顺序、call-time reservation 和 Verify。

`ToolFunc` 直接暴露 `Definition tool.ToolInfo` 与 `ExecuteFunc func(context.Context, json.RawMessage) (*tool.ToolResult, error)`；每次 Execute 先深拷贝记录 args，`Calls` 返回受 mutex 保护的深拷贝快照。nil handler 返回普通 Go error，panic 原样透传，便于测试 Agent 的既有边界。

录制 bytes 是显式版本化契约：既有 **v1/v2/v3** 录制继续按各自冻结 grammar 读取；Recorder 写 **v4**，Replayer 读取 v1/v2/v3/v4（错误扩展见 Codex 节）。v2/v3/v4 对 parameters 使用 `ParameterSchema.UnmarshalJSON`，重建 carrier、composition、AP-schema、`$ref`、BooleanSchema 与 codec presence state，而不是扩展 v1 allow-list。v3 的 options/usage 键集按可选超集在原版本内演进（2026-11-05 Chat Completions 参数契约）：新增 llm.Options/Usage 字段进入允许清单并以可选键解码，旧 v3 录制缺键照常回放。v4 继承 v3 的请求、schema、options、usage 与 Codex grammar，仅新增 stream_incomplete 与 unexpected_eof 两个 error kind；它们只在 v4 接受，要求非 null 字符串 message，递归 cause 使用相同版本。未知 kind、额外/缺失/重复键或错误类型仍拒绝；旧 generic 文本不反推为新哨兵。

#### 工具热变更（P2-4，已裁决后生效）

- `Registry.Unregister(name string) bool`：按名移除，幂等，返回是否发生移除；运行期变更不提供 Must 变体。
- `Registry.Replace(t Tool) error`：同名严格换实现；校验与 `Register` 相同；名字不存在时报错（不做 upsert）；单锁内完成，观察者看不到名字缺席的中间态。
- `Registry.Apply(removed []string, added []Tool) error`：批量原子应用；先全量校验（schema、added 内部重名、added 与未被 removed 排除的现存名重名）再统一写入，任一失败零变更；removed 中未知名静默忽略。
- 可见性：默认 run 级广播快照 + 执行层下一解析点；`WithDynamicTools()` 开启后广播与执行统一在每轮迭代顶部（ctx 检查与 compaction 之间）生效，**取代 run 起点快照，含第 0 轮**。三个方法可在任意 goroutine、工具 `Execute`、审批回调、RoundContextProvider 回调中调用；Registry 从不回调用户代码、从不等待在飞执行、不新增 goroutine。
- Registry 是进程级共享状态：变更影响共享它的全部 Agent/线程；per-agent 工具子集属未来策略层。
- 历史与 Store：工具调用记录只含名字/参数/ID 配对，永不因变更改写；重放/Resume 不要求历史中的工具仍注册，再次点名已消失名字得到软错误 ToolResult。

#### Registry Info 冻结与读缓存（P2-5，已裁决 2026-10-28：2a + D3）

- `Info()` 按注册时刻不可变处理（业界共识语义，经外部调研裁决）：`Register`/`Replace`/`Apply`
  在取锁前调用一次 `Info()` 完成全部校验，随后深拷贝冻结为注册表内部 canonical，并把冻结
  schema 的序列化字节缓存于条目内。注册后工具实现修改自身状态、或 `Info()` 返回漂移值
  （含改名），均不影响已注册视图；需要刷新元数据时用 `Replace` 整体换实现（原子重算缓存）。
- `List()` 不再调用任何用户代码：返回排序快照的逐调用深拷贝（嵌套 map/slice/指针不与注册表
  共享），排序、空切片语义不变；`Get` 不变。Registry 任何方法在持锁期间不执行用户代码、
  不执行 schema 序列化；慢 `Info()` 不再阻塞写者，`Info()` 重入 `List` 或写方法不再死锁。
- 两层缓存：条目层（tool + 冻结 info + 序列化字节，插入后不可变）；聚合层（排序快照，写路径
  在同一临界区置脏，`List` 惰性重建，批量 `Apply` 折叠为一次重建）。重建只做排序与装配，
  深拷贝与 marshal 都在锁外。条目内序列化字节与 `List` 交付值的序列化逐字节一致；本轮无包外
  消费者，为后续适配器请求装配快路径预置。
- 注册时序列化失败即注册失败、零变更：现有校验严格覆盖序列化前置条件，该分支正常不可达，
  属防御性前置——把理论上可能的请求期失败移到注册期带工具名显式失败。

### Embedder（llm 包，冻结契约 2026-11-05，issue #5）

- **定位**：embedding 与 chat 同层，都是 provider 端点调用面；`llm.Embedder` 是独立小接口（非 `Provider` 的扩展方法），chat-only 适配器不受影响，不支持 embedding 的 provider 不实现它。agent 循环本身不消费 embedding；本契约服务于复用同一套 provider 管理（鉴权/baseURL/错误分类）的应用层。
- **接口**：`llm.Embedder{ Name() string; Embed(ctx, input []string, opts ...EmbedOption) ([][]float32, llm.Usage, error) }`。选项独立于 `llm.Option`：`EmbedOptions{Model, Dimensions}`（`WithEmbedModel` / `WithDimensions`），构造器给默认 model。返回向量统一 `float32`。
- **交付契约**：返回切片按**响应 index 字段重排**与输入逐位对齐，绝不按到达序（RAG 对齐硬约束，测试 pin）；adapter 必须校验 index 恰好覆盖 `[0,n)` 一次，否则类型化错误，不静默错位。一层 `Embed` 调用对应一次 HTTP 请求，**不自动切批**（如 OpenAI 单请求上限 2048 条输入，由调用方切批）。空 `input` 不发请求直接返回错误。
- **错误与用量**：非 2xx 复用 `*llm.APIError`（叶子错误，`Retryable()` 分类继承）；网络错误包裹返回。usage 映射到 `llm.Usage`（embedding 只有输入侧：`InputTokens`）。
- **实现范围**：`llm/openai` 提供 openai 兼容实现（`NewEmbedder` 复用 `ProviderOption` 与既有 HTTP 基础设施），同时覆盖 DeepSeek / Ollama(`/v1/embeddings`) / Jina 等兼容端点；glm 端点形状不同，不实现，需要时单独 adapter（duplication by design）。agent 循环、store、tool 均不引用本接口。

### Chat Completions 采样与工具参数（llm 包，冻结契约 2026-11-05，issue #6）

- **定位**：`llm.Options` 是 provider 无关的盲传载体。逐调用合并与冻结（issue #28，implemented）：ephemeral 每轮复制构造 options 后追加选定的逐调用批次，再进入单一 `freezeLLMOptions`；durable 保留 `configState.apply(a.llmOpts)` 路径，只追加 Model/Thinking 覆盖。测量、窗口选择、压缩、overflow recovery 与 ChatStream/Chat 均读取同一份冻结参数，循环不解释、不过滤字段。关联 WithLLMOptions、RunWithLLMOptions，参数传播验证见 `agent/run_options_external_test.go` 与 `agent/run_options_context_test.go`。本节其余类型与序列化条款仍归 llm 层及 openai/glm 适配器。
- **类型**：`Options` 增量字段全部指针三态(nil = 不发送):`MaxCompletionTokens *int64`、`TopP *float64`、`Seed *int64`、`PresencePenalty/FrequencyPenalty *float64`、`ParallelToolCalls *bool`、`ToolChoice *ToolChoice`。`ToolChoice{Mode ToolChoiceMode; Name string}`，Mode ∈ none/auto/required，Name 非空时序列化为指定工具对象形式 `{"type":"function","function":{"name":…}}`，否则为 Mode 的字符串形态；nil 与零值字面量 `&llm.ToolChoice{}`（空 Mode 且空 Name）均整体省略；四个命名构造函数使非法组合在选项层不可表示，`WithToolChoiceTool("")` 为不设置的 no-op。`Usage` 增 `CachedTokens int64`（`Add` 求和、`IsZero` 纳入、`String` 格式不变）。`Usage.Total()` 为 InputTokens + OutputTokens；上下文锚点不再加 CachedTokens 或 ReasoningTokens，这些明细不代表额外的一份上下文；累计 TotalUsage 只表示调用用量累计，不表示当前上下文长度（issue #19，2026-11-20）。
- **优先级与语义**：`MaxCompletionTokens` 非空时完全压制 `max_tokens`（o 系列拒绝 max_tokens，两者并存同被拒绝；`MaxTokens` 保留给旧模型与兼容端点）。`Seed` 尽力而为、随 provider 而异（OpenAI Beta 且官方 schema 已标 deprecated，最新模型可能忽略或拒绝；DeepSeek/Ollama/vLLM 等兼容端点仍有效）。`WithToolChoiceRequired` 的 footgun：required 阻止模型产出终止性文本，agent 循环终态判定是"本轮无工具调用"，故循环只能由 maxIter 终止。`ParallelToolCalls` 约束模型单轮产出形态，与 agent 层工具并行执行（P2-2）相互独立。
- **适配器范围**:openai 序列化全部新字段。glm 仅序列化 GLM 线格式存在的参数:`top_p` 读共享字段、调用级优先于构造器级 `glm.WithTopP`(后者保留签名、不再 clamp,值原样透传,越界由服务端拒绝,文档区间 [0.01,1.0] 限两位小数);`tool_choice` 仅发送 GLM 文档支持的 "auto",其余值丢弃并记 Debug 日志(对齐热换降级契约:线程不因参数不适配中断);`MaxCompletionTokens/Seed/presence_penalty/frequency_penalty/parallel_tool_calls` 在 glm 端不发送（GLM 线格式无此参数，字段惰性）。转换 helper 双适配器各留一份（duplication by design）。参数级热换降级以本节「适配器范围」条款为准——既有降级契约表只约束推理内容块（ReasoningBlock/ReasoningItemBlock）的出站转换，不覆盖线格式参数；`config_changed` 字段域冻结为 {model,thinking,provider}，参数不适配时 glm 丢弃而非报错，是内容块降级“线程必须活”原则在参数层的对应物。
- **观测**：`Usage.CachedTokens` ← openai `prompt_tokens_details.cached_tokens`（非流式与流式最终 usage 块均有）；glm 同名响应字段（非流式有、流式 chunk 无 details，缺省为零）。`finish_reason` 的唯一暴露面是既有 `DoneChunk.FinishReason`（openai/glm 流式均填充；glm 先将 network_error/model_context_window_exceeded 升级为 APIError）；非流式 `Chat` 不返回 finish_reason（openai 记日志丢弃、glm 错误分类后丢弃），agent 非流式回退按内容合成 stop/tool_calls，循环终态判定从不消费 finish_reason。
- **测试**：wire 级 httptest、表驱动、stdlib-only：每个新字段"设置时在场、nil 时缺席"（ParallelToolCalls 的 false 必须在场）；MaxCompletionTokens 压制 max_tokens；glm 非 auto tool_choice 丢弃；CachedTokens 双路径映射；双适配器测试文件与 helper 各自独立维护。

### P3 生态
- MCP 桥（基于官方 `modelcontextprotocol/go-sdk`，独立子包；P3-3 review 修订中）。`mcp` 的 Go package 名为 `mcpbridge`，是 client-only、tools-only 的静态发现桥：`Connect(ctx, registry, transport, Config{Namespace}, opts...)` 分页发现并一次性注册 wrapper；变更前置由「Registry fresh、未发布且完全静止」放宽为「Connect/Refresh 期间不得有并发的外部 Registry 变更作用于同一 namespace」（文档语言，不加锁强制；越界操作由 `Apply` 查重兜底报错）。不自动订阅 list-changed：`Refresh(ctx)` 手动重新分页并对账**自有集合**（新增注册、消失反注册、变化 Replace，一次 `Registry.Apply` 原子落地并同步改写自有集合）；拉取或 Apply 失败时注册表与自有集合双双保旧。非自有 `ns__` 前缀名（`Register` 只拒绝完全重名、前缀不设防）永不触碰：撞名列入 Refresh 摘要冲突清单、该名不落地、其余照常。未 Refresh 窗口内 stale tool 的 protocol error 是硬错误；Refresh 后注册表未命中走内核软错误。SDK `MultiRoundTrip.Disabled=true` 是冻结前提，`NeedsInput` 映射为一次软错误且 bridge 零 retry。最终工具名为 literal `${Namespace}__${remoteName}`，namespace 与最终名必须匹配 `^[A-Za-z0-9_-]{1,64}$`（namespace 还不得含 `__`）；不转义、截断或加后缀。

  `mcp.WithApprovalRequired(true)` 默认要求全部 bridge tools 审批；显式 false 时，也只有 `annotations != nil && annotations.ReadOnlyHint && (annotations.DestructiveHint == nil || !*annotations.DestructiveHint)` 的可证明只读工具可免审批，其他 annotation 组合仍要求审批。参数 schema 采用 recursive typed fields 与 name-sorted carrier：bridge 将 SDK `map[string]any` canonical-marshal 后交 `ParameterSchema.UnmarshalJSON` 重建 presence state；仅 decoded-object root、命名、marshal/projection structural error fail closed 且零注册，provider 接受度独立。

  Execute 对非法 JSON、null、数组或标量参数返回软错误且不发 RPC；MCP `IsError` 和 `NeedsInput` 是软错误，protocol、transport、context、wire/decode 与 marshal 错误是保留 `%w` 的硬错误。文本 content 按顺序以换行 join；image/audio、resource link、embedded resource 生成已转义的单行 placeholder，并在 `ToolResult.Data` 生成带原 content index 的 `{"mcp_content":[...]}` envelope；embedded text 仍在 Content。StructuredContent 紧凑 JSON 为最后一个片段；未知已解码 dynamic content 或 nil embedded resource 为整项软错误。placeholder 对 `\\`、`"`、CR、LF、`]` 分别转义为 `\\\\`、`\\"`、`\\r`、`\\n`、`\\]`。`WithResultDataLimit` 默认 1 MiB，非正值在 Connect 前拒绝；每个 entry 按最终累计 JSON 大小预检，恰好上限接受，超限以 omitted placeholder 代替，且全部省略时 Data 为 nil。

  工具 `OutputSchema`、top-level Title/Icons、content Annotations、ResourceLink Icons 及所有 `_meta` 均丢弃；progress notification 静默丢弃。Close 的公开前置是调用方先取消并以精确 join 信号等待所有 in-flight Execute 返回；不支持 Close 与 Execute 并发。Close 先反注册自有集合中当前注册体仍是本桥 wrapper 的名字（被 `Replace` 过的所有权已转移、不动），再委托 SDK session Close；Connect 失败路径清理已注册部分。`mcp/README.md` 记录这些边界、Data 仅供 live `ToolResultEvent`（history/Store 只有 Content）和静态生命周期。

#### MCP client bridge（P3-3 冻结契约）

| MCP 输入或结果 | bridge 映射 |
|---|---|
| static discovery + 手动对账 | 连接时分页 `tools/list`；不自动订阅 list-changed。`Refresh(ctx)` 手动重新分页并对账自有集合（新增注册、消失反注册、变化 Replace，经一次 `Registry.Apply` 原子落地并同步改写自有集合；拉取或 Apply 失败时注册表与自有集合双双保旧）；非自有前缀名永不触碰，撞名列入摘要冲突清单、该名不落地、其余照常。`Close` 先反注册自有集合中当前注册体仍是本桥 wrapper 的名字（被 `Replace` 过的所有权已转移、不动），再关 session；Connect 失败路径清理已注册部分。已删除 remote tool 的 protocol/transport error 在未 Refresh 窗口内仍是 Go hard error；Refresh 后 Get 未命中走内核软错误。 |
| request args | 只接受 JSON object（`{}` 合法）；invalid JSON、null、array、scalar 为 soft result，零 RPC。原 ctx 传给 `CallTool`；bridge 不 retry/redial。 |
| `IsError` / `NeedsInput` | 都是 soft ToolResult；后者内容固定为“v1 不支持 MCP input-required continuation”，并因 `MultiRoundTrip.Disabled:true` 精确一次 call。protocol、transport、ctx、nil result、SDK wire/decode 与 structured marshal error 都保留 `%w` 为 hard error。 |
| text | 保持 content 原顺序并以 `\n` join；不写 Data entry。 |
| image / audio | 分别写 `[mcp:image mimeType="<escaped>" bytes=<n>]`、`[mcp:audio mimeType="<escaped>" bytes=<n>]`，并写带原 content index、type、mimeType、JSON-base64 data 的 Data entry。 |
| resource link | 写 `[mcp:resource_link name="<escaped>" uri="<escaped>" title="<escaped>" mimeType="<escaped>"]`，Data entry 带 index、uri/name/title/description/mimeType/size。 |
| embedded resource | 写 `[mcp:resource uri="<escaped>" mimeType="<escaped>" bytes=<n>]`，其 nonempty text 紧随该行；Data entry 带 index、uri/mimeType/blob JSON-base64，text 不重复进 Data。 |
| StructuredContent / decoded mapper failure | StructuredContent 紧凑 JSON 是最后一个 Content 片段；未知已解码 dynamic content type 或 nil embedded Resource 是整项 soft error、不返回 partial success。 |

`<escaped>` 按 rune 将 backslash、quote、CR、LF、`]` 分别写为 `\\`、`\"`、`\r`、`\n`、`\]`，其余 rune 原样写入。因此远端字段不能闭合 placeholder 或注入另一行。Data envelope 形状为 `{"mcp_content":[...]}`；image/audio entry 无论 mimeType 或 data 是否为空，均固定有 `index`、`type`、`mimeType`、JSON-base64 `data` 字段。`WithResultDataLimit` 对每次候选 entry 的最终累计 JSON 编码预检，默认 1,048,576 bytes，恰上限接纳，超一 byte 的 entry 改为 `[mcp:<type> omitted: bridge data limit]`（embedded text 仍保留）。没有接纳 entry 时 Data 为 nil。OutputSchema、top-level Title/Icons、content Annotations、ResourceLink Icons、工具/调用/content/resource `_meta` 全部 drop；不接受 per-call `_meta` 注入，progress 也不发 event/content/data。

**SDK v1.7.0 discovery boundary:** `ClientSession.ListTools` unconditionally logs and silently excludes a tool whose inputSchema has an invalid `x-mcp-header`: an annotation on a non-string/integer/boolean property, a non-string/empty/invalid HTTP-field-name value, or a duplicate case-insensitive header value at any property nesting. The bridge cannot observe or reject those filtered rows. Server authors must fix the annotation; a future SDK option is the only v1 escape. This is an SDK-boundary limitation alongside decoded-map duplicate-key/order/numeric-token loss, and provider acceptance remains independent from schema representability.
- agent-as-tool（已完成；issue #28 逐调用扩展 implemented）：卫星包 `agenttool` 冻结为 `agenttool.New(*agent.Agent, Config) tool.Tool`，Config 包含面向父模型的 Name、Description、RequiresApproval，以及宿主配置的 RunOptions。schema 固定 required `input:string`；每次 Execute 只调一次 Run，按顺序提取 `*llm.TextBlock` 的最终文本，Data 为 nil。RunWithMaxIter 支持全部子运行，可与 WithThread 配合；RunWithLLMOptions 和 RunWithSystemPrompt 仅支持 ephemeral 子运行，与任何 WithThread 组合都报 ErrRunOptionConflict。生成持久子线程须显式配置 WithThread("")，只给 child 配置 Store 不会自动创建线程；固定非空线程 ID 会累积历次委派历史，破坏每次 Execute 无状态承诺。子任务资源仍由宿主构造，预算分别计数。malformed input、截断、无文本是软结果，子 Run／ctx 错误以 `%w` 硬传；每个 adapter 用单槽 gate 串行，多个 adapter 共享 child 时不互锁，共享协作者须支持并发。不转发子事件或线程 ID，不增加 pool 或 retry，父层只见最终 ToolResult；预算透传验证见 `agenttool/run_options_test.go`。
- README + `examples/`（本轮完成目标）

### Backlog（按需）
结构化输出（JSON schema）；花费上限；原生 Anthropic / Ollama 适配器；更丰富的人工介入（改写、批准后继续）。

### 永不做
模型训练/微调、图形界面、内置 RAG、图编排引擎。

### 扩展包（内核之外，独立演进的卫星包）
记忆包（情景/语义记忆）、自进化包（程序记忆：从轨迹总结经验、改进提示词、学新工具）、工具集包。验收标准：这些包落地时内核 diff 为零。

`skills/`（已落地）：stdlib-only 技能加载卫星——目录扫描 + SKILL.md 扁平 frontmatter 子集 + opencode 形态分发工具；契约见 skills/README.md；内核 diff 零。

`modelmeta/`：models.dev 派生的模型窗口数据卫星，提供随包快照和显式刷新；普通 provider 取 v1，Codex OAuth 的 `openai-codex` 取显式加入的实验 v2，合并为一份目录，首版包含该专用目录。窗口表交给宿主构造 provider，名字解释仍由 provider 负责。依赖从卫星指向 `llm` 公开接口，内核不导入卫星。两源都成功才更新，目录年龄取成功取得并验证结构的两个时间中的较早者；宿主把同一目录的 Guard 结果接入 Agent 后，每次窗口查询检查年龄，默认 30 天且可调整，到期返回未声明；已开始轮次的预算保持不变。详细契约见 [modelmeta/README.md](../modelmeta/README.md)，内核代码改动为零。

`fileversion/`（设计中，issue #41）：工作区文件版本卫星，管理自己的内容寻址存储、版本日志、分线、恢复与回收，为 agent 修改过的文件提供带分支的版本管理，用户和模型都能从任意旧版本接着做。宿主用 `agent.WithToolExecutionHook` 接入直接工具调用，自行管理运行时机、审批与会话绑定；脚本内调用、子 Agent 和工具返回后的后台副作用由各自的宿主或卫星接线。内核不导入该包；卫星有自己的追加日志，不复用会话日志（`store.Store` 的记录种类白名单不加节点种类）。内核为它新增的只有两处：P2-2 的工具执行 hook，与 JSONL 后端的 `SyncThreadRecord`；卫星交付时内核 diff 为零。详细契约随实现落在 fileversion/README.md；产品决定、放置设计与评审记录见 issue #41。

## 6. 关键调研结论（2026-09-09）

- 事件分类、只读事件 + 包装器扩展，均与业界共识一致（OpenAI Agents SDK / Vercel AI SDK / PydanticAI）。
- 截断教训：只掐头不留尾是 bug 来源（Hermes 案例）；按上下文占比限幅（openclaw 30% 规则）；上游 API 不会静默截断（Claude 超限直接报错），限幅必须发生在本层。
- 压缩参照 Microsoft Agent Framework：策略组合（丢最老工具组 → 滑窗 → 摘要），在 token 预算下依序执行。
- 持久化参照 LangGraph（线程/检查点）与 Temporal（事件回放，恢复时不重新执行不确定操作）。
- 行业正在把本层命名为 "agent runtime" 并与 agent 逻辑分离——本项目方向与行业收敛一致。

## 7. 当前状态（2026-09-10）

- 模块 `github.com/dailz1/go-agent`，Go 1.26，git 已建（main，基线 `d5281c9`）；kernel package closure 维持 stdlib-only，MCP SDK 仅允许位于未来 `mcp/` packages。
- 已有能力：基础循环、流式事件、工具注册与审批、429/5xx/网络错误重试（有上限）、openai/glm/openairesponses 适配、token 用量统计、完整测试（7 包全绿）。
- 工具结果截断（单结果 ≤ max(128, 有效窗口 W×30%) rune，50/50 掐头留尾；未声明模型时 W=构造窗口，默认 8192）。
- 历史预算管理（触发线=混合估算 token 数超过有效窗口 W×threshold%，issue #19，2026-11-20：Compactor 策略预算仍为 rune，见 P1「用量锚定预算」；W 见 P1「模型上下文窗口声明与有效窗口」，默认构造窗口时即 80%：折叠老工具组→滑窗，可选 AI 摘要（provider 不在构造期注入，跟随 `Compact` 调用面携带的当轮生效 provider 与 options）；恒保护 system/首末 user/最近组；Compactor 接口可手动对任意历史执行）。压缩只消费工具结果文本：压缩后的替代历史不携带工具结果图片（与用户侧图片在压缩中的处理一致）；压缩窗口预算按图片字节数计入工具结果图片。
- 近期变更：已删除 provider factory 死代码；`Run` 已并入 `runStreamInternal`，形成单一执行路径。
- 事件/History 契约已更新：maxIter terminal tool calls 以 TC + deterministic skipped TR 公开，Store 与非 Store 的 Done History 相同且可 paired continuation。`DoneEvent.History` 是完全历史的 canonical snapshot；OpenAI Responses reasoning items 不单独成为 AgentEvent，故 consumer/test fold 在 Done snapshot reconciliation，而非宣称 raw event stream 独立编码所有 assistant blocks。覆盖位于 `agent_fold_test.go`、`reasoning_order_test.go` 及 persistence stream tests。
- Store v1 契约已裁决冻结（2026-09-10）：内核自动持久化（WithStore/RunThread），双提交点（run-start/round-commit），规范记录日志（run_started/agent_event 信封/round_commit/error，含 schema 版本、record_id、逻辑序号），检查点为可重建加速器（History + next_seq），乐观并发 + record_id 幂等，v1 单进程每线程串行，JSONL fsync 先于确认/撕裂尾截断/内部损坏报错。设计经对抗评审 st_01a08a3f：D1 按其修订采纳内核写入与生命周期记录；检查点定位按 M1 修正为加速器（原“正确性必需”论证有误，CompactionEvent 本身可全量重放）；HITL 中断等待仍留 Backlog。Store v1 已实现并提交：agent 侧 16feb3b（WithStore/RunThread/ResumeThread/RunThreadStream），store 契约实现 dfb7803。
- OpenAI Responses 适配器已实现并提交（fe2c7d6，llm/openairesponses）：typed items、store:false 全量回放、reasoning items（含 encrypted_content）；内置工具/结构化输出/previous_response_id 不支持（v1）。
- 工具调用事件采用"先宣告后执行"顺序：同轮的全部 `ToolCallEvent` 连续发出后再逐个执行，跨轮因此可分辨（2026-09-10 裁决）；取消或首个调用硬失败时，已宣告调用随 assistant 消息完整可重建，`ToolCallEvent` 语义为"模型请求的宣告"而非"已执行"。交付是同步的：消费者未确认宣告会推迟对应执行，在宣告批内提前断开则本轮不执行任何工具。
- 已落地工具结果截断与历史预算管理（Compactor），聚合溢出已知限制关闭；残余：保护组可能无法满足传入的 rune 目标；测量之后的消息、瞬态快照和输出保留情况仍有估算误差；无锚点路径使用原 rune 启发式，所有路径均不保证 Provider 必然接受请求。
- P3-1 已扩展 `tool.ParameterSchema`/`Property`：typed recursive schema、nullable canonical codec、carrier、presence state 与 marshal/Registry cycle safety 均已落地；旧公开模型构造值的 JSON 保持 byte-exact。
- 工具热变更（P2-4）已裁决并落地：Registry Unregister/Replace/Apply、Agent `WithDynamicTools()` 轮级刷新、Bridge Close 反注册与手动 `Refresh`；P2-2 广播快照默认行为不变，P3-3 静态发现条款按手动对账语义修订。

## 8. 状态更新（2026-09-20）

- （2026-11-28，issue #28，implemented）新增 RunWithMaxIter、RunWithLLMOptions、RunWithSystemPrompt；预算默认及无效值统一为 25，后两项限 ephemeral，与 WithThread 的同步冲突遵守 ErrNoStore 优先。agenttool.Config.RunOptions 透传四项选项，恢复与历史入口保持构造预算，本批行为测试已通过。
- 路线图 P0–P3 全部闭环，已发布 v0.1.0（tag 于 `f064c63`）；§5 的 C10 修订（maxIter 终局轮宣告 ToolCallEvent + 确定性 skip ToolResultEvent，零执行零审批）已落地为 `agent/max_iter.go` 与折叠契约的 Done reconciliation（`DoneEvent.History` 为权威快照）。
- 仓库结构：pkg/ 目录废除，五包提升至模块根（`agent/`、`llm/`、`store/`、`tool/`、`agenttest/`）；卫星包 `mcp/`（包名 `mcpbridge`）、`agenttool/`、`examples/` 平铺于根；import 路径为 `github.com/dailz1/go-agent/<pkg>`。
- 内核闭包（agent/llm/store/tool 零第三方依赖）由 scripts/kernel-closure-guard.sh 与 CI（.github/workflows/ci.yml，battery + kernel-closure 两 job）永久守护；`go list -m all` 现为 14 行（MCP SDK + 传递依赖），属预期形态。
- 许可证：MIT（LICENSE）；知识库 AGENTS.md 已于 f064c63 重生成（root + 6 包），锚点经机检。
- （2026-10-29）Run/RunStream + WithThread API 重塑落地：`RunThread`/`RunThreadStream` 删除，持久化路由统一为 `Run`/`RunStream` 的逐调用 `RunOption`——`WithThread("")` = 内核生成线程、`WithThread(id)` = 续接（首调即创建）、缺省 = 一次性运行（配置了 store 也不触碰 store、`ThreadID` 为空）；`WithThread` 未配 store 时同步返回 `ErrNoStore`（含空串），与 `ResumeThread`/`SettleThread` 等同规；重复 `WithThread` 后者胜。agenttool 以 `Config.RunOptions` 透传（仅期望 `WithThread("")`，固定非空 ID 破坏每次 Execute 无状态承诺）。裁决：D1 直接删除（不留过渡期）、D2 同步 `ErrNoStore` 含空串、D3 `Config.RunOptions` 透传 + 文档约束（2026-10-28）。
