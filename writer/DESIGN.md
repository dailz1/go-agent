# writer 技术博客写作卫星设计契约

> 日期：2026-11-30。依据已过敌意评审的提案 `.omo/plans/writer-proposal.md`
> （冻结基线）编写；本文约束 writer 卫星的实施，提案仍是范围与决策记录。
> 当前交付为批次 A（共享合同）：阶段状态机、受限 Markdown 大纲、提交意图
> 协议、证据本与引擎跨包合同已冻结并有测试覆盖；接线、写作与审校、两路
> 前端属批次 B/C/D。

## 1. 定位与依赖边界

`writer/` 是同仓库、同 Go module 的应用卫星：消费 `agent`、`llm`、`store`、
`tool`、`mcp` 的公开接口，产出技术博客写作引擎。内核不反向依赖 writer，
不为写作需求改任何 API 或持久格式；提案列出的内核缺口（多进程 store、
流式恢复、请求投影）各自另立提案。writer 只交付 Markdown 草稿，发布始终
手工完成；没有通用 shell、任意文件写入、插件或发布工具。

批次 A 只用标准库：manuscript 包零第三方依赖，engine 包只 import 同卫星
的 manuscript。后续批次接入 kernel 与 mcpbridge 时依赖闭合由
`scripts/kernel-closure-guard.sh` 继续守卫。库代码不读环境变量、不写
`init()`；需要校验的功能选项返回错误，包装错误用
`fmt.Errorf("lowercase context: %w", err)`。

## 2. 分层与目录

| 路径 | 职责 | 批次 |
|---|---|---|
| `internal/manuscript` | 稿件工件：状态机、大纲、证据本、提交意图 | A（已冻结） |
| `internal/engine` | 跨包合同：Engine 接口、事件、选项、注入缝隙 | A（已冻结） |
| `internal/engine/{research,gate,run}.go` | 阶段推进、硬门、恢复、steering | B |
| `internal/threadlog` | 本机 store 接线、每篇锁 | B |
| `internal/searchmcp` | 经 mcpbridge 接外部搜索 server、结果捕获 | B |
| `internal/engine/{draft,provider,review}.go` | 分节写作、请求投影、冷读 | C |
| `internal/manuscript/{render,preflight}.go` | 全文重组、引用编号、预检 | C |
| `internal/tui`、`cmd/writer` | 终端界面与薄 CLI | D |

一篇文章有一个持久写作 thread 和一个私有目录
`.omo/writer/<slug>/`：`state.json`（阶段与凭据）、`outline.md`、
`evidence.json`、`sections/`、`thread/`、`pending.json`（未清提交意图）；
成稿默认同处，`--out <dir>` 只把 `article.md` 指到 `<dir>/<slug>/`。
slug 规则与路径拼装由 manuscript 统一提供（`ValidSlug`、`ArticleDir`、
`SectionPath`）。

## 3. 阶段状态机与硬门

阶段以 state.json 为准，只由凭据检查的迁移方法推进；事件与工具返回文本
只用来展示，凭据才是进度权威。门禁错误经 `errors.Is` 分类
（`ErrInvalidTransition`、`ErrMissingAudience`、`ErrOutlineChanged`）。

| 迁移 | 触发 | 凭据 |
|---|---|---|
| research → outlined | `SubmitOutline` | 读者画像已确认；活动作业对 outline.md 的提交凭据 |
| outlined（原地刷新） | 门上修订再提交 | 同上，阶段不动，换绑新字节 |
| outlined → drafting | `Approve` | 摘要与当前提交一致（外部改过即 `ErrOutlineChanged`，先刷新） |
| drafting → reviewing | 末节凭据落齐 | 每节完成凭据（作业、前后像摘要） |
| reviewing → done | `RecordReview(true)` | 通过轮的源摘要与成稿预期摘要 |
| reviewing → needs_review | 修改轮耗尽 / 预检未过 / 文件变化 | 显式 reason 码 |
| needs_review → reviewing | `ResumeReview`（用户显式续跑） | 轮数不重置 |
| needs_review → done | `RecordReview(true)` | 复审通过；无通过轮一律到不了 done |

两个确认只有用户输入能落定：读者画像（`SetReader`，一次写定不可改）与
大纲批准（`Approve`，绑定当时读取的字节）。模型在对话里说什么都不算。
在大纲门无批注运行时，若磁盘上的 `outline.md` 已变化，引擎用 `submit_outline` 的规则校验当前文件，并以新凭据登记原字节；整个刷新不调用模型。校验失败保留原提交凭据，通过则展示登记后的版本，仍停在大纲门；之后的独立批准仍须核对当前文件摘要。
TUI 还会把自己展示的原始字节一并交给引擎核对，另一进程刷新过的新版本必须先重新展示才能批准。

