# codemode 设计契约

本文记录 codemode 卫星的设计契约：它是什么、五项已裁决的决策、核心机制如何运作、实现与测试的覆盖边界，以及接线者需要的默认值与前置条件（见 §7 能力与预算与 §8 测试覆盖）。设计基线：go-agent v0.4.0（6f96b1f）；goja 固定源码 f493a2b600d62d18dc5ee168cd1178ae635b0470。完整推导过程（三轮对抗评审、13+5 项发现、delta-2 复审）在评审档案中，本文只收结论。

## 1. 这是什么、解决什么

模型逐个调用工具时有三笔固定成本：每个工具的 JSON Schema 全量随每轮请求广告；每次调用单独一轮往返；工具的完整返回结果全文写进对话历史。工具数量大或批量处理数据时，这三笔账撑爆上下文。

codemode 把三笔账一起省：模型只看到一个 `run_code` 工具，写一段 JavaScript，脚本在进程内的 goja 解释器里运行，通过受控 Host 桥调用业务工具；脚本自己过滤汇总，只有 `return` 的终值（加显式挑选的图片）进入模型历史。2026-11-16 owner 定调：这是 agent runtime 底座的能力面，按底座逻辑取舍，不需要应用场景来论证。

## 2. 五项已裁决决策（2026-11-26，全部按推荐执行）

1. **工具面（D0）**：独立 modelRegistry。模型侧只剩 run_code，原工具不能直接调；紧凑声明常驻 Description，默认预算 8192 runes。备选 additive 已否决：它只省中间结果和往返，不省 schema 广告。

   紧凑声明必须同时包含工具用途和调用签名（2026-11-29 增补，issue #30）。默认 JavaScript 后端在签名前写一行 `//` 用途注释；连续空白或控制字符折叠成一个空格，去掉首尾空白，归一后为空时使用 JSON 字符串形式的工具名。声明中的用途不截断、不提取首句；其余字符保留，`*/` 在行注释中无需转义。启用脚本内发现时（issue #38），默认按名称升序逐项试放完整声明及附注，装不下的项省略，描述明示内联数、省略数和查询入口。启用 `WithResidentTools` 时（2026-12-26 增补，issue #64）：常驻名单按给定顺序排在最前且必须整体装下，其余工具仍按名称升序逐项试放、装不下即省略；`listTools` 分页沿用同一顺序；没常驻上的名字由 `ResidentMisses()` 带上原因上报。`searchTools(query, limit?)` 从绑定的 generation 查名字及用途，与 toolsearch 共用 `internal/bm25`；`searchTools` 与 `describeTool` 的字符串参数必须是平字符串：Goja 的拼接表示（`concatString`，常见于用 `+` 拼出且超过 32 个 UTF-16 单元的值）在读取前就按类型拒收并抛 `args_invalid`，因为它的读取开销随拼接次数增长而与长度无关；`searchTools` 的平字符串最多读取 257 次，读到第 257 个合法 rune 即按超长拒绝，读取中遇到未配对 UTF-16 代理项则抛 `args_invalid`，合法代理对计一个 rune（2026-12-04 增补，issue #38；2026-12-05 增补，issue #40）；toolsearch 的直连装载不改变已接纳脚本的目录。`listTools(offset?, limit?)` 分页返回名字和可截短的 `descriptionPreview`，`describeTool(name)` 返回完整用途、声明与附注（`Notes` 后接 `Diagnostics`）。省略项仍可调用；`WithToolFilter` 限制可见与可调用范围。若候选名含非法 UTF-8 或在 JSON 投影后重名，拒绝整代。说明、目录行、诊断摘要、入选声明及附注、格式字符与后台 `wait_code` 描述共用 `DescriptionBudget`。默认只有固定部分超限才报预算硬错，宿主可调高预算；启用 `WithResidentTools` 时常驻集合装不下同样报预算硬错（2026-12-26 增补，issue #64），Connect 与 Refresh 一致。legacy 仍沿用完整目录与旧超限硬错，宿主可用 `WithToolFilter` 筛选目录或调高 `DescriptionBudget`。Connect 构建失败不注册 wrapper，Refresh 构建失败保留旧目录。
   后台工具面（2026-11-30 增补，issue #35）。宿主显式调用 `WithBackground(lifetimeCtx)` 才同时注册 `run_code` 和无需审批的 `wait_code`；后者可用 `WithWaitToolName` 独立改名。每份新脚本仍遵守原外层审批，wait 只观察或停止同一次执行，嵌套敏感调用仍逐次审批。两个 wrapper 都禁止从脚本内调用。Refresh 只替换提交 wrapper，等待仍按 handle 查询原代执行。
