# writer 设计文档

> 对象读者：想从仓库视角理解 `writer/` 是什么、为什么长成这样的人。`writer/DESIGN.md` 是实施契约（状态机、大纲、提交意图、跨包合同的逐条定义）；本文讲它在 go-agent 里的位置、最有辨识度的两个机制、与内核的边界和当前状态，每节指到契约的对应小节。基线：`main` @ 8eb4a83（2026-12-19）。

## 1. 一句话定位

`writer` 是建在内核上的技术博客写作 agent：先收集资料，由你确认大纲，再逐节写稿、另开独立请求审校，最后交出一份 Markdown 草稿。每篇文章的对话、证据和进度都在磁盘上，中断后能从准确的断点继续。它约 1.1 万行生产代码、0.8 万行测试，是仓库里第二大卫星，也是"内核的构件能组合成一个人真正使用的产品"这件事的证据。

## 2. 为什么有它

内核提供 Agent、Provider、Tool、Store 这些小块；`harness` 证明它们能接成编码助手；`writer` 证明它们能接成一个有明确工作流、有硬门、能崩溃恢复的应用。它对内核提出的要求和编码助手不同：一篇几千字的文章要跑几十次模型请求、跨越几次坐下来的时间，所以**进度必须有凭据、门必须由用户输入落定、修改文件必须能从任意崩溃点恢复**。这三件事是 writer 的设计重心，契约把它们分别落在状态机、硬门和提交意图协议上。

## 3. 一个场景：从需求到成稿

```
$ writer new "如何排查数据库锁等待" --audience "懂 SQL、没处理过线上锁等待的后端新人"
  → 创建 .omo/writer/<slug>/，返回 slug；阶段 research，读者画像已确认

$ writer run "$slug"
  → research：确认画像，收集资料（--source 指定的目录只能读有限行段；资料不足标出证据缺口）
  → 提交大纲，停在 outlined；TUI 展示 outline.md

$ writer run "$slug" --comment "先给排查路径，再解释锁的种类。"
  → 门上修订：换绑新的大纲字节，阶段不动

$ writer approve "$slug"
  → 核对 approve 时读到的字节与登记的摘要一致 → drafting

$ writer run "$slug"
  → drafting：按批准的节序逐节落盘；引用只能用该节大纲列出的证据
  → reviewing：重组全文与引用表，另开独立模型请求冷读；最多自动修订两轮
  → done：保存 article.md；发布由你手工完成
```

任一时刻 `writer status "$slug"` 看阶段、章节进度、上次审校结果和待审原因；`writer steer` 从另一终端提交短插话。`Ctrl+C` 取消运行，已落盘的进度可继续。

## 4. 两个有辨识度的机制

### 4.1 硬门：只有用户输入能落定的两个确认

阶段以 `state.json` 为准，只由凭据检查过的迁移方法推进；事件和工具返回的文本只用来展示，从不作为进度依据。两个确认只有用户输入能落定：读者画像（`SetReader`，一次写定不可改）和大纲批准（`Approve`，绑定当时读取的字节）。模型在对话里说什么都不算。

批准绑定字节这件事有一个具体的后果：你在大纲门用外部编辑器改了 `outline.md`，引擎在下次无批注 `run` 时按 `submit_outline` 的规则校验当前文件、以新凭据登记原字节、全程不调用模型，仍停在大纲门；之后单独批准时仍核对当前文件摘要，外部又改过就是 `ErrOutlineChanged`。TUI 把自己展示的原始字节一并交给引擎核对，另一进程刷新过的新版本必须先重新展示才能批准。

审校预算 `MaxReviewRounds = 3`：首审加至多两轮自动修订，续跑不重置。无通过轮一律到不了 `done`。详见契约 §3。

### 4.2 提交意图：修改任何文件之前先写一条完整意图

修改目标文件前，先把一条 `Intent` 原子写进 `pending.json`（同目录临时文件、fsync、rename、目录 fsync）：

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

然后落盘目标、经 ledger 记凭据、清意图。恢复（`Committer.Recover`）按目标现状分三态：仍是前像就补写冻结字节（applied）；已是后像就核对后跳过（verified）；其他内容或前像消失就报手工冲突、保留现场（conflict）。恢复可反复调用，恢复途中崩溃由下一次恢复兜底。同 jobID 同字节复调返回旧凭据，换字节或换目标是 `ErrJobConflict` 硬拒，有未清意图时新提交报 `ErrPendingIntent`。

