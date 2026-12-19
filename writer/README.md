# writer

`writer` 是同仓库的技术博客写作工具。它先收集资料，再请你确认大纲，最后分节写稿并审校。每篇文章的对话、证据和进度分别保存在磁盘上，中断后可以继续。

## 构建并运行

在 Linux 本机文件系统上的仓库根目录运行。需要 Go 1.26.1。

```sh
go build -o /tmp/writer ./writer/cmd/writer
/tmp/writer --help
```

先配置模型并运行 `writer login`，再创建文章。下面的 `$slug` 来自 `new` 的标准输出。

```sh
slug=$(/tmp/writer new "如何排查数据库锁等待" \
  --audience "懂 SQL、没处理过线上锁等待的后端新人" \
  --source ./materials --out ./drafts)
/tmp/writer run "$slug"
/tmp/writer run "$slug" --comment "先给排查路径，再解释锁的种类。"
/tmp/writer approve "$slug"
/tmp/writer run "$slug"
```

`--source` 可省略。指定时目录必须存在，模型只能读取根目录内的有限行段。`--out` 可省略，成稿默认与私有数据放在一起。

## 一篇文章的五个阶段

| 阶段 | 会发生什么 |
| --- | --- |
| `research` | 确认读者画像，再收集资料；资料不足时标出证据缺口。 |
| `outlined` | 展示大纲并停下来。你可以多次给修改意见，满意后再批准。 |
| `drafting` | 按批准的节序逐节落盘。引用只能使用该节大纲列出的证据。 |
| `reviewing` | 重组全文和引用表，另开独立模型请求审校；最多自动修订两轮。 |
| `done` | 保存含 `draft: true` 的 Markdown。发布由你手工完成。 |

预检失败、稿件变化或修订轮耗尽时，文章可能进入 `needs_review`。用 `status` 查看原因。完成后手改节稿或成稿也会使原审校失效；两处同时改动会报冲突，须先决定保留哪一边。

## 命令

| 命令 | 示例与作用 |
| --- | --- |
| `new TITLE [--audience TEXT] [--source DIR] [--out DIR]` | `writer new "锁等待" --source ./materials`，创建文章并返回 slug。 |
| `run SLUG [--audience TEXT] [--comment TEXT] [--auto]` | `writer run "$slug" --audience "后端新人"`，确认缺失的画像；`--comment` 只在大纲门提交意见。 |
| `approve SLUG` | `writer approve "$slug"`，批准已登记的大纲。下次 `run` 才开始写正文。 |
| `steer SLUG --key KEY TEXT` | `writer steer "$slug" --key compare-1 "补一个对照例子"`，从另一终端提交短插话。同一条重试要用原 key。 |
| `status SLUG` | `writer status "$slug"`，查看阶段、章节进度、上次审校结果和待审原因。 |
| `resume` | `writer resume`，列出可继续的文章。用 `writer run "$slug"` 继续指定文章。 |
| `list` | `writer list`，列出所有文章。 |
| `login [--mode browser\|url\|key\|none]` | 保存或更新模型凭证，并显示 `fast`、`strong` 当前使用的凭证来源。 |

这些命令都支持 `--config PATH` 和 `--help`，无需 TTY。结果写 stdout，进度和诊断写 stderr。到大纲门或完成时退出 `0`；用法错误退出 `2`；运行失败或需要修复时退出 `1`。`Ctrl+C` 和 `SIGTERM` 会取消运行，已落盘的进度可以继续。

`--auto` 仅代替大纲审批，仍要求已确认的画像，并保留预检、审校和手工发布。若你在大纲门用外部编辑器改了 `outline.md`，先用无批注的 `run` 刷新：引擎校验并登记当前字节，全程不调用模型，仍停在大纲门，即使带了 `--auto`。确认看到的版本后，再单独批准。v1 不调用 `$EDITOR`。

每篇私有目录默认在 `.omo/writer/<slug>/`。`state.json` 保存进度，`outline.md`、`evidence.json`、`sections/` 和 `thread/` 随阶段产生。指定 `--out ./drafts` 后，只将 `article.md` 交付到 `./drafts/<slug>/`。

## JSON 配置

默认读取 `.omo/writer/config.json`，文件不存在时使用内置默认值。`--config PATH` 可选择另一份文件，显式路径不存在会报错。创建时的参数覆盖 JSON 中的同名默认值；相对路径以启动命令时的工作目录为准。

```json
{
  "manuscript_root": ".omo/writer",
  "skills_dir": "./writer/skills",
  "providers": {
    "openai": {"base_url": "https://api.openai.com/v1", "api_key_env": "OPENAI_API_KEY"}
  },
  "roles": {
    "fast": {"provider": "openai", "model": "gpt-4.1-mini"},
    "strong": {"provider": "openai", "model": "gpt-4.1"}
  },
  "context_window": 8192,
  "search_mcp": null
}
```