2. **审批粒度（D10）**：双层。整段代码由内核循环批一次（`RequiresApproval=true`）；代码内每个敏感工具逐个审批，读当次调用 live 句柄的元数据，嵌套审批串行。依据是内核既有逐工具 fail-closed 契约——卫星若不保留它，等于造了一条绕过内核策略的新路。Microsoft 的捆绑审批是行业主流简化项，已知取舍。
3. **超时语义（C）**：有界等待。三个独立时钟（60s 总执行 / 1s 等 VM 退出 / 5s 等宿主排水）；到点返回软错误并如实标注清理状态，未退出的工作继续归 CodeMode 监督、占住 MaxLiveRuns 槽位，Close 等真实退出。

   2026-11-30 增补（issue #36）：墙钟按积分计费。每个嵌套调用的 approving 阶段——从 CallApproving 发出到该调用审批结算，含审批槽排队与回调执行——不消耗墙钟，窗口时长累计进 approval wait，deadline 为接纳时刻 + WallClock + 累计 approval wait；前台 timer 在审批结算的同一短锁内重挂，超时注册仍受首个终因优先约束。外层 blob 审批发生在 Execute 之前，维持在预算外。审批等待使响应时长失去墙钟上界，配套每个 approving 阶段一段 ApprovalWaitTimeout 倒计时（默认 2 分钟），到点该调用按 denied 结算并标注 auto-denied；被放弃的回调继续占用 worker 与审批槽直至真实返回，其迟到裁决只作诊断。
4. **晚到硬错误（D12）**：首个终因优先。终止原因在同一短锁内首次登记选定；之后到达的一切硬错误只记诊断，包括响应尚未返回的排水窗口。理由是停止、清理、响应共享一个稳定原因。
5. **投影（D11）**：Data 只给脚本；模型只拿 `return` 终值加显式挑选的图片；外层 `Data` 恒为 nil；没有"全部中间结果兜底透传"的开关。

行业对照（六项目固定 commit 源码调研）确认五个推荐都在行业包络内；审批与晚到错误两处比主流严，偏离点有专项披露。

## 3. 交付形状与移动部件

卫星包 `github.com/dailz1/go-agent/codemode`，内核四包零改动，kernel-closure-guard 零改动，唯一第三方依赖是固定版本的 goja。

**执行器协议（executor.go）**：`Executor` 三方法接口（Profile / RenderAPI / Run），语言无关。当前交付进程内 Goja 和 Linux subprocess 后端，下游可实现其他执行器。`Host` 接口三个方法——Submit（准入或立即拒绝）、Reserve（owner 阻塞取下一个已预留投递的完成）、FinishDelivery——把"排队不等于获准投递"写进契约。

内置 `*GojaExecutor` 和 `*SubprocessExecutor` 自动启用发现；第三方执行器须实现 `DiscoveryExecutor` 并显式传入 `WithExecutorDiscovery()`，单纯嵌入内置类型不启用。发现模式按工具单独调用 `RenderAPI`，执行时向第三方传目录副本与仅本次执行有效的代内排名回调；legacy 仍批量渲染并调用 `Run`。

**Host 桥（bridge.go）**：执行记录持有准入门、投递门、计数器（callsSubmitted / pendingCalls / deliveriesInFlight / hostOutstanding）、宿主 worker 池、审批槽、图片表和 stdout 预算。`e.mu` 是停止转换与投递预留共享的短临界区，绝不在持锁状态下执行用户代码、工具调用或 resolver 入口。墙钟按 §2-C 的积分在审批结算点于同一短锁内重挂，墙钟驱动 goroutine 把当前 timer 的到期换算成首因注册与稳定唤醒（D1c 采纳时另有倒计时驱动）。

**goja 适配器（goja.go）**：单 owner 循环。创建 VM 后、运行任何代码前注册非阻塞 Interrupt 并禁用所有解析入口的 source maps（否则 goja 解析器会按 sourceMappingURL 读文件）；用提前保存的原始 `Promise.prototype.then` 安装宿主 continuation；每完成一次预留投递就重入 runtime 让 promise jobs 跑到静止（`Runtime.leave()` 在顶层返回时清空 jobQueue）；终值用增量编码器在 OutputBytes 预算内逐项写出，超预算置 ValueOmitted，不构造整串再截断。

