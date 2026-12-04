# toolsearch 设计契约

冻结版本 v1（2026-11-26）。基线 adce356。范围裁决"可以"、设计默认收口"开始"均为 owner 2026-11-26 给出；设计简报经对抗评审（REVISE→修订→delta-1 APPROVE）后按本文实现，实现评审对照本文与源码。

修订 v1.1（2026-11-29，issue #31）：tokenizer 改为在单次 rune 遍历中拆分 ASCII 标识符边界、过滤英文停用词并做复数还原，检索语料扩到根参数说明与顶层参数名和说明，目录预算改按完整检索字段计数并把默认值提到 262144。设计稿由子代理起草并经对抗评审一轮修订后 APPROVE，owner 2026-11-29 对三项决策（浅层语料、默认预算 262144、不保留粘连标识符）裁决"按推荐"；第 3、4、5、8 节的相关行按本次裁决更新，v1 的其余裁决与验收历史保持原文。

修订版本 v1.2（2026-11-29，issue #32；owner 裁决 D1–D3 按推荐，设计评审 REVISE→delta-1 APPROVE）：已加载集合支持搜索时清理与宿主 Refresh，对账失败保持 exposed 和 owned 零变化，稳定时跳过 Apply。本文 v1 中第 2.4 项的“不卸载不淘汰”、第 5 节的 removed 用途限制及第 9 节的“无 Refresh/卸载接口”由本修订取代；v1.1 检索规格与其余裁决保留。决策记录见 .omo/design/issue32-design-v1.2-draft.md 第 2 节 D1–D3，证据见 .omo/design/issue32-research.md 第 1–4 节。

## 1. 这是什么、解决什么

模型每轮请求携带全部工具 schema，工具越多定义账越大、选择准确率越低。toolsearch 把低频工具放进私有 source registry，模型初始只看到一个 `tool_search` 入口；搜索命中后，命中的工具以 wrapper 形式注册进 exposed registry，下一轮起以完整 schema 广告，按普通 tool calling 调用。接线与 codemode 同构（source 私有池、exposed 模型侧），两个卫星可共享同一个 exposed。

共享排序不改变目录发布规则；toolsearch 新装载的名字不会加入已接纳脚本的目录。

## 2. 已裁决范围（2026-11-26）

1. 卫星层新增包 `github.com/dailz1/go-agent/toolsearch`，内核四包零改动；内核 seam 说明引用 docs/CODEMODE-DESIGN.md 第 9 节，不另立。
2. 检索只用 BM25（stdlib 实现），`mode` 参数留槽只接受 `"bm25"`，无 regex 检索。
3. 手动触发：宿主决定 source/exposed 分池，搜索工具常驻广告；新名字的搜索装载无自动触发（v2 backlog，可锚 modelmeta 窗口 + provider usage）。
4. 每次装载默认 top-5（WithLimit 可配，1..100），新工具由模型搜索装载；成功搜索清理 source 已消失的加载名字，宿主 Refresh 只移除或更新已加载工具。MaxLoaded 默认 256，按同时在册的 owned 名字计数；成功下架或除名回收名额，满额拒绝新增并保持整批零变化，不按年龄或热度淘汰。

设计默认（入口名冲突显式失败、空结果为成功空数组、重复命中幂等、权限冻结失配 stale、恢复指引写入 description 等）随 owner"开始"裁决收口为本文契约，不再逐条呈报。

## 3. 公开 API

```go
package toolsearch

import (
	"context"
	"log/slog"
	"sync"

	"github.com/dailz1/go-agent/tool"
)

const DefaultToolName = "tool_search"

type Option func(*config)

type config struct {
	toolName     string
	limit        int
	maxLoaded    int
	catalogLimit int
	logger       *slog.Logger
}

type Search struct {
	mu      sync.Mutex
	source  *tool.Registry
	exposed *tool.Registry
	cfg     config
	owned   map[string]*forwardTool
}

func Connect(ctx context.Context, source, exposed *tool.Registry,
	opts ...Option) (*Search, error)
func WithToolName(name string) Option      // 默认 tool_search，须匹配 [A-Za-z0-9_-]{1,64}
func WithLimit(n int) Option               // 默认与上限一体，1..100，默认 5
func WithMaxLoaded(n int) Option           // 默认 256
func WithCatalogLimit(runes int) Option    // 默认 262144
func WithLogger(logger *slog.Logger) Option // 默认 slog.Default；nil 视为丢弃输出
func (s *Search) Name() string
func (s *Search) Refresh(ctx context.Context) (*RefreshSummary, error)

// RefreshSummary 报告一次成功 Refresh 的结果：Removed 只含实际从 exposed 删除的名字，
// Updated 只含因元数据变化而替换的名字，Conflicts 含槽位被宿主接管或清空的名字。
// 分类互斥、名字升序、空分类为 nil；不设 Added 字段（D1：Refresh 不装载新工具）。
type RefreshSummary struct {
	Removed   []string `json:"removed,omitempty"`
	Updated   []string `json:"updated,omitempty"`
	Conflicts []string `json:"conflicts,omitempty"`
}
```