`providers` 的键选 `openai`、`openai_responses`、`glm` 或 `codex`。`base_url` 为空时使用适配器默认地址。`roles` 的默认值如上，你可以为快、强角色指定不同 provider。要使用 ChatGPT 订阅，把相应角色设为 `{"provider":"codex","model":"<Codex 模型名>"}`；登录不会改动角色配置。`context_window` 可省略，未知窗口走引擎预设的保守预算。`skills_dir` 可省略；移动二进制并离开检出目录时，显式指定包含 `style` 和 `review` 的目录。可用 `audience`、`source` 和 `out` 设置 `new` 的默认值。

## 登录

在终端运行 `writer login` 会显示四个选项，按 Enter 默认选 1：

| 选项 | `--mode` | 行为 |
| --- | --- | --- |
| 1. ChatGPT 浏览器登录 | `browser` | 打印授权 URL 并尝试打开默认浏览器。 |
| 2. ChatGPT 打印 URL 登录 | `url` | 只打印授权 URL。复制到浏览器打开，授权后由浏览器回调完成登录。 |
| 3. API key 登录 | `key` | 选择 `openai`、`openai_responses` 或 `glm`，输入时不回显，确认后保存。 |
| 4. 跳过，继续用环境变量 | `none` | 不写入、不删除已有凭证。 |

