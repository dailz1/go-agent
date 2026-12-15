# fileversion 示例

文件版本卫星的参考接线：一个受管目录，agent 的每一次写入都被版本化、经 owner 批准、并经版本层的写服务落盘。

## 构建

第一次看看用 `go run ./examples/fileversion` 就够。这个二进制同时也是受限暂存区的宿主程序——被重执行进沙箱时充当 launcher、wrapper 与 measure 载荷——因此它连同加载器与库必须放进暂存区的合成根（32 MiB）。静态且去掉符号的构建放得下；默认的 `go run` 产物（约 30 MB）正卡在边界上，可能放不下：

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

`probe` 向版本层的能力探测询问本机能给只读档什么；`probe -writable` 询问可写档。探测是实测：它把本程序重执行进命名空间，用受管根之外的金丝雀测量隔离。报告打印 `Mode`（`Writable`、`ReadOnly` 或 `Neither`）、`StopMethod`，以及拒绝每个更强模式的原因各一行——原因码、来自探测的哪一步、来自系统调用时的调用号与 errno，以及一句话说明。`Neither` 加 `UnsupportedPlatform` 表示本机不是 linux/amd64；`NoBoundedSlot` 表示可写档需要 `-slot DIR` 指向专用有界文件系统上的槽位；`UnsafeGroups` 指出某个可见路径能被身份自己的附加组写入。原因码全表见 [fileversion/README.md](../../fileversion/README.md)。探测给出的少于一次调用所需时，这次调用在运行前就被拒绝，shell 工具打印同样的原因。`go run` 产物放不进合成根时，测量会报 `no space left on device`；改用静态二进制探测。

## 运行

第一次运行把受管目录变成一个工程：创建版本库，把现有文件提交为 `main` 线的第一个版本，并在账本里记录工程、物理副本与线程。之后的运行打开同一个工程。

会话在构造 agent 之前冻结本次运行的工具：已知目标的 `edit_file`、受限的 `shell`、一次性的 `codemode`，以及经会话加入的五个版本工具（`list_versions`、`read_version`、`resolve_version_ids`、`version_operation`、`switch_version`）。每次写入都要 owner 批准：程序打印确切的计划（路径、动作、旧与新状态的大小、源与目标版本、已捕获的手改清单）并读入一行；`y` 表示批准。

每一轮的收尾把三个事实分开显示：回复是否已换线、队列记录是否已落盘、提示是否已进入历史。即使迭代被中断，也会等本轮的保存点提交。

## 一次会话的步骤

1. 先持有会话库，再打开工作区。`run -workspace DIR` 先取 `-store DIR` 的进程所有权，再依次取根登记锁、按副本号排序的副本锁与项目锁。在项目锁下把物理根登记进 `-registry`，创建或接管版本库（`-repository`），折叠账本。
2. 看账本。账本里有待决工作或未关闭的义务——一轮中途被 kill 或崩溃留下的就是——时，`host.Open` 以 `recovery required` 拒绝，`run` 打印这个错误后退出。中断不属于这种情况：收尾会等在途这一轮的保存点。本示例没有自己的恢复命令；调用 `fileversion/host` 的 `Session.Recover` 的客户端会结算文件侧能自行结算的部分，并报出仍需 owner 决定的事项。
3. 先冻结工具，再构造 agent。`edit_file`、`shell` 与 `codemode` 三个登记连同策略在构造 agent 之前冻结；五个版本工具经会话加入。
4. 接收提示。每个提示都是持久线程 `-thread` 上的一次受管运行：轮首扫描与模型调用并行，每次写入都经打印出的计划批准，收尾把事实分开显示——回复是否已换线、队列记录是否已落盘、提示是否已进入历史，以及保存点。本示例自己不入队任何 steering 输入，因此「队列记录已落盘」这一项只有在内核层面的客户端写入过时才会观察到。
5. 用 `/quit` 或中断离开。会话关闭、会话库的所有权释放；版本库、登记表与会话库留在工作区旁边，供下一次运行使用。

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

shell 工具每次调用都重新探测本机。探测回答 `Neither` 时，工具返回一条列出全部原因的拒绝。宿主的直接工具通道在工具运行之前就拒绝未知写集合，因此模型要经 codemode 脚本调用 shell（在脚本这次调用的操作之下，并经 owner 的内部批准）。探测给出的暂存区要由本次调用的前像（线头节点的树）物化，前像由受管运行持有、不交给任何工具；示例不会自行创建暂存区，并把这道接缝说清楚。

## 认证运行

普通测试运行（`go test ./...`）只验证拒绝路径，本机给不了的部分跳过并打印原因。认证运行把每一个不可用的前置条件都判为失败，从不跳过：

```
FILEVERSION_CERTIFY=1 go test -count=1 ./fileversion ./fileversion/host ./examples/fileversion
```

可写档需要部署者以管理员权限准备的槽位：一个专用的持久文件系统挂载点，总容量不超过 1 GiB，inode 数有界，位于所有工作区与版本库之外。用 `FILEVERSION_TEST_SLOT=/mnt/fileversion-slot` 指向它。未设置或核验不过时，可写档的认证以 `NoBoundedSlot` 失败，原因写进证据。共享文件系统上的普通目录不是槽位，内存盘也不是。可选的加固是让宿主以没有附加组的专用服务身份运行：探测按可达性判定，因此身份的组只在能写入某个可见路径时才起作用。

认证运行下，本示例驱动真实的受限 shell、一次性的 codemode 与 `/dev/ptmx` 上的终端流程；模型提供方是脚本化的，不需要密钥。

## 证据放在哪

认证运行保留终端转录：每个场景一份 `pty-<scenario>-<unix-nano>.txt`，放在 `FILEVERSION_EVIDENCE_DIR` 下，默认是仓库的 `.omo/evidence/issue41-fileversion/real/`，测试日志会点名每个文件。会话自身的持久证据就是选项表放在工作区旁边的东西：版本库的版本日志、根登记表与会话库。之后的运行或恢复读的就是它们，示例不会删除其中的任何东西。