**生命周期（codemode.go / tool.go）**：不可变 generation + 绑定它的 `run_code` wrapper；Refresh 在生命周期锁内完整构建 g2、确认所有权、Replace 单点发布。supervisor 驱动一次执行到响应结算，cleanup_incomplete 时转后台继续监督。

### 后台观察与结果保存（2026-11-30 增补，issue #35）

`YieldAfter` 默认 10 秒，只限制单次观察，不保证整轮返回时间。`WallClock` 从接纳起限制整次执行（默认 60 秒），yield、wait 和无人等待的时间都计入，wait 不续期；嵌套审批的 approving 阶段按 §2-C 的积分豁免，deadline 与前台共用同一累计变量，`remaining_ms` 恒为 max(0, WallClock − (elapsed_ms − approval_wait_ms))，`approval_wait_ms` 单独随 envelope 上报并在终局发布时冻结。首次 yield 提交时，同一短锁将取消权从提交 caller 转交给宿主的 `lifetimeCtx`；转交前 caller 取消会停止执行，转交后只保留其来源 values，宿主须保证 values 与审批回调可以跨轮次使用。后续 wait 的取消只结束该次观察，不推进 stdout cursor，也不停止执行。

普通 wait 接受 `run_id`、可选整数 `wait_ms`（0 到 `YieldAfter` 的毫秒数）及可选 `terminate`。一次执行只允许一个普通观察；合法 terminate 绕开观察槽、立即返回控制 metadata，重复停止不再触发 Interrupt。首次停止唤醒已有观察，观察提交时按最新停止或终局状态返回。stdout 按 UTF-8 字节偏移增量交付，仅在回复提交时推进；所有预算以执行为单位累计。

后台默认 4 个 live 槽（前台 2）与 32 个 record 名额。只有 owner、worker、delivery 真实结束才释放 live 槽；软终值已提交且真实退出时立即释放 record 名额。未交付终值自发布起最多保留 10 分钟，读取不续期；过期删除 payload，仍在清理的执行继续占用两项名额。Close 关闭提交及等待入口，停止 live 执行，等待真实退出、supervisor 和已登记操作结束，再关结果回收循环与 observer。

| handle 状态 | 普通 wait | terminate |
| --- | --- | --- |
| 执行中，终局尚未发布 | 单个观察槽；可返回 running、stopping 或 finishing | control：requested 或 already_stopping |
| 已发布且 payload 保留 | completed 或 failed；首次 internal 走 Go error | control：already_terminal，附首因和清理状态 |
| payload 过期，清理仍在进行 | result_expired，附首因和清理状态 | 同左，无控制副作用 |
| 已回收、未知或属于另一实例 | run_unavailable | 同左，无控制副作用 |

过期前固定的快照可完成当次回复；不可用状态不触发自动重交。handle 只在原实例内有效，实例和宿主重启后均不能恢复；外部副作用仍可能已经发生。

## 4. 授权路径（裁决 B，逐调用）

1. worker 从队列取出任务；停止先到则该调用 `cancelled_before_start`，不计副作用。
2. `source.Get(name)` 一次固定句柄 t；同一 t 上读一次 Info 并拷贝元数据。
3. 校验 info.Name 与请求名一致；把当次 Parameters 规范编码与 generation 指纹比较，不一致返回 `catalog_stale` 软错不执行。RequiresApproval 从 live Info 读，从不读 generation 缓存——权限变更即时生效。
4. fail-closed 审批：无回调即拒绝；回调拿副本，改参无效；panic 归宿主集成硬错误。嵌套审批的等待按 §2-C 积分豁免墙钟；积分分不清真人决策与慢速自动策略，慢策略的延迟会成为脚本的免费时间，上界为 MaxCalls 次等待之和，宿主通过 approval_wait_ms 观测识别。
5. 短锁内检查停止门并登记 started（启动执行的线性化点）；解锁后执行已授权的旧 t。批准期间发生的 Replace 仍执行被批准的旧句柄，下一次调用才解析到新句柄。

## 5. 投递预留协议（D13 + delta R1）

