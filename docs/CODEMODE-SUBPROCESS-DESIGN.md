# codemode 子进程隔离设计契约

本文记录 codemode 卫星子进程后端（`SubprocessExecutor`）的设计契约：它补什么缺口、改了哪些接口、跨进程协议如何运作、资源边界如何兑现、死亡与清理如何结算、接线者需要准备什么。它是 `docs/CODEMODE-DESIGN.md` 的补充契约，覆盖该文 §5、§6、§7 在子进程后端下的增补语义；原契约保持不变。实现基线：`codemode/subprocess*.go`、`codemode/internal/wire`、`codemode/internal/child`、`codemode/cmd/codemode-child`，日期 2026-11-29。

## 1. 这是什么、补什么缺口

本节说明子进程后端的定位。默认后端 goja 在宿主进程内求值，`ExecutorProfile` 如实声明三项 guest 资源域（步数、内存、强制停止）均不支持；一次失控的大分配没有操作系统级的边界。子进程后端是 opt-in 的第二档承诺：每次执行新起一个子进程，放进它独占的 cgroup（Linux 按进程组管理资源的机制），内存、CPU 和进程数由内核约束，停止时整棵进程树一起结束。宿主保留 registry、审批和工具执行，子进程只负责求值。

两项已确认的边界：这一档是资源边界，不是权限沙箱——解释器被攻破后的文件系统、网络、系统调用访问不在承诺内，该权限轴是独立的第三档后端（Wasm 引擎或容器），在 issue #35 之后另行裁决；goja 保持默认档位，需要隔离的服务通过 `WithExecutor` 显式选择本后端，任何失败都不会回退到进程内执行。

## 2. 已裁决的三项选择（2026-11-29）

1. **默认执行档位**：普通接线只创建 CodeMode，不增加二进制；隔离服务显式配置 `SubprocessExecutor`。代价是默认运行仍无 OS 级资源边界。
2. **隔离部署要求**：使用隔离的 Linux 服务随应用交付 child binary 并给出可委派的 cgroup 目录；不满足时构造失败。不把虚拟地址 rlimit 或 Go 软限制当替代。
3. **child 故障的上层体验**：超时与取消仍是软错误；child 自发 OOM、崩溃或协议损坏若先于其他终因发生，按 `FailureInternal` 硬错误中断 Agent 轮次，不自动重试——重试可能重复已经开始的业务工具。合法输出超过传输上限同样中断轮次。

## 3. 接口变更

本节列出对既有契约的改动。`Executor` 三方法与 `WithExecutor` 注入方式不变；`Host` 三个方法的签名不变，只在契约上补一条死亡例外：进程内后端继续依靠 `defer FinishDelivery` 保证预留的回复进入唯一 resolver 入口；子进程后端多出一条路径——guest 已退出、回复无法确认是否送达时，该 reservation 结算为 aborted，完成情况未知，禁止重放，工具副作用仍归已开始的宿主调用。

`Control` 新增一个方法，完整定义如下（`codemode/executor.go`）：

```go
type Control interface {
	RegisterInterrupt(fn func())
	StopRequested() bool
	ScriptSettled()
	PrintString(s string) (written int, exhausted bool)
	ExecutorFailed(err error)
}
```

`ExecutorFailed` 只接受非 nil 的基础设施错误，由后端任意线程在发现故障的那一刻调用；它在同一把短锁内完成首因登记、`hardPending` 发布和停止转换（`bridge.go` 的 `raiseHard`），锁内不做任何 I/O 或 kill，锁外才把故障交给 supervisor。首因是它时沿既有路径返回 Go 硬错误中断轮次；已有 timeout、cancelled 等终因时只进诊断。goja 后端没有这类故障，从不调用它；所有实现 `Control` 的宿主和测试替身必须补齐该方法，这是源代码级兼容性变化。