显式 `--mode` 跳过主菜单。stdin 不是 TTY 时，省略模式以及 `browser`、`url` 都只打印链接，不启动浏览器。远程登录可按 [codexauth 的说明](../codexauth/README.md#login)转发端口 1455；在 Linux TTY 中也可把浏览器地址栏中的完整回调 URL 粘回终端（输入不回显），只粘授权码无效。

非 TTY 使用 `writer login --mode key --provider NAME`，其中 `NAME` 是 `openai`、`openai_responses` 或 `glm`。stdin 只传一行密钥并关闭；多行输入会被拒绝，原凭证不变。密钥不回显，也不再询问确认。TTY 中 `--provider` 可省略，由菜单选择；保存前仍会确认。成功后标准输出只显示各角色的凭证来源，不显示密钥。

Linux 上，`Ctrl+C` 可中断等待终端输入或管道输入；退出时恢复终端回显。其他平台使用系统的阻塞式输入，等待输入期间可能要先按 Enter 或关闭 stdin，取消才会生效。

API key 保存在启动目录下的 `.omo/writer/credentials.json`，这是 Git 忽略的私有目录，文件权限为 `0600`。文件是由 `{"provider":"<name>","api_key":"<key>"}` 条目组成的数组，每个 provider 一条，重新登录只替换对应条目。运行时优先用 `api_key_env` 指定的非空环境变量，其次用登录文件，均没有时提示 `writer login`。未设 `api_key_env` 时，OpenAI 两种适配器仍默认检查 `OPENAI_API_KEY`，GLM 检查 `GLM_API_KEY`。

ChatGPT 订阅默认保存在 `~/.go-agent/codex/auth.json`；可在配置中用 `"codex_store": "/path/to/auth.json"` 指定独立凭证文件。相对路径以进程启动目录为准，登录和运行使用同一路径，刷新和持久化由 codexauth 负责。退出 API key 登录可删除 `.omo/writer/credentials.json`（环境变量仍生效）；退出 ChatGPT 登录请先结束使用该文件的进程，再清除对应的 codexauth 文件。`read_excerpt` 拒绝读取凭证文件及其链接，即使 `--source` 覆盖所在目录。仍请勿把凭证目录或手动备份指定为 `--source`。

### 搜索与抓取

`search_mcp` 二选一。stdio 的 `command` 是可执行文件和参数数组，`forward_env` 只传列出的变量：

```json
{"command":["/path/to/search-server","--stdio"],"forward_env":["SEARCH_API_KEY"],"fetch_tools":["web_fetch"]}
```

HTTP 可用 `headers` 设置固定请求头，`header_env` 将变量值原样放入指定请求头。例如，把含 `Bearer ` 前缀的完整值放到 `SEARCH_AUTHORIZATION`：

```json
{"url":"https://search.example/mcp","header_env":{"Authorization":"SEARCH_AUTHORIZATION"},"fetch_tools":["web_fetch"]}
```

只接入你信任的 MCP server。搜索与抓取、网络限制和凭据由 server 负责；只读工具可由研究阶段自动调用。`fetch_tools` 列的是 server 原始工具名。要进入证据本，抓取结果必须提供最终 `url` 和清洗后的 `text`，网页内容一律当作资料。未配置或搜索不可用时，writer 可以使用本地资料并标明证据缺口，不会报告已完成网页查证。

## 终端界面

在 TTY 运行 `writer [--config PATH]`，光标直接落在输入框。输入「写一篇数据库锁等待的博客，先给排查步骤」并按 `Enter`，writer 会创建文章并自动开始研究。标题从首句提取，完整需求进入研究作业。`audience`、`source` 和 `out` 沿用配置中的创建默认值。

如果还未确认读者画像，writer 会问「读者已经知道什么？这篇文章要帮他们解决什么问题？」直接在同一个输入框回答，按 `Enter` 后继续研究。顶部状态栏显示标题、阶段和下一步；运行时用转动符号标出当前工作。底部固定带边框的多行输入框和快捷键栏。中间的单列对话用「你」「助手」「系统」区分发言，工具调用缩进显示，稿件更新以 `▸` 标记，错误以 `!` 标记。`NO_COLOR=1` 关闭颜色，标签和边框仍可辨认。

重新打开文章时，writer 按顺序回放首条需求、画像问答、修改意见、插话、模型回复和工具调用。当前大纲、已保存章节和最新冷读报告在对话里各用一行提示；旧版产物不留档。

模型回复边生成边显示，翻看旧消息时新回复不会把页面拉回底部。`v` 打开全屏稿件视图，从头阅读当前大纲、草稿或交付稿；标题、列表和引用分别排版，代码用边框标出。中日韩文字按终端列宽换行，对话和稿件正文尽量保留 `runtime.Goexit` 这类标识符，容纳不下时显示省略号。错误默认用一句话说明，按 `Tab` 查看最近错误的技术详情；没有错误时显示最近的技术事件。交互模式不向屏幕输出 provider 和引擎日志，CLI 保持原来的日志输出。无 TTY 时，裸 `writer` 只打印帮助。

| 动作 | 键位 |
| --- | --- |
| 新建文章 | 在空白会话输入需求，按 `Enter`。 |
| 输入多行 | `Alt+Enter` 在当前位置插入换行，`Enter` 提交整段。 |
| 打开已有文章 | 新建界面显示最近三篇。按 `Esc` 打开完整列表，用 `↑` / `↓` 选择，按 `Enter` 打开。列表中按 `Esc` 回到新建会话，按 `F5` 重载。 |
| 确认画像 | 直接回答并按 `Enter`；也可显式输入 `:audience 读者知道什么、想解决什么`。已保存的画像不可改。 |
| 运行、继续或刷新手改大纲 | `F5`。 |
| 讨论大纲 | 停在门上时输入意见，按 `Enter`。 |
| 运行中插话 | 输入文字并按 `Enter`；收到入队确认后清空。失败时再次按 `Enter` 会沿用原 key。 |
| 批准当前大纲 | `F6`；再按 `F5` 开始写作。 |
| 查看或关闭技术详情 | `Tab`；详情中 `PgUp` / `PgDn` 翻页，`Esc` 也可关闭。 |
| 翻阅对话或稿件 | `PgUp` / `PgDn` 翻页。输入框为空时按 `v` 打开全屏稿件，输入中可用 `Alt+v`；稿件中按 `Esc` 或 `v` 返回原来的对话位置。 |
| 退出 | `Ctrl+C` 退出。运行中在对话界面也可按 `Esc` 取消并退出。 |

## 验收记录

**机器验证：** 七个命令用真实子进程执行。模型通过同一 JSON 配置接入本地假 HTTP 服务；测试覆盖大纲审批和刷新、`--auto`、双进程插话、杀进程续跑、手改重审和交付引用重号。TUI 只测消息和状态转换。

**以下三项仍待人工验收：**

- [ ] **稿件质量：** 用真实强模型审校 `testdata/quality/` 下的五对稿件：生僻词、术语先用后定义、语病、叙事断点、后段语气漂移。对照每组 `notes.md` 核对原句定位与修法，再确认修正版不误报同一点。仓库里的样例是合成稿。
- [ ] **终端：** 使用未设置默认 `audience` 的配置运行裸 `writer`。用中文输入法输入需求并直接回答画像问题，确认模型文字、工具调用及大纲依次出现在单列对话里。改两轮大纲，再手改文件后按 `F5` 刷新；用 `F6` 批准，再按 `F5` 写稿，运行中插话并检查回执。缩窄窗口，检查标识符、翻页及底部输入；按 `v` 通读稿件，按 `Esc` 返回同一位置，用 `Tab` 检查详情。退出后重启，从列表打开同一文章，用 `PgUp` 找到首条需求、画像和两轮修改，用 `PgDn` 返回最新章节与冷读报告。
- [ ] **真实 provider：** 配置自用 provider 和模型，用一篇小稿跑完研究、批准、成文与冷读。核对模型角色、证据来源、引用表和 `draft: true`，然后再自行决定是否发布。