worker 完成后只把纯数据完成记录送入 inbox——入队不等于获准投递，worker 从不触碰 resolver。VM owner 调 `Reserve()`：在停止门共用的短锁内检查投递门，门开则登记唯一预留（DeliveriesInFlight++、pendingCalls--），门关则丢弃该数据继续等停止。预留成立后，即使门随后关闭，这次完成仍必须进入它的那一次 resolver 入口；入口在锁外执行，可被 Interrupt 立即打断。入口返回或异常退出后递减计数；停止后的投递只产生 `late_delivery_finished` 元数据。顶层 continuation 触发即 `ScriptSettled`：pendingCalls 归零进入正常收尾，否则选 `unawaited_calls` 终因并停止运行。完成判据是 continuation 已触发，不是队列为空。

## 6. 错误模型（D12）

工具级软错（Status=error、denied、not_found、catalog_stale、单调用超限）脚本可 catch，结构化 result 保留；编码工具参数时，字符串值中遇到未配对 UTF-16 代理项便在提交前以 `args_invalid` 拒绝，脚本可显式调用 `.toWellFormed()` 后重试，stdout 和脚本返回值则将每个未配对项写作 U+FFFD 后继续读取，按实际写出的 UTF-8 字节数计入各自预算（2026-12-05 增补，issue #40）；编译错误、未捕获异常、result_encoding、总量耗尽是终局软失败；deadline、取消、unawaited 是带原因和清理状态的软错误；宿主侧 Go 硬错误在终因尚未选定时向上传播中断 Agent 轮次，终因选定后只作诊断。全部外层结果 Go error 为 nil（硬传播除外），与普通工具软错契约一致。

后台硬错误交付（2026-11-30 增补，issue #35）。首个普通观察以 Go error 传播先胜出的 internal 故障，不返回 ToolResult，也不计终值已交付；当前 Agent Run 中断，此调用之后的同批 sibling 即使已有副作用，其结果也可能没有进入历史。再次普通查询仍保留的结果时，返回 soft failed（`hard_fault`、`hard_error_delivered`）；该次提交才计终值已交付。terminate 与过期查询不消费首次传播权。

后台观察事件（2026-11-30 增补，issue #35）。`background_started` 只在首次转交时发出；`observation_returned` 标记已提交的普通观察，包括首次硬传播；`terminal_recorded` 标记稳定终局；`result_expired` 标记 payload 到期。事件仅带 metadata，队列满时可丢失。`response_returned` 仍只标记首次提交返回；正常后台工具完成不算晚到，`Snapshot` 分别报告后台 live 数和未过期终值数。

## 7. 能力与预算（D5/D6）

`DescriptionBudget` 默认 8192 runes，按实际发布的描述计数；启用后台时包含 `wait_code` 的完整描述。省略声明只改变广告，不影响该代的调用权限。默认行为：声明按名称升序试放，装不下的省略，只有固定部分超限才失败。启用 `WithResidentTools` 时（2026-12-26 增补，issue #64）：常驻集合必须整体装进预算，否则 Connect / Refresh 失败；其余声明仍尽力而为；没常驻上的名字（不在源里、被 `WithToolFilter` 筛掉、被 wrapper 规则排除）由 `ResidentMisses()` 按原因上报，不致命。

goja 三项 guest 资源能力（步数、内存、强制停止）均不支持，Profile 如实声明为 false；在 Config 上配置这些域直接 Connect 硬错，绝不模拟成软上限。数值预算全部按 UTF-8 字节或图片 payload 字节计（DescriptionBudget 按 rune）；优先级是先局部上限后域总预算取小；最终产物依次分配终值 Content、显式图片、stdout，另预留 256 字节给省略 marker。禁直接 I/O 含所有解析入口的 source maps；这些是能力声明，进程安全隔离是另一档承诺（需要子进程/容器后端）。

后台能力与预算（2026-11-30 增补，issue #35）。goja 与 subprocess 共享 host 观察、停止和保存规则，无新 wire 帧；不提供脚本主动 park/resume 或持久恢复。两个工具的 Description 共用 rune 预算，wait schema 独立限制 2 KiB。后台 `OutputBytes` 至少 4 KiB，最多预留 2 KiB 给 metadata 和 omission 标记；实际 JSON 字节加图片开销计入总额，按终值、图片、stdout 的次序分配，running 的 stdout JSON 部分另限 16 KiB。

## 8. 测试覆盖