**对话是介入方式，流程是主体（2026-12-02 同步提案 §3.6）。** TTY 启动后直接接收写作需求，`Esc` 打开文章列表。首条消息派生出展示标题，slug 沿用引擎的独立目录身份；新增可选的 `WithResearchBrief` 在创建时保存完整原文，按标题进入 `FrozenInput` 的同一路径写入研究作业。这样即使在回答画像前退出，重开也能带着原需求继续。引擎报告缺少画像时，TUI 把用户下一次按 `Enter` 提交的答案交给现有 `WithAudience`；保存画像后继续研究。左右栏继续显示活动与稿件，门上修订和 `F6` 显式批准的规则不变。

审校预算 `MaxReviewRounds = 3`：首审加至多两轮自动修订，续跑不重置。
修订批次由 `RegisterRevision` 登记，状态机自己计数；批内节全部换新凭据后
批次关闭，才允许下一轮冷读。

活动作业在模型动手前冻结进 state.json：

```go
type Job struct {
	JobID          string    `json:"job_id"`
	Stage          Stage     `json:"stage"`
	SectionID      string    `json:"section_id,omitempty"`
	PreImageDigest string    `json:"pre_image_digest"`
	FrozenInput    string    `json:"frozen_input"`
	Role           ModelRole `json:"role"`
}
```

`PreImageDigest` 是作业冻结时其写入目标（research/outlined 为 outline.md，
分节为 sections/&lt;id&gt;.md）现有字节的 sha256；`CompleteSection` 会核对该值
未被外部改动（`ErrTargetChanged`）。重启后按冻结输入与角色恢复同一 run，
不重猜作业。

## 4. 受限 Markdown 大纲

outline.md 用固定节头与字段，人可以在编辑器里改，解析器严格回读并给出行
定位错误（`manuscript.ParseError{Line, Msg}`）。三块固定有序：全篇问题、
若干节、全局术语表。

```markdown
## questions
- <全篇要回答的问题>

## <稳定节 ID> <标题>
论点: <本节论证什么>
承接: <接住上一节的什么>
证据: <evidence ID>, <evidence ID>
缺口: <为何暂无证据>          (可选；证据为空时必填)

## glossary
- <术语> | <别名, 别名> | <定义节 ID> | <一句定义>
```

解析拒绝：重复节 ID、空论点、缺论点或承接、悬空的术语表节引用、悬空的
证据引用（带 `KnownEvidence` 时）、无缺口说明的空证据列表、保留 ID
（questions/glossary）、未知字段、重复字段、术语或别名在表内重名。块间空
行自由；`Format` 输出规范形，`Parse(Format(o))` 往返相等。节序即文件顺序；
批准时引擎解析后把节序交给 `SubmitOutline` 存档。

## 5. 提交意图与恢复

修改任何目标文件前，先把一条完整意图写入 `pending.json`（同目录临时文件、
fsync、rename、目录 fsync 的原子写）：目标路径、修改前摘要、完整目标字节、
修改后摘要。随后落盘目标、经 ledger 记凭据、清意图。

```go
type Intent struct {
	JobID           string `json:"job_id"`
	Target          string `json:"target"`
	PreImageDigest  string `json:"pre_image_digest"`
	PreImageExists  bool   `json:"pre_image_exists"`
	TargetBytes     []byte `json:"target_bytes"`
	PostImageDigest string `json:"post_image_digest"`
}
```

恢复三态（`Committer.Recover`，可反复调用，恢复途中崩溃由下一次恢复兜底）：

| 目标现状 | 动作 |
|---|---|
| 仍是前像（或本不存在） | 补写冻结字节，记凭据，清意图（applied） |
| 已是后像 | 核对后跳过写，记凭据，清意图（verified） |
| 其他内容 / 前像消失 | 手工冲突错误，保留 pending.json 与现场（conflict） |

幂等与硬拒：同 jobID 同字节复调返回旧凭据；同 jobID 换字节或换目标是
`ErrJobConflict` 硬拒；一个 job 只承认一份提交。有未清意图时新提交报
`ErrPendingIntent`，先恢复。state.json 是 ledger 本体，走普通原子替换：
目标文件的意图窗口覆盖其凭据落账，目标写入与状态更新两处落盘的边界由此
保持清楚。evidence.json 按 ID 幂等合并，走原子替换，不进意图协议。
失败注入缝隙 `manuscript.FailureInjector`（`Fail(step)`，nil 即生产模式）
在 `intent_recorded`、`target_applied`、`credential_recorded` 三个命名步
abort，测试借此模拟精确崩溃点。

## 6. 证据本与稳定 ID

evidence.json 小而有界（上限随批次 B2 的门与预算冻结），记录按插入序保存：

```go
type Evidence struct {
	ID          string     `json:"id"`
	Kind        SourceKind `json:"kind"`
	Source      string     `json:"source"`
	DocDigest   string     `json:"doc_digest,omitempty"`
	Locator     string     `json:"locator"`
	Excerpt     string     `json:"excerpt"`
	CollectedAt time.Time  `json:"collected_at"`
}
```

