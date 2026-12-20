# fileversion 示例

文件版本卫星的参考接线：一个受管目录，agent 的每一次写入都被版本化、经 owner 批准、并经版本层的写服务落盘。

## 构建

第一次看看用 `go run ./examples/fileversion probe` 就够。这个二进制同时也是受限暂存区的宿主程序——被重执行进沙箱时充当 launcher、wrapper 与 measure 载荷——因此它连同加载器与库必须放进暂存区的合成根（32 MiB）。静态且去掉符号的构建放得下；默认的 `go run` 产物（约 30 MB）正卡在边界上，可能放不下：

```
CGO_ENABLED=0 go build -ldflags='-s -w' -o fileversion-example ./examples/fileversion
./fileversion-example probe
./fileversion-example run -workspace DIR
```

在 module 根目录构建。一次运行的默认路径都放在工作区目录旁边，从不放进工作区内部。

## 子命令

```
go run ./examples/fileversion probe [-writable]
go run ./examples/fileversion run -workspace DIR [options]
```

`probe` 打印本机能提供的隔离能力（`Mode`、测到的机制，以及拒绝更强模式时的全部 `Reasons`）。`run` 在 `DIR` 上打开一个受管会话，循环接收提示，直到 `/quit` 或中断。

## 探测

`probe` 向版本层的能力探测询问本机能给只读档什么；`probe -writable` 询问可写档，本构建一律拒绝。探测是实测：它把本程序重执行进命名空间，用受管根之外的金丝雀测量隔离。报告打印 `Mode`（`ReadOnly` 或 `Neither`）、`StopMethod`、以 `(not measured)` 显示的 backing 与 profile 字段，以及每个原因一行——原因码、探测的步骤、系统调用号（本构建为 0）、传到原因里的 errno（没有则为 0），以及一句话说明。`Neither` 加 `UnsupportedPlatform` 表示本机不是 linux/amd64；`NoBoundedSlot` 表示可写档需要部署者准备的槽位（认证测试用 `FILEVERSION_TEST_SLOT`；`probe` 没有槽位旗标，也不会提供）；`UnsafeGroups` 指出某个可见路径能被身份的主组或附加组写入。原因码全表见 [fileversion/README.md](../../fileversion/README.md)。探测给出的少于一次调用所需时，这次调用在运行前就被拒绝，shell 工具打印同样的原因。`go run` 产物放不进合成根时，测量会报 `no space left on device`；改用静态二进制探测。

## 运行

第一次运行把受管目录变成一个工程：创建版本库，把现有文件提交为 `main` 线的第一个版本，并在账本里记录工程、物理副本与线程。之后的运行打开同一个工程。

会话在构造 agent 之前冻结本次运行的工具：已知目标的 `edit_file`、受限的 `shell`、一次性的 `codemode`，以及经会话加入的五个版本工具（`list_versions`、`read_version`、`resolve_version_ids`、`version_operation`、`switch_version`）。每次写入都要 owner 批准：程序打印确切的计划（路径、动作、旧与新状态的大小、源与目标版本、已捕获的手改清单）并读入一行；`y` 表示批准。

每一轮的收尾把三项观察分开显示，都由本示例自己算出，比 host 自己的报告弱：本轮某个工具结果里是否出现换线文本（`ErrReplan`，按子串匹配）、运行报告了换线，或保存点的原因写明回复已换线；本示例的 `SyncThreadRecord` 包装器在本次运行中是否确认过一条 `input_queued` 记录；最终回复的历史里是否有一条等于提示词的 user 消息。即使迭代被中断，也会等本轮的保存点提交。

## 一次会话的步骤

1. 先引导工程，再持有会话库，再打开会话。第一次 `run -workspace DIR` 创建版本库、打开工作区（先打开版本库，再取根登记锁并在其下把物理根登记进 `-registry`，然后依次取按副本号排序的副本锁与项目锁）并提交第一个版本；之后 `run` 才取 `-store DIR` 的进程所有权，`host.Open` 在该所有权下再次打开工作区。
2. 看账本。账本里有待决工作或未关闭的义务——一轮中途被 kill 或崩溃留下的就是——时 `run` 照常启动：`host.Open` 吞下 `recovery required`，把会话打开成只用于恢复的句柄并照常构造 agent，`run` 进入提示符。之后这个会话的每条提示都被拒绝，打印「the session recovers; run Recover and settle its decisions first」，直到有客户端调用 `fileversion/host` 的 `Session.Recover`——没有别的待决项时它解除封锁；被 kill 的运行留下的孤儿义务由下一次被接纳的运行接管并收尾。本示例自己不调用，所以用 `/quit` 离开——义务仍未关闭时会话关闭被拒，示例以 1 退出——用会调用 `Recover` 的客户端结算后再运行。这行拒绝要等满两分钟的保存点等待（`savepointTimeout`）才出现：即使运行在开始前就被拒绝，示例仍会等本轮的收尾工作，`WaitSaved` 要等这次等待结束才返回。中断不属于这种情况：收尾会等在途这一轮的保存点。
3. 先冻结工具，再构造 agent。`edit_file`、`shell` 与 `codemode` 三个登记连同策略在构造 agent 之前冻结；五个版本工具经会话加入。
4. 接收提示。每个提示都是持久线程 `-thread` 上的一次受管运行：轮首扫描与模型调用并行，每次写入都经打印出的计划批准，收尾把三项观察分开显示（算法见「运行」一节）以及保存点。本示例自己不入队任何 steering 输入，因此「队列记录已确认」这一项只有在内核层面的客户端写入过时才会观察到。
5. 用 `/quit` 或中断离开。会话关闭——仍欠义务时以 `ErrPendingWork` 拒绝，示例随即以 1 退出——会话库的所有权释放；版本库、登记表与会话库留在工作区旁边，供下一次运行使用。