codemode 包内白盒测试覆盖：schema 渲染全规则表（D8）与退化诊断；端到端脚本流（数据进脚本、终值进历史、外层 Data=nil）；拒绝可 catch；陈旧 catalog_version 拒绝不携带他代声明（D2-1）；脚本错误与编码失败软错；unawaited 终局；超时软错带清理状态；call_limit 终局；Refresh 代际隔离与所有权丢失；Replace 时授权（权限变更即时生效、批准期间仍执行旧句柄）；审批回调改参无效；schema 变更 catalog_stale；Promise.all 真实并行；迟到完成只进元数据；图片选择、跨执行引用拒绝、MaxImages 上限；真实 Agent loop 的双层审批与历史隔离（中间结果不进 history）；Close 尊重用户 Replace；观察者时序（queued→approving→started→finished、单调 seq）。全部在 `go test -race` 下通过。examples/codemode 用 ScriptedProvider 演示完整流程（P1 触发二次审批，P2 不触发）。

后台验收范围（2026-11-30 增补，issue #35）。实例时钟和锁外屏障分别覆盖成功发布与 yield 提交、wait 登记与 Close、真实退出与重新接纳的两种顺序；另查终值回收、停止不占观察槽、首次硬传播与后续软查询。真实 subprocess 的跨轮次连接和退出另由 Linux integration 测试验收，需要可委派的 cgroup v2。

## 9. 与内核的边界

satellite 只通过公开 API 触达内核：Registry 的 Get/List/Replace/Unregister、Tool 接口、agent 的 WithApprovalFn/WithDynamicTools。私有 registryEntry.paramsJSON 不可达也不需要——指纹来自公开 List 的深拷贝 marshal。未伪造内核 ToolCallEvent/ToolResultEvent 或 call ID；卫星观察事件带自己的 ExecID/CallID/EventSeq。若未来要求共享内核执行入口、原生父子身份或独立于模型历史的持久审计，那是需要另行裁决的内核 seam，本版明确不做。harness 不接线；内核闭包禁第三方依赖不受影响。

## 10. 目录漂移与宿主调和

宿主已知目录有变更时，先通过 registry 操作提交新 schema，再显式调用 `Refresh` 发布新 generation。若观察者收到 `CallCatalogStale`，可通知宿主串行调用 `Refresh`，由宿主检查并记录刷新错误。观察事件可能丢失，新增、删除或只改描述也未必产生该信号，已知变更仍须主动刷新。

新 wrapper 会在脚本启动前拒绝旧 `catalog_version`，这次提交可按提示重读 `run_code` 描述后安全重交。若脚本收到嵌套 `catalog_stale`，桥接只拒绝该笔业务调用，同一脚本中更早或并行的调用可能已有写入。`Refresh` 不回滚任何副作用，宿主须先核对并处理已有写入，再决定是否重放原脚本。后来一次入口拒绝也不免除对更早执行的核对。

默认 Agent Run 在入口固定广告目录，同一 Agent Run 要重新广告须启用 `agent.WithDynamicTools()`，也可在新的 Agent Run 获取新目录。

`WithAutoRefresh()` 默认关闭，开启后只处理调用时检测到的目录漂移，并以固定的 500 ms 窗口合并刷新请求。触发执行仍绑定原 generation，不会自动重试；紧邻的下一次提交也可能早于新目录发布。开启后不要让观察者为同一信号再刷新，主动维护和失败诊断仍由宿主负责。

启用自动刷新时，宿主须保留实例自有的 `run_code` 名称，等 `Close` 返回后才能替换或移除该注册项。若一批 registry 变更只允许发布最终目录，宿主应在 Connect 时不启用 `WithAutoRefresh()`，该选项只在接线时生效、没有运行期开关，提交完毕后再显式调用 `Refresh`。宿主的互斥锁只能约束宿主自己的写入，自动刷新 worker 不持有这把锁，仍可能在批次中途发布目录。

自定义执行器的 `RenderAPI` 和 `Profile` 不得重入同一实例的生命周期方法，须能与 `Run` 安全并发，返回也不得依赖关闭流程推进。`Close` 仍无超时保证。

`CallRefreshFailed` 是实例级事件，`ExecID == ""`、`Generation == ""`、`CallID == 0`，`Tool` 为配置的 `run_code` 名称。一次刷新可合并来自多次执行的请求，宿主不得将失败事件与某次触发执行关联。
