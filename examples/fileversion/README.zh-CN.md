# fileversion 示例

文件版本卫星的参考接线：一个受管目录，agent 的每一次写入都被版本化、经 owner 批准、并经版本层的写服务落盘。

## 子命令

```
go run ./examples/fileversion probe [-writable]
go run ./examples/fileversion run -workspace DIR [options]
```

`probe` 打印本机能提供的隔离能力（`Mode`、测到的机制，以及拒绝更强模式时的全部 `Reasons`）。`run` 在 `DIR` 上打开一个受管会话，循环接收提示，直到 `/quit` 或中断。

## 运行

第一次运行把受管目录变成一个工程：创建版本库，把现有文件提交为 `main` 线的第一个版本，并在账本里记录工程、物理副本与线程。之后的运行打开同一个工程。

会话在构造 agent 之前冻结本次运行的工具：已知目标的 `edit_file`、受限的 `shell`、一次性的 `codemode`，以及经会话加入的五个版本工具（`list_versions`、`read_version`、`resolve_version_ids`、`version_operation`、`switch_version`）。每次写入都要 owner 批准：程序打印确切的计划（路径、动作、旧与新状态的大小、源与目标版本、已捕获的手改清单）并读入一行；`y` 表示批准。

每一轮的收尾把三个事实分开显示：回复是否已换线、队列记录是否已落盘、提示是否已进入历史。即使迭代被中断，也会等本轮的保存点提交。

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