模型侧参数与结果类型：

```go
type searchArgs struct {
	Query string `json:"query"`
	Limit *int   `json:"limit,omitempty"`
	Mode  string `json:"mode,omitempty"`
}

type match struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	NewlyLoaded bool   `json:"newly_loaded"`
}

type searchOutput struct {
	Matches []match `json:"matches"`
	Message string  `json:"message"`
}
```

配置校验在 Connect 注册搜索工具之前完成：数值选项显式零值或负数（Limit 另含 >100）返回 Go error 且 exposed 零变化，省略选项才取默认值；`source==exposed`、source 与 exposed 已有名重叠、source 含搜索工具名均拒绝。搜索结果 Content 承载 searchOutput 的 JSON 文本，Data/Images 为 nil。RefreshSummary 是本包独立的宿主结果类型，JSON tags 只规定普通编码名称，不构成 event 或 Store record；Refresh 成功返回非 nil summary，失败返回 nil summary 与 Go error。

## 4. 检索规格（BM25）

分词、语料与 BM25 排名由 codemode 和 toolsearch 共用，实现在模块内 `internal/bm25`；直连装载契约不变。

- 文档按顺序写入 Name、完整 Description、非空的 Parameters.Description，以及按参数名升序排列的顶层 Properties 名称和 Description，每个字段后写一个换行，空属性说明也保留换行。所有字段同权，完整 token 序列参与 tf、df、dl 和 avgdl；不递归 Properties、Items、AnyOf、OneOf、AllOf，不索引 Enum、Required、AdditionalPropertiesSchema、Ref、Keywords 或其他约束字段。
- tokenizer：在单次 rune 遍历中判断 ASCII 标识符边界，当前字符为大写字母且前一字符为小写或数字时切开，前一字符为大写且后一字符为小写时也切开；判断使用转小写前的原始字符。以 Unicode 字母和数字连续段组词、逐字符转小写，组合标记仅允许跟随已开始的非 CJK 词，其余字符作为分隔符。过滤固定停用词 `a an and are as at be by for from in is it of on or that the this to with`，然后仅对纯 ASCII 字母数字词依次应用复数规则：长度 >4 且后缀 ies 换成 y；长度 >4 且后缀 ches/shes/sses/xes/zes 删除 es；其余长度 >3 且以 s 结尾、非 ss 结尾时删除 s。不做 NFC/NFKC，不保留拆分前的粘连 token，不为 IDs/PDFs 等缩写复数添加特例。连续 CJK 字符（unicode Han、Hiragana、Katakana、Hangul）共享 buffer，只输出相邻 bigram，在 CJK/非 CJK 边界和字段换行处切开，不同 CJK 脚本之间可以配对，单字不产生 token。query 与文档调用同一分词器，空 token 返回软错误，文本为 `query produced no search tokens; use letters or numbers other than English stop words, or at least two adjacent CJK characters`。
- 打分：`k1=1.2`、`b=0.75`，query token 去重；`idf = ln(1 + (N - df + 0.5)/(df + 0.5))`，累计 `idf * tf*(k1+1)/(tf + k1*(1-b+b*dl/avgdl))`；空目录或全空文档直接零命中。
- 排序：分数降序，同分按工具名升序；只返回正分候选。已加载工具参与排名但不补齐、不重复注册，`NewlyLoaded=false`。
- 目录预算 CatalogLimit 默认 262144 runes，计算本节文档组成条目定义的全部检索字段及其换行，不做每工具截断。初始化超限时 Connect 返回 Go error，运行时超限时 search 软失败，exposed 和 owned 保持零变化；超限计数饱和为 CatalogLimit+1，并在错误中以 at least 声明下界。预算限制检索文本扫描、分词和打分的输入规模，不限制 source.List 对完整 schema 的深拷贝成本。返回结果中每项 description 折叠空白后最多 160 runes，超长省略号收尾；打分始终用完整入选字段。