顺带修正两处存量缺陷：`tool.go` 的 owner 错误分支原走 `hardExit`，会递减 owner 从未占用的 `hostOutstanding`，改走 `raiseHard`；`awaitBoundedDrain` 原按 outcome 内容是否为空决定是否调用 `onRunReturned`，被中断的 VM 返回空 outcome、nil error 时漏记 `vmExited`，改为按"已收到 ownerDone"的事实处理，并在 owner 真实 join 后补写退出快照。

## 4. 跨进程协议

本节规定宿主与子进程之间的消息。宿主侧三个角色：代理 owner 是唯一调用真实 `Host` 与 `Control` 的 goroutine，reader 解析帧并校验顺序后送入容量为 2 的队列，writer 串行写帧；reaper 由平台层持有，记录直接子进程的 Wait 结果。子进程侧只有一个 owner：发请求、阻塞等应答、运行 VM，一次只有一个未应答请求。

每帧是 4 字节大端长度前缀加一个 JSON 对象，上限 16 MiB，长度在分配缓冲之前检查。envelope 定义如下（`codemode/internal/wire`）：

```go
type Frame struct {
	Version    uint32          `json:"version"`
	Epoch      string          `json:"epoch"`
	Generation string          `json:"generation"`
	Seq        uint64          `json:"seq"`
	Kind       Kind            `json:"kind"`
	RequestID  uint64          `json:"request_id"`
	CallID     uint64          `json:"call_id"`
	Body       json.RawMessage `json:"body"`
}
```

epoch 是宿主为每次 Run 生成的随机 128-bit 标识，seq 每个方向从 1 起连续递增，request_id 关联同步请求与应答，call_id 只携带真实 Host 返回的 ID。接收方对每帧做严格校验：版本、epoch、generation 全等，seq 连续，kind 属于下表，无未知字段，无重复 JSON key，body 非空且非 null；任何一项不符都是协议错误，结束该执行。

| 方向与 kind | body | 完成条件 |
| --- | --- | --- |
| 宿主→`hello`；子→`ready` | `{"engine_version":string}` | 版本、引擎、epoch、generation 全匹配，引擎版本要求精确相等 |
| 宿主→`init` | `{"source","tools","limits","discovery"?,"search_corpus"?}` | 子进程校验后安装代理；启用发现时在 cgroup 内重建声明和索引，再启动脚本 |
| 子→`submit`；宿主→`submitted` | 请求 `{"name","args"}`；应答 `{"failure","stopped"}` | 宿主调真实 Submit；`stopped` 取自调用后的真实 `StopRequested()`，是子进程唯一可据此 interrupt 的信号，绝不从 FailureKind 推断 |
| 子→`reserve`；宿主→`reply` | 成功 `{"ok":true,"value"}`；失败 `{"ok":true,"failure"}`，失败载荷只在 `failure.value` 放一份；无预留 `{"ok":false}` | 宿主成功 Reserve 后先把 CallID 记入 open 集合，再发送 |
| 子→`finish`；宿主→`finished` | 均为 `{}` | 宿主做一次 open→closed 转换并调用一次 `FinishDelivery`；子进程收到确认后才继续下一次 Reserve |
| 子→`settled`；宿主→`settled_ack` | 应答带 `{"stopped"}` | 宿主先调 ScriptSettled；子进程等到确认才开始终值编码，收尾期 getter 触发的拒绝保持 rejected promise 语义 |
| 子→`print`；宿主→`printed` | `{"text"}`；`{"written","exhausted"}` | 按真实 stdout 预算记账；单块至多 2048 UTF-8 字节 |
| 子→`done`；宿主→`exit` | `{"value","value_omitted","images","failure"}`；`{}` | done 只是候选：`failure.kind` 只允许 script、result_encoding、internal，internal 立即触发 `ExecutorFailed`；宿主接受后登记 expected-exit 再发 exit |

单未应答请求规则由 reader 在短锁内登记、writer 完整写出应答后解除；若上一个应答仍在写入时收到新请求，reader 等待那次写入完成再判定，防止把"子进程刚读到应答就发下一请求"误报成错序。