这和 `fileversion` 写服务的"意图与候选先落盘、回执最后"是同一个思想在两个尺度上的实例：fileversion 管的是一个目录树的每一次字节变更，writer 管的是一篇稿件的每一次文件修改。详见契约 §5。

## 5. 磁盘上的形状

一篇文章一个持久写作 thread 和一个私有目录 `.omo/writer/<slug>/`：

| 条目 | 是什么 |
|---|---|
| `state.json` | 阶段与凭据；ledger 本体，走普通原子替换 |
| `outline.md` | 受限 Markdown 大纲（`questions`、稳定节 ID、`glossary`） |
| `evidence.json` | 证据本，按稳定 ID 幂等合并 |
| `sections/` | 分节草稿，文件名是稳定节 ID |
| `thread/` | 持久写作 thread |
| `pending.json` | 未清的提交意图 |
| `article.md` | 成稿，默认同处；`--out` 只把它指到别处 |

slug 规则与路径拼装由 manuscript 统一提供（`ValidSlug`、`ArticleDir`、`SectionPath`）。

## 6. 分层与依赖方向

| 路径 | 职责 | 生产代码 |
|---|---|---|
| `internal/manuscript` | 稿件工件：状态机、大纲、证据本、提交意图；零第三方依赖 | 2.4k |
| `internal/engine` | 跨包合同：Engine 接口、事件、选项、注入缝隙；阶段推进、硬门、恢复、steering | 4.2k |
| `internal/threadlog` | 本机 store 接线、每篇一把锁 | 0.3k |
| `internal/searchmcp` | 经 `mcpbridge` 接外部搜索 server、捕获结果 | 0.5k |
| `internal/tui` | 终端界面 | 1.7k |
| `cmd/writer` | 薄 CLI：`new`、`run`、`approve`、`steer`、`status`、`resume`、`list`、`login` | 1.5k |

writer 消费 `agent`、`llm`、`store`、`tool`、`mcp` 的公开接口；内核不反向依赖它，不为写作需求改任何 API 或持久格式。`internal/searchmcp` 是仓库里 MCP SDK 的第二个设计内导入方，`scripts/kernel-closure-guard.sh` 的白名单含 `mcp` 与它。库代码不读环境变量、不写 `init()`。

## 7. 边界

- 只交 Markdown 草稿，发布始终手工完成；没有通用 shell、任意文件写入、插件或发布工具。
- `--source` 指定时目录必须存在，模型只能读取根目录内的有限行段。
- `--auto` 仅代替大纲审批，仍要求已确认的画像，并保留预检、审校和手工发布。
- 登录凭证由 `writer login` 管理（`--mode browser|url|key|none`），`fast` 与 `strong` 两个模型角色各自有凭证来源。

## 8. 当前状态与测试面

契约以批次划分：A（共享合同：状态机、大纲、提交意图、跨包合同）于 2026-11-30 冻结；B（阶段推进、硬门、恢复、store 接线、搜索）、C（分节写作、请求投影、冷读、全文重组、预检）、D（TUI 与 CLI）的代码都在树上，README 记录的五阶段流程和八个命令是现状。各批次的验收状态以契约 §8 和 `.omo/` 下的证据日志为准，本文不另作断言。

测试：stdlib `testing`、表驱动、同包白盒；崩溃试验用真实临时目录加失败注入（`manuscript.FailureInjector` 在 `intent_recorded`、`target_applied`、`credential_recorded` 三个命名步 abort），不用内存桩代替文件系统。仓库命令：`go build ./...`、`go vet ./...`、`gofmt -l writer/` 空、`go test -count=1 ./writer/...`、`go test -race ./writer/internal/...`、闭包守卫。不能用跳过大纲、降低冷读标准或绕过预检来补齐交付。

已知：`cmd/writer` 的 `TestWriterCLI/tui_releases_active_codex_lock/Escape` 在 CI runner 上间歇失败一次（重跑过），记录在 #55。

## 9. 非目标

- 不是通用写作平台：没有模板、多作者、协作、远端。
- 不发布、不推送到任何平台。
- 不让模型绕过任何一扇门：画像与大纲的确认权在用户输入上，`--auto` 只代替大纲审批这一扇。