## 5. 装载顺序、对账与 wrapper

一次 search 在加载锁内完成目录快照、对账规划和发布，成功后才报告已加载。删除与更新先暂存，所有失败都保持 exposed 和 owned 零变化。

1. 解析参数并检查 context，拒绝空 query（TrimSpace 后）、类型错误、不支持的 mode 和越界 limit。
2. 在 muWaitHook 后取 s.mu，再查 context，读取一次 `source.List()`。建立 source 名字表，扫描 owned 中已消失的名字：槽位仍为本实例 wrapper 时暂存删除；槽位为空或被宿主接管时只暂存静默除名。
3. 按完整检索字段检查目录预算，再建立当次 BM25 数据并取前 limit 个；已加载工具参与排名、不补齐，每次重新构建，不缓存检索索引。
4. 按拟定 owned 表检查候选所有权与 MaxLoaded，构造新增或同名更新 wrapper。source 仍存在的候选若失去所有权，沿原规则软失败；预算、分词、容量或任一候选失败会同时放弃删除与除名计划。
5. 编码成功搜索结果，在提交前最后检查 context。实际 added 或 removed 非空时调用一次 `exposed.Apply`；removed 包含源消失名字和同名更新名字。没有 registry delta 时跳过 Apply，context 检查仍须执行。
6. Apply 成功，或无 registry delta 且最终检查成功后，提交拟定 owned；先删除成功除名项，再记录新 wrapper。MaxLoaded 按同时在册名字计数，成功清理可在同次搜索中释放容量。
7. 释放锁后返回结果；registry 变化时锁外记一条 `toolsearch loaded` 日志，属性为 `tool_names`、`refreshed_names`、`removed_names`、`loaded_total`。名字升序，removed_names 只含实际下架；纯除名和零变化均不记日志。

`Refresh(ctx)` 由宿主显式调用，先查 context，再经过 muWaitHook 取同一 s.mu 并复查。读取一次 `source.List()`，按 owned 名字升序规划；不检索、不检查 CatalogLimit、不装载未追踪的 source 工具。

每个 owned 名字先查 exposed 身份：空槽或宿主接管均跳过，成功后除名并列入 Conflicts。身份仍归本实例时，source 消失则计划移除并列入 Removed；source 存在且元数据变化则以 fresh wrapper 同名替换并列入 Updated；元数据等价时保留旧 wrapper，不发布变化。

比较复用 `marshalInfo` 和 `normalizeJSON`，完整 ToolInfo 参与比较，对象键序与数字书写形式不敏感，1 与 1.0 等价，大整数不丢精度。Refresh 不因 source 同元数据更换实现而替换 exposed wrapper，Execute 继续转发实时 source 句柄。

Refresh 的所有新 wrapper、summary、nextOwned 均暂存在局部计划，最后检查 context 后，仅在 removed 或 added 非空时执行一次 Apply。成功后才换 owned，失败返回 nil summary 与 Go error，任何删除、更新或冲突除名都留到下一次成功；成功 summary 非 nil，Removed、Updated、Conflicts 分类互斥、名字升序、空分类为 nil。

搜索与 Refresh 的 mutex 等待不响应取消，取锁后立即检查；规划完成后的最终检查适用于删除、纯除名和 no-op。最终检查通过后允许发布与 owned 提交完成，提交后取消不回滚、不改报失败；宿主必须将相同名字的外部 exposed 写入与本实例发布串行。

wrapper 冻结装载时 `source.List` 提供的 ToolInfo 深拷贝，含 RequiresApproval；Info 返回该副本，调用方遵守只读惯例。Execute 先 `source.Get(name)` 固定当次句柄并读取 Info，再与冻结副本的规范化 JSON 比较；任一语义变化返回 `catalog_stale` 软错误并指引重搜，业务 Execute 不运行。

比较通过后，wrapper 调用同一句柄的 `Execute(ctx, args)`，Content、Data、Images、Status 和 Go error 原样传递。source 同元数据替换实现视为宿主授权，直接转发新句柄；仅关键词载体内部对象成员重排不算变化，数组顺序仍参与比较。模型 limit 接受 JSON 数字整数形式，1.0 等价 1，非整数拒绝。