发现使用 wire v2，宿主和 guest 须同版升级；旧版在握手中拒绝，不发送 `init`。`search_corpus` 由宿主从绑定代提取，与 `tools` 同下标。spawn 前对实际待发的 `init` 做 `PreflightInit`，发现字段合计另计固定 40 字节，每份语料另计 `4 + 6*len(text)`；溢出或超 16 MiB 拒绝启动。省略广告中的声明不会缩小 `init`。

发送前的预算预检由 `wire.Preflight` 完成，三组公式均在发送 init 前验证，乘加带溢出检查：标准失败 reply 为 `1024 + 12·HostResultBytes + 128·(MaxImages+1) + 6·512`，默认值下等于 12,588,160 字节；每个工具名的 submit 为 `1024 + (6·len(name)+2) + 6·ArgsBytes`；done 空图片基础载荷为 `1024 + 6·OutputBytes + 6·512`。默认预算下 1 MiB 控制字符 Content 的合法 tool_error 完整传递且可被脚本 catch；线上若再次携带第二份 ToolValue，`ValidateReply` 拒绝。重复图片引用的次数没有 MaxImages 上界，足够大的合法数组仍可能超帧并以 internal 中断轮次，这是已披露的后端差异。child 侧 done 的处理分两步：保守估算（每字节按六倍计）在帧内时直接发送；估算超出时改为精确编码一次再判定，只拒绝确实放不下的载荷——这一步的工作内存由 child 的 cgroup 配额约束，超限载荷会被 OOM kill 按 internal 结束，不会无界增长；这是对原设计"不构造超大缓冲"的已披露偏差。宿主侧 reply 在任何 IPC 缓冲构造之前按已编码字节的实际长度检查（桥先把 ToolValue 限制在 HostResultBytes 内，含非标准 Status 字符串），超限按 internal 结束。

## 5. 资源边界与停止

本节定义 Profile 承诺如何兑现。每次 spawn 前建立独立叶 cgroup，写入 `memory.max=实际内存值`（取 `Config.GuestMemoryBytes`，零值用 256 MiB，向下取整到页，小于一页拒绝）、`memory.swap.max=0`、`memory.oom.group=1`、`cpu.max="100000 100000"`（约一核）和 `pids.max=128`，再通过 Go 的 `UseCgroupFD`（clone3 加 `CLONE_INTO_CGROUP`）让子进程从创建起就在该叶目录内，没有"先运行再迁移"的窗口。启动与 Wait 由同一个锁定 OS thread 的 goroutine 持有并设置 `Pdeathsig=SIGKILL`，创建线程活到子进程被回收为止。缺少 clone3、控制文件或写权限都不启动脚本。

`memory.max` 允许内核临时超限，配额包含 cgroup 计费的 guest 运行时、goja 和通信缓冲，并非纯 JS 堆；`GuestMemoryBytes=true` 据此声明，`GuestForceStop=true` 由 `cgroup.kill` 覆盖整棵子树兑现，`GuestStepLimit` 仍为 false。`GOMEMLIMIT` 是软限制，不参与兑现。

停止在任何 spawn 之前注册 interrupt hook，hook 只关闭一次内部 kill 通知通道；独立的 kill 监督 goroutine 收到通知立即写 `cgroup.kill=1`，不等子进程协作中断，也不发停止 RPC；spawn 返回后再检查一次，与 spawn 交错的停止同样到达新进程。子进程只继承协议 FD、stderr 和最小环境（`PATH`、`HOME=/`、`LANG=C.UTF-8`、`GOTOOLCHAIN=local`），工作目录为 `/`，父管道读到 EOF 即结束进程。

## 6. 生命周期、首因与清理

