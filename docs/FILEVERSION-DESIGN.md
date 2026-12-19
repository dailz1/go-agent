# fileversion 设计文档

> 对象读者：想理解 `fileversion/` 与 `fileversion/host/` 为什么长成这样的人。绑定契约是 `fileversion/README.md` 与 `fileversion/host/README.md`；本文解释契约背后的取舍。设计基线：`main` @ 8eb4a83（2026-12-19）。

## 1. 一句话定位

`fileversion` 给 agent 会编辑的目录树提供编辑器用户习以为常的三件事：一次写入要么完整落地要么不发生；一次崩溃留下的是下次启动能无歧义分类的状态；每个文件的每个版本之后都可寻址、可切换、可分支。它由两个包组成：`fileversion` 是存储核心和上面的各层，只依赖标准库；`fileversion/host` 是面向 agent 的一半，把版本层接到内核上。

规模：`fileversion` 约 6.9 万行生产代码、6.1 万行测试；`fileversion/host` 约 1.3 万行生产代码、1.5 万行测试。内核（`agent`、`llm`、`store`、`tool`）不引用它们；`host` 对内核的全部依赖是两个接缝——`Run.ToolHook` 与 `SyncThreadRecord`。

## 2. 问题

`doc.go` 的第一段把问题说完了：agent-driven 的工作流要能回到任意早先版本、能从它分支、并且**绝不让一次没有记录过旧映像的写入覆盖用户未版本化的编辑**。展开是三个具体风险：

- **写一半崩溃。** 模型调用写文件的工具，进程在 rename 与 fsync 之间被杀。下次启动看到的文件是新的还是旧的？写没写完？没有人知道，除非每一步都留了可验证的痕迹。
- **覆盖用户的编辑。** 模型读了文件、想了十秒、要写回去；这十秒里用户在编辑器里改了同一个文件。按路径写回去就把用户的改动吞了，除非写入时能证明"文件还是我读到的那个"。
- **回不去。** 没有版本库就没有"上一个版本"，agent 的每一次错误编辑都是永久的。

## 3. 一个场景：一次受管的写入

假设模型决定把 `a.txt` 从 `one` 改成 `two`。经 `fileversion/host` 接入后发生的事，按顺序：

```
轮首（iteration 开始）:
  取席位（seat）→ 同步本次运行的义务（duty）→ 轮首扫描并提交保存点（savepoint）

模型调用 edit_file(a.txt, "two"):
  Pre（工具执行前的串行检查）:
    同轮守卫 → 策略（这个工具能写哪些路径）→ 停机能力 → 边界与预留
    → 审批（owner 看到 3→3 字节、模式、路径的精确预览后批准）
    → seat.Prepare（记一条 pending，只有 Post 或轮末封印能结算它）
  工具执行（经 host 的写入通道）:
    ReadForUpdate(a.txt) → 读凭据：旧状态 = {regular, blob=sha("one"), size=3, mode=0644}
    Replace(ordinal=1, row, read, data="two"):
      意图与候选先落盘（项目锁下）：候选是父目录里的私有临时文件，写、chmod、fsync、stat
      变更点比对：活文件的字节 与 已提交的旧状态 一致吗？不一致 → ErrWriteConflict，什么都不动
      安装：rename 候选 → a.txt
      验证：通过候选自己的描述符读回，字节、identity 都要对
      回执最后落盘
  Post:
    封印写者 → 证明停机 → 读取目标；Post 永不返回拒绝

轮末（iteration 结束）:
  轮末扫描 → 提交保存点：配对的节点（工具侧 / 可见侧）在一个日志帧里安装，义务关闭
```

这条链上每一步"先落盘什么、再做什么"的顺序都是崩溃后能分类的前提，§5 逐条讲为什么。

## 4. 架构