Refresh 与 registry 下架不等待业务 Execute，已经取得并通过检查的句柄继续运行；尚未取得句柄的旧 wrapper 仍按实时 source 返回缺失或 stale。它们不会撤销已经发生的业务副作用，也不更改历史记录。

同一条模型响应内，重搜对已加载工具的元数据更新可能在该响应的后续调用中提前生效，参数按旧 schema 生成时由源工具自身校验。RequiresApproval 冻结为 true 的 wrapper 在宿主收紧权限后，内核审批门会先于 stale 检测拒绝，此时模型收到审批错误，重搜后按新权限审批。

## 6. 错误模型

- 搜索软错误（返回 `tool.NewErrorResult`，Go error 为 nil）：参数错误（空 query、mode 非法、limit 非法、无法分词）、目录超限、MaxLoaded 超限、命名冲突与所有权丢失（错误说明冲突名字，不静默夺回）。元数据编码与 Apply 失败同样经 tool.NewErrorResult 返回，整批计划均不提交。
- 宿主 Refresh 返回 Go error，底层错误采用小写上下文和 %w 包装，取消保持 errors.Is 可识别；失败返回 nil summary，exposed 与 owned 均保持调用前状态。冲突属于成功 summary 的 Conflicts，跳过相关槽位并在本次成功后除名，其余名字正常提交。
- 成功空态：无匹配返回成功空 `matches` 数组，message 为 `No matching tools; try different task keywords.`；空 pool 为 `No deferred tools are available.`。
- source 删除后，尚留在 exposed 的旧 wrapper 返回含名字与重搜指引的软错误；成功对账已移除该槽位后，新调用由内核返回 tool %q not found 软错误。两条路径都由常驻搜索入口的恢复说明引导重搜，业务工具自身的软错误与 Go error 仍原样传递。
- 配置错误走 Connect 的 Go error，exposed 零变化。

## 7. 截断与恢复

内核 truncateToolResult 超预算时只改 Content，marker 插在保留首尾之间，可能破坏搜索 JSON；已加载集合的权威状态是 exposed registry。WithDynamicTools 下下一轮仍从 `exposed.List` 广告当前完整 schema，搜索结果是否截断不影响已发布工具。

常驻工具 description 声明恢复规则：结果文本可能截断、以下一轮广告 schema 为准、历史工具报 not found、stale 或意外审批错误时回到本搜索工具重搜。搜索不执行业务工具，成功下架后的旧名调用沿内核未知工具软错误处理。

pool、检索数据与 loaded 集合不写入 Store，重建实例从只含搜索工具的 exposed 开始，宿主负责重建 source。新实例 Refresh 不自动恢复旧 loaded 集，ResumeThread 对未记录结果的中断调用仍补 outcome unknown；同一 Search 实例跨 Run 存活时，内存中的加载集合继续保留。

## 8. 测试覆盖（验收表）