本节规定一次执行从占槽到释放的条件。spawn-per-exec，不设池、不自动重启；启动、握手、脚本执行都消耗既有 WallClock；收到 done 后正常退出等待至多 `VMExitTimeout`，超时上报 internal 并 kill。退出顺序固定：等直接子进程 Wait → 确认叶 cgroup 无活进程（尚有后代时先 `cgroup.kill`，按 `cgroup.events` 的 `populated 0` 判定，受 `VMExitTimeout` 约束）→ 关闭宿主侧管道端，reader 到 EOF 或超时后关闭读端强制结束 → join 全部 goroutine → 把仍 open 的 reservation 逐个结算为 aborted → 删除叶 cgroup。`Run` 只在以上全部完成后返回；删除被拒时每秒重试，live 槽位保留到目录消失。

首因沿既有规则：首个终因在 `e.mu` 内选定，之后到达的一切只记诊断。没有新增 FailureKind。

| 事件 | 无既有终因时 | 已有终因时 |
| --- | --- | --- |
| 完整 done、exit code 0、清理完成 | 接受正常值，或登记 script/result_encoding 软失败 | 保留首因，丢弃候选成功 |
| 正常退出但缺 done/exit 协议 | internal，经 ExecutorFailed 作为 Go 硬错误 | 只记异常退出诊断 |
| EOF 半帧、写入失败、版本错误、错序 | internal，立即关门并 kill，再回收 | 保留首因，继续清理 |
| OOM kill、崩溃、异常信号 | internal；OOM 只作有证据的原因细节 | timeout/cancelled 等原原因保持 |
| deadline / 取消 / Close | 由既有 supervisor 选择 timeout / cancelled | 后到停止原因只记诊断 |

"cancelled means the script result settled, not that host work stopped" 继续成立并可观测：响应返回后可能 `VMsNotExited=0`、`DeliveriesInFlight=0` 而 `HostOutstanding=1`、`LiveRuns=1`，直到最后一个宿主工具返回且 worker join，槽位才释放。

## 7. 测试覆盖

本节列出验收面。无标签测试：协议帧编解码（长度前缀在分配前拒绝、未知字段、重复键、seq 间隙、epoch 不匹配、null body）、三组预检公式（含评审算例 12,588,160 与工具名上界 2,730,495）、`ValidateReply` 单份载荷规则；子进程侧 Serve 在内存管道上覆盖纯返回、工具往返、B2 getter 成功回归、单份失败可 catch、`stopped=true` 结束运行、握手拒绝、父端 EOF、打印分块与屏障钩子。`linux && integration` 标签测试构建真实二进制并在真实 cgroup 中 spawn：纯返回、工具往返与逐 CallID 的 `FinishDelivery` 恰好一次、B2 getter、超时 kill 与退出记录、三种死亡窗口（预留后 resolver 前、resolver 后 finish 前、reader join 后队列残留）各恰好一次结算且不重放、OOM kill 以 `memory.events.local` 的 `oom_kill` 计数为证、预检失败不 spawn、外来二进制握手拒绝。缺少前置能力时测试失败而非跳过；专用 CI 工作流 `.github/workflows/codemode-isolation.yml` 负责建立委派目录。

## 8. 部署与非目标

接线者需要：Linux 与 cgroup v2；从同一源码构建的 `codemode-child`（`go build ./codemode/cmd/codemode-child`），绝对路径且可执行；一个已向子目录委派 memory、cpu、pids 控制器的 cgroup 目录。构造函数校验这些输入但不启动进程；clone3 是否可用、创建线程的调度策略、已安装二进制的引擎与协议版本在每次 Run 的握手阶段检查，失败不运行脚本；非 Linux 构造返回 `ErrUnsupported`。

非目标：工具自身分配、把脚本内嵌套审批的等待移出 WallClock（外层 run_code 审批本就在 Execute 之前、不计时）、长任务语义（#35）、跨调用状态、harness 接线、文件系统/网络/系统调用权限隔离（第三档后端，#35 之后裁决）。所有实现依赖都在卫星内，本后端只使用标准库；内核闭包与 `kernel-closure-guard` 不受影响。