```
examples/fileversion            参考接线：CLI、edit 工具、受限 shell、审批流程、假程序、PTY 验收
        │ 接线
        ▼
fileversion/host                面向 agent 的一半
  会话（store 所有权、注册表锁、副本锁、项目锁、恢复先于 agent 构建）
  受管的 run（席位、义务、轮首/轮末保存点、一个 barrier 一次发布）
  冻结的注册表与策略镜像（按执行句柄，不按名字）
  Pre/Post（审批是一次性 grant；Post 永不拒绝）
  模型工具（四个有界只读查询 + switch_version）、codemode 实例、嵌套执行
  redirect（W/P/S/D 四阶段）与 recovery
        │ 调用
        ▼
fileversion                     版本层，只依赖标准库
  存储核心：对象库（内容寻址、22 字节头、hard link 发布）、日志（FVL1 帧、CRC32C）、
            记录折叠成投影（node / line_name / describe / delete）、lines 与查询、diff
  工作区与席位：锁顺序 registry → 副本（按 ID）→ 项目
  写服务：意图 → 候选 → 比对 → 安装 → 验证 → 回执
  捕获与运行 lane、保存点、扫描与范围
  切换（switch / rollback / 目录分支 / relocation / 轮首冲突与绑定）
  通知 outbox、程序适配契约、redirect 与 recovery、受限暂存区与能力探针
```

依赖方向是产品的一部分：`examples/fileversion` 是唯一接线 `host` 的 main，`host` 是唯一把版本层接到内核的包，`fileversion` 不引用内核也不引用任何卫星。

## 5. 关键决策

每一条讲它实际怎么做，以及为什么另一种做法在崩溃或并发下站不住。

### 5.1 日志是唯一的真相，其余都是投影

对象和日志记录先落盘再对任何调用方可见。内存里的 index 是从日志折叠出来的投影，重启时 `Open` 扫描并完整验证日志：撕裂的尾部被截断并重新 sync，验证完成之前不提供服务。另一种做法——以内存状态为准、日志只是备份——在崩溃后分不清"日志少了"还是"内存多了"，于是只能问用户。

### 5.2 一次写入的顺序：意图与候选先落盘，回执最后

`fileversion/AGENTS.md` 把写服务的顺序写成一句话：意图和候选在项目锁下先持久，活文件的字节在变更点与已提交的旧状态比对，安装通过它自己的描述符验证，回执是最后持久的东西。顺序的每个位置都对应一种崩溃后能说的话：

| 崩溃发生在 | 下次启动能说 | 依据 |
|---|---|---|
| 意图落盘后、安装前 | 有意图无回执：写入未发生或不确定，交恢复分类 | 日志里的 `write_intent` |
| 安装后、回执前 | 安装过的文件与候选的 identity 一致就是完成了；否则不确定 | 候选描述符上的 `verifyInstall` |
| 回执后 | 完成 | 日志里的回执 |

回执按 operation ID 命中，不按内容比对：同样的请求重试时，回执表里的意图字节与请求逐字节比对，命中别的变更就是 mismatch，绝不当成答案。

### 5.3 读凭据：按路径写回去会吞掉用户的编辑

`ReadForUpdate` 返回的不是文件内容，是一个**读凭据**：路径此刻的状态（类型、内容哈希、长度、模式）加一个 ReadID。`Replace` 的请求必须带上这个凭据，写服务在变更点把活文件的字节与凭据里的旧状态比对，不一致就是 `ErrWriteConflict`，什么都不动。模型读与写之间用户在编辑器里的改动因此不会被覆盖——写入拒绝，模型拿到冲突，重新读。

### 5.4 计划行：审批看到的就是将要发生的

审批预览与写服务之间传递的是 `PlanRow`（`workspace_types.go`）：

```go
type PlanRow struct {
	Path              string     `json:"path"`
	AllowedActions    []string   `json:"allowedActions"`
	ExpectedF         FileState  `json:"expectedF"`
	DesiredF          *FileState `json:"desiredF"`
	MaxNewBytes       int64      `json:"maxNewBytes"`
	ReadID            string     `json:"readID"`
	AllowedNewParents []string   `json:"allowedNewParents"`
}
```

`ExpectedF` 是路径此刻的状态，`DesiredF` 是想要的状态，`MaxNewBytes` 封顶这次变更的字节数。owner 在预览里看到的"3→3 字节、模式 0644、路径 a.txt"就是这一行的字段；审批通过后它变成一次性 grant（`Grant`），绑定到这次请求尝试和这次调用，被串行 Pre 的下一次调用消费，逐字节逐事实比对。审批的真值从不作为写授权——授权是 grant 被消费这件事本身。