| 场景 | 必须观察到的结果 |
| --- | --- |
| 首轮与下一轮 | 首轮只有搜索入口；search 加载后下一轮才广告完整 schema，默认最多五项 |
| 结果截断 | 真实 Agent + 小 context window + 长搜索结果：Content 中间出现 marker；exposed 仍保留全部命中，下一轮广告完整 schema；缩小 limit 重搜不重复注册 |
| 取消时点 | 取锁后与构建完成后观察到取消则零变化；最后检查通过后取消，允许 Apply 完成且不回滚，owned 与已发布 wrapper 一致 |
| 配置边界 | CatalogLimit/MaxLoaded 的 0、负数，Limit 非正数与 >100 均 Connect 报 Go error，exposed 零变化；省略选项才用默认值 |
| 检索确定性 | query 与文档共享标识符拆分、停用词和复数规则；CJK 仅 bigram；顶层参数名排序后拼接，查询 token 按首次出现顺序去重后累计；同分按名字排序，只返回正分命中；相同目录内容和查询产生逐位相同的分数 |
| 空结果与输入 | 空 pool、零匹配均成功空数组；非法 query、limit、mode 为软错误且无注册变化 |
| 重复、预算与冲突 | 重搜不增计数；元数据更新保持名字；预算或冲突使整批零变化 |
| schema 检索预算 | 根说明与顶层参数名和说明可独立命中；深层字段不参与检索；全量语料恰等于预算可搜索，多一个 rune 则 Connect 或 search 按各自错误通道拒绝且零变化 |
| 审批 | RequiresApproval 保留，无 callback 不执行；审批通过后由 wrapper 检测元数据变化（stale）；冻结 RequiresApproval=true 且未获批准时先返回审批错误，重搜后按新权限审批 |
| source 生命周期 | 同元数据 Replace 转发新句柄；schema/description 变化拒绝旧调用；删除后软错误指引重搜 |
| 搜索时移除 | source 消失的 owned 名字被删除，与新增或更新同一次 Apply；零命中与空 source 也提交清理，removed_names 仅列实际下架 |
| 搜索时宿主接管 | source 消失且 exposed 换人或为空，只在成功后静默除名；宿主句柄保持，纯除名跳过 Apply 和日志 |
| 搜索时容量与放弃 | 同次成功清理回收 MaxLoaded；候选冲突、预算、token 或容量失败，连清理与静默除名都零变化 |
| Refresh 移除与更新 | 消失名字移除，变化定义替换，未加载 source 名字不加入；summary 分类、排序、空分类符合契约 |
| Refresh 冲突 | 换人和空槽均跳过并列入 Conflicts，其余名字照常处理；成功后除名，失败时保留旧 owned |
| Refresh 失败零变化 | 编码或 Apply 失败保留 exposed 与 owned；取消也不提交；下一次成功重新读取当前源，才提交新计划 |
| 稳定 no-op 与 cache | search 和 Refresh 在元数据等价时保留 wrapper 身份并跳过 Apply；数字形式、对象键重排不产生更新；真实变化才发布 |
| 并发与在途执行 | search 与 Refresh 串行且无重复加载；Refresh 不等待已进入业务 Execute 的调用，旧调用可完成，新调用遵守新广告 |
| 回合自动接线 | hook 成功对账在下一轮动态广告生效；Refresh 错误只记录，hook 返零 decision 与 nil error，默认调度不变 |
| 调度与外部写入 | 并发 search 不重复注册；同轮未知业务调用不承诺成功；外部失去所有权后不覆盖 |
| 恢复 | R0：新建实例不恢复 loaded，Refresh 不加载旧名；历史保留，旧名新调用软失败后可重搜，中断结果仍为 unknown |
| 组合与录制 | 与 codemode 两种安装顺序都保留两入口，加载不破坏 run_code；version 3 录制可回放 |
| 宿主误接线 | source==exposed 初始化失败；未开 WithDynamicTools 时本次 Run 广告不更新 |

既有“source 生命周期”行继续覆盖尚未对账时旧 wrapper 的缺失与 stale；上表补充对账后内核 not found 路径。既有“取消时点”行也适用于删除、除名和 Refresh，提交后不回滚。

## 9. 与内核的边界

- toolsearch 生产代码只导入 stdlib 与 `github.com/dailz1/go-agent/tool`；kernel-closure-guard 无需修改。
- agenttest 录制语法不变：搜索调用与结果沿普通 tool call/result 表达，无新 chunk、AgentEvent、Store record 或 recording version。
- 宿主义务：`agent.WithDynamicTools()` 必开，漏开则本次 Run 广告不更新；对 satellite 拥有名字的外部修改须与 search、Refresh 发布串行；同一条模型响应内"先 search 再调用未加载工具"不承诺生效。
- 有宿主 Refresh，无 Close 或独立手动卸载 API：Refresh 只对账已追踪工具，source 删除后可清理对应 wrapper；没有后台资源，生命周期与宿主 registry 一致。
- 支持宿主在 agent.WithFinishRound 中调用 Refresh：同时启用 WithDynamicTools，Refresh 错误只记日志，hook 始终返回零 FinishRoundDecision 与 nil error。工具集合变化在随后模型请求可见，hook 不咨询的最终允许迭代与 resumed cancelled snapshot 不承诺对账；首轮需要新鲜集合时，宿主在 Run 前显式调用。
- FinishRound 保持调度 hook 的定位，配置变更仍按 docs/CONTROL-PLANE-DESIGN.md 第 9 节 D5 走 SetThreadConfig；此配方只维护宿主 registry，不改变 thread 状态、历史或 Store。相同名字的外部 exposed 写入须与本实例发布串行，跨 run 并发调用也遵守此要求。
- 同一条模型响应内先 search 再调用未加载工具仍不承诺成功；已加载工具在该响应内更新的提前生效与审批边界见第 5 节。注册表真实变化可能使工具定义 cache 前缀失效，稳定 no-op 保留定义与顺序且跳过 Apply。