## 选项

| 选项 | 默认值 | 含义 |
| --- | --- | --- |
| `-repository DIR` | 工作区同级的 `.<name>-fileversion/repository` | 版本库 |
| `-registry FILE` | `.<name>-fileversion/roots.json` | 根登记表 |
| `-store DIR` | `.<name>-fileversion/store` | 会话库（由本进程持有） |
| `-slot DIR` | 无 | 可写暂存副本所在的持久有界槽位 |
| `-project`、`-copy`、`-thread` | `main` | 账本、物理副本与线程 |
| `-quota BYTES` | 版本库默认值 | 新版本库的额度 |
| `-max-iter N` | 内核默认值 | 一次运行的迭代上限 |
| `-codemode-paths a,b` | `codemode.out` | codemode 脚本可写的路径 |

模型提供方是内核的 OpenAI 兼容适配器：必须设置 `OPENAI_API_KEY`，`OPENAI_MODEL` 与 `OPENAI_BASE_URL` 可选。

## 清理命令

提交将越过额度时，版本库整体拒绝，库和本示例都不删除任何东西，由 owner 自己选择：

| 命令 | 含义 |
| --- | --- |
| `/usage` | 占用、额度与每条线的版本 |
| `/estimate vN` | 删除版本 `vN` 能收回多少，并列出每条拒绝 |
| `/delete vN` | 删除 `vN`；线头与具名版本都受保护规则约束，会被拒绝 |
| `/sweep` | 清扫已删除版本占用的字节 |
| `/quit` | 退出 |

## 受限 shell 与沙箱角色

本程序就是受限暂存区的宿主程序：被重执行进沙箱时，它运行库里实现的 launcher 与 wrapper 角色；作为能力探测的命令时，它运行 measure 载荷。它提供暂存区的 runtime manifest（自己加上加载器与库），因此探测会实测本机的隔离，而不是报告宿主没有给出可测量的命令。合成根是一块 32 MiB 的有界内存盘：默认的 `go run` 产物（约 30 MB）加上加载器与库正卡在这个边界上，可能放不下，测量结果会报 `no space left on device`；静态且去掉符号的构建（`CGO_ENABLED=0 go build -ldflags='-s -w'`，约 22 MB）放得下。在本机上程序测出只读档（`Mode: ReadOnly`，`StopMethod: namespace-init-reap`）；可写档需要 `-slot DIR` 给出的有界槽位，以及本构建尚未测量的几项证明。

shell 工具在本构建下拒绝每次调用：格式不对的调用、没有操作或作用域绑定失败的调用在探测之前就被拒；被接纳的调用会探测可写档，无论探测回答 `Neither` 并给出原因、还是本可给出暂存区，调用都被拒——这次调用的暂存区本应来自其线头节点的前像，前像由受管运行持有、不交给任何工具，所以示例不会自行创建暂存区，并把这道接缝说清楚。宿主的直接工具通道在工具运行之前就拒绝未知写集合，因此模型只能经嵌套执行调用 shell——codemode 脚本，或经 `ExecuteNested` 接纳的子 agent——在父调用的操作之下，并经 owner 的内部批准。

## 认证运行

普通测试运行（`go test ./...`）只验证拒绝路径，本机给不了的部分跳过并打印原因。认证运行把每一个不可用的前置条件都判为失败，从不跳过：

```
FILEVERSION_CERTIFY=1 go test -count=1 ./fileversion ./fileversion/host ./examples/fileversion
```

可写档需要部署者以管理员权限准备的槽位：一个专用的持久文件系统挂载点——或无人共享的有界文件系统上的专用目录——总容量不超过 1 GiB，inode 总数不超过 16384，配置了服务身份时属主必须是它，位于所有工作区与版本库之外。用 `FILEVERSION_TEST_SLOT=/mnt/fileversion-slot` 指向它。未设置时，可写档的认证以 `NoBoundedSlot` 失败；设置了但核验不过时，以它自己的原因失败——共享文件系统、内存盘、超过 1 GiB、超过 16384 个 inode 或属主不是服务身份——原因写进证据。共享文件系统上的普通目录不是槽位，内存盘也不是。可选的加固是让宿主以专用服务身份运行；探测按可达性判定且主组也算，因此身份的组只在能写入某个可见路径时才起作用。

认证运行下，本示例驱动一次性的 codemode 与 `/dev/ptmx` 上的终端流程；模型提供方是脚本化的，不需要密钥。shell 不在驱动之列：本构建的 `shellStager.Create` 拒绝创建任何暂存区（`ErrConfinementUnavailable`），shell 工具也不会向它要暂存区，而是自己拒绝每次调用——没有暂存区时点名探测给出的原因，有暂存区时点名这道接缝——而 `TestCertifRealConfinedShell` 在认证运行下两个方向都失败：本机没有可写槽位，或者有槽位但本构建没有对应的 shell。认证运行是前置条件的失败探测器，当前没有可用的可写 shell 部署。

## 证据放在哪

认证运行保留终端转录：每个场景一份 `pty-<scenario>-<unix-nano>.txt`，放在 `FILEVERSION_EVIDENCE_DIR` 下，默认是仓库的 `.omo/evidence/issue41-fileversion/real/`，测试日志会点名每个文件。会话自身的持久证据就是选项表放在工作区旁边的东西：版本库的版本日志、根登记表与会话库。之后的运行或恢复读的就是它们，示例不会删除其中的任何东西，除非你显式执行 `/delete` 或 `/sweep`。