一个创建行的 `ExpectedF` 是 absent 条目，模式为 0；写入通道取目标模式的规则是：计划行给了 `DesiredF` 就用它的模式，创建没有就用 0644，替换就沿用文件已有的模式（`host/hook.go` 的 `targetMode`）。这条是 2026-12-16 修的：之前通道把 `ExpectedF.Mode` 当目标模式，创建出的文件以模式 0 安装，改模式前读不了。

### 5.5 席位与义务：谁来写，谁负责到底

工作区的锁按固定顺序取：registry、副本（按 copy ID 排序）、项目；一个已持有内层锁的句柄再要外层锁时被拒绝而不是等待。席位属于副本注册的那个 root。每次运行有三条记录：义务（obligation）、建立（establishment）、退出（exit）；保存点帧在一个帧里安装配对的节点并关闭义务。一个进程崩溃后，它持有的锁随进程消失，继任者能取得席位——但义务还在日志里，所以继任者只能通过 reclaim（在新 epoch 下 claim 这个义务）入座，把它接过去做完，而不是当一个新运行从头开始。

### 5.6 冻结的注册表：按句柄，不按名字

工具注册表在执行句柄冻结时被冻结，之后从不按名字重新解析工具；一个在冻结之下被替换的工具，它的策略永远不会被应用到继任者上（R13）。按名字解析的做法让"模型看到的是 A、实际执行的是 B"成为可能；按句柄就没有这个缝。Pre 在 `seat.Prepare` 之前检查一切能拒绝的事，Post 永不返回拒绝——Post 的任务只是封印写者、证明停机、读目标。

### 5.7 恢复：按先决条件，不按记录顺序

`Recover` 按先决关系推进文件侧能结算的东西，走自己线程的冻结 redirect，用不可变标识报告决定；它从不重放任何工具。一个第三态（既不能证明完成也不能证明未发生）会被发布出来，而不是被归因。自动导入需要三个持久事实同时成立：停机已证明、操作绑定的 clean 结果已记录、可导入的封印已记录；三者成立但暂存计划读不回来时，候选保留等明确决定（`ErrRecoveryDecisionRequired`）——这条是 2026-12-16 修的，之前是对 nil 的解引用。

### 5.8 受限暂存区：能力探针 fail-closed

暂存区（stage）把一次未知写入的 producer 关进一个 namespace 里运行，停机方法是回收 namespace 的 init 进程（`stopMethodNamespaceInitReap`）：init 被 reap 之后 namespace 里不留任何写者，这就是“停机已证明”的来源。副本物化在一个 slot 上，读副本之前 slot 的身份会再核一次，所以 mount 被换过的 slot 会被拒绝。

探针分三步：第一步查机器与请求（沙箱里可见路径的 identity 与可达性、可信可执行文件、注册的 root、路径冲突、崩溃处理器策略、请求的网络与远端行为），第二步测隔离本身，第三步测可写 profile；后两步只能收窄第一步给出的答案，从不放宽。结果是最强模式加理由码：ReadOnly、Writable，或 Neither 加理由。没有用户命名空间的机器（CI runner）得到 `IsolationUnproven`，没有 bounded slot 得到 `NoBoundedSlot`。策略是 `UnknownWrites` 的工具在 Pre 就被拒绝（`ErrConfinementUnavailable`），模型只能经 codemode 脚本到达它。认证运行（`FILEVERSION_CERTIFY=1`）把每个不可用前提变成失败，绝不跳过。

### 5.9 只依赖标准库

`fileversion` 的传递依赖只有标准库。`host` 依赖 `agent`、`codemode`、`fileversion`、`llm`、`store`、`tool`。这是仓库形状的一部分——内核依赖 nothing，卫星依赖内核——fileversion 作为最大的卫星守住这条，闭包守卫脚本每次 CI 都核。

## 6. 与内核的边界

`host` 对内核用了两个接缝，都是 #41 为它加的：