证据 ID（`EvidenceID`）由 source+locator+excerpt 的规范化键派生：去首尾
空白、摘录 CRLF 归一为 LF、部件带字节长度前缀拼接后取 sha256 前 8 字节
（`e-` 前缀）。相同来源定位与摘录合并为一条（`Book.Add` 首写保留采集时间
与文档摘要）；来源更新导致摘录变化即产生新 ID，旧记录与其引用并存。
摘录由引擎按文档 ID 与行段从清洗文本截取，`evidence_add` 不收模型自报
摘录——该接线属批次 B2，本批次冻结记录结构与合并语义。

## 7. 引擎跨包合同

`internal/engine/contracts.go` 冻结 TUI 与 CLI 共同依赖的表面；实现落在
后续批次的同包文件。Run/Status/Steer 只返回应用数据，界面不依赖内核的
历史表示；流用 `iter.Seq2[Event, error]`，无 channel。

```go
type Engine interface {
	Run(ctx context.Context, slug string, opts ...RunOption) iter.Seq2[Event, error]
	Status(ctx context.Context, slug string) (Status, error)
	Preview(ctx context.Context, slug string) (string, error)
	Transcript(ctx context.Context, slug string) ([]Turn, error)
	Approve(ctx context.Context, slug string) (Status, error)
	ApprovePreview(ctx context.Context, slug string, outline string) (Status, error)
	Steer(ctx context.Context, slug, key, text string) (string, error)
	NewArticle(ctx context.Context, opts ...NewOption) (string, error)
	List(ctx context.Context) ([]ArticleMeta, error)
}
```

`Preview` 为 TUI 全屏稿件视图读取已提交的稿件；`ApprovePreview` 仅批准与屏幕所示版本一致的大纲，CLI 可以用 `Approve` 批准当前已登记的大纲。最终评审的 root 裁决依据提案 §3.6 追认 `Preview` 和 `ApprovePreview` 为前端合同所需的增补；既有方法签名均未改变。

终端界面用 `Transcript` 回放持久对话，应用层 `Turn` 不暴露内核记录或消息类型。对话按记录顺序展示，产物只展示当前版本。`Status` 提供标题栏状态，`Preview` 提供全屏阅读稿；大纲批准时仍传原始版本。事件和错误默认使用中文短句，技术信息通过 `Tab` 查看。交互模式丢弃 provider 和 kernel agent 的结构化日志，CLI 保持原有日志去向。

对话保留单列阅读区，上方状态栏显示文章阶段和运行进度，下方固定多行输入框和当前快捷键。全屏稿件在终端渲染标题、列表、引用和代码，产物在对话中仍只占一行。颜色由终端能力决定；关闭颜色时保留文字标签、状态符号和边框。`Alt+Enter` 在输入框内换行，`Enter` 仍按当前阶段提交。

Engine 定为接口而非具体类型：批次 A 冻结表面而不带桩实现，批次 B 的具体
类型实现它，前端与测试依赖接口。事件为密封变体（同包才可实现
`eventType()`）：`StageEvent`、`PreviewEvent`（未保存的流式预览）、
`ToolEvent`、`GateEvent`（携带 outline.md 字节预览）、`SectionEvent`（携带
完成凭据）、`ReviewEvent`、`ClosedEvent`（gate/done/needs_review 三种终
态）。批次 B/C 可在同包增设变体而不破坏消费方。

注入缝隙（构造在批次 B 落地）：`Clock`（`Now()`，测试注固定时钟）、
`FailureInjector`（`Fail(step)`，与 manuscript 的同名缝隙结构相同，一个注
入器可两用）、`Source`（假源：`RunJob(JobRequest) iter.Seq2[SourceEvent,
error]`，req 携冻结输入、角色与 Resume 语义；生产实现走 kernel agent 与
provider 投影包装）。运行期选项：`WithAudience`、`WithAutoApproval`、
`WithComment`（门上修订意见走 run 输入而非 steering 信封）、
`WithOutputDir`；创建期选项 `WithInitialAudience`、`WithInitialOutputDir`。
重复选项后者胜。

## 8. 测试面与批次验收

stdlib `testing`、表驱动、同包白盒；崩溃试验用真实临时目录加失败注入，
不用内存桩代替文件系统。批次 A 的三条验收行已落为真实测试：

| 验收行 | 测试 |
|---|---|
| 回读大纲给出定位错误 | `TestOutlineRoundTrip`、`TestParseErrors`、`TestParseLenientVariants` |
| 状态机拒绝跳门 | `TestGateSkips`、`TestNeedsReviewRequiresPass`、`TestLegalLifecycle` 等 |
| 提交意图可反复恢复 | `TestCommitRecovery`（三态全表）、`TestRecoverCrashDuringRecovery`、`TestCommitInterruptRecoverCycles` 等 |

批次门沿用仓库命令：`go build ./...`、`go vet ./...`、
`gofmt -l writer/` 空输出、`go test -count=1 ./writer/...`、
`bash scripts/kernel-closure-guard.sh`；B/C 批次加
`go test -race ./writer/internal/...`。不能用跳过大纲、降低冷读标准或绕过
预检来补齐交付。