- `agent.Run.ToolHook`：通用的工具执行 hook。内核的 hook 不能替换工具运行的 context，所以受管的执行包装器注入 `Operation`，工具用 `OperationFromContext` 读回。
- `store.SyncThreadRecord`：把一条线程记录确认到日志。通知投递用它确认"精确的 `input_queued` 记录确实在整条线程日志里"，而不是在 enqueue 的返回值上确认。

`docs/DESIGN.md` 没有为 fileversion 改动；内核的契约不变。

## 7. 测试策略

| 层 | 怎么测 | 在哪 |
|---|---|---|
| 存储核心 | 单元 + 崩溃矩阵：一个文件系统**模型**按 inode 号跟踪每个文件的 volatile/durable 字节，在参考运行定出的第 k 个持久动作后 freeze，`survive=false` 丢掉未提升的字节、`true` 保留 | `fileversion/*_test.go`，`TestWorkspaceCrashMatrix` |
| 隔离 | 真实进程、真实 cgroup：`systemd-run` 起一个 `Delegate=yes` 的临时服务，服务里的 shell 把自己移进 process leaf，测试在它旁边建执行叶子 | `.github/workflows/codemode-isolation.yml`，`-tags integration` |
| 接线 | 真实终端（PTY）：参考接线在 `/dev/ptmx` 上跑完整交互，transcript 落 `FILEVERSION_EVIDENCE_DIR` | `examples/fileversion` |
| 认证运行 | `FILEVERSION_CERTIFY=1` 把每个不可用前提变成失败 | 全部 |

崩溃矩阵的模型有一个已踩实的坑：它按 inode 号索引，而 ext4 把释放的 inode 号立即复用，tmpfs 和 btrfs 不复用。第二次写的候选文件在 CI 上拿到第一次被替换的旧文件的号、沿用了旧 node，handle 读回旧字节而磁盘已是新字节。修法是新建文件总开新 node（8eb4a83）。同样的 runner 事实也打在产品的 `identityOf`（`dev:ino`）上——`TestBranchInventoryParksOnAnUnknownEntry` 为此在 identity 未变时跳过那一步断言。

## 8. 已知边界

65 行计划的最后状态是 59 行关闭；40–45、47–49、52、53 是带清单关闭的，清单提成了 issue。按主题：

| 主题 | issue | 性质 |
|---|---|---|
| 崩溃后的席位准入只看内存里的席位声明 | #43 | 死掉的声明随进程消失，继任者可能带着未完成的义务入座 |
| 冻结的 S 阶段能否交接，两处代码读法相反 | #44 | 契约决定先于修代码 |
| 空替换在预览里显示成旧大小 | #45 | 预览层；写入层已修 |
| 审批预览与切换检测在普通会话里的三个缺陷 | #46 | 路径含空格/制表符/引号；分支预览；普通文本误报切换 |
| 接受编辑后 pending 的 `write_intent` 挡住下一轮 | #47 | 低层集成 |
| 取消或被取代的切换请求仍写入、提交、占名 | #48 | switch apply/commit 一族 |
| redirect 结算：隔离区推进、epoch 重试、旧式 run_exit | #49 | 状态机 |
| 恢复方向、释放与报告 | #50 | 崩溃矩阵那一例已修 |
| 目录分支在 dir_complete 前发布、取消的名字被占 | #51 | branch |
| 失败扫描后公开列表显示未应用的版本 | #52 | switch/line |
| 验收测试分辨力不足；PTY 场景在本机跳过 | #53 | 测试 |
| 七处文档与源码不符 | #54 | 文档 |
| 三条（后加一条）间歇失败 | #55 | 测试 |

#43、#45、#53、#54、#55 直接核过源码；其余沿用门审记录的行号与用例名，未逐条复核。

## 9. 非目标

- 不是通用版本控制系统：没有 merge、没有跨仓库协作、没有远端。
- 不在捕获范围里：版本库本身必须在被管理的树之外，把它放出去是 host 的事。
- 不支持 Linux 本地持久文件系统以外的环境：没有 in-process 回退，`Create`/`Open` 在其他平台返回 `ErrUnsupported`。
- 版本从不自动删除：删除是显式、受保护的操作，物理空间只通过显式 sweep 回收。
