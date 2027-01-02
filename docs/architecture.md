# 架构

Lamplighter 是一个 Go 程序。Magpie 的插件 `magpie-lamplighter`（npm 包）在 Magpie 的插件宿主（Bun）中启动它；它通过 Magpie 网关（环境变量 `MAGPIE_ADDR`）和 Magpie 配置目录中的文件读取账号、额度和 Codex 的凭证，自己向 OpenAI 查询 Codex 的额度（Claude 的额度只从 Magpie 读取），经网关点火，并提供页面、HTTP 接口和 MCP。

## 模块

| 路径 | 职责 |
| --- | --- |
| `main.go` | 程序入口：打开数据目录和配置，写入接口令牌，启动引擎和内部监听，收到 SIGINT 或 SIGTERM 时退出 |
| `internal/server` | HTTP 路由：页面、状态和操作接口、配置读写、插件宿主的 tool 调用；把配置交给引擎和对外监听 |
| `internal/host` | Lamplighter 与 Magpie 之间的接口 `host.Host` 及其数据类型，见“与 Magpie 的接口” |
| `internal/magpie` | `host.Host` 的实现：网关请求、Magpie 文件的读取 |
| `internal/engine` | 后台循环：主动查询、被动数据、点火、通知、历史和状态页数据；`mcp.go` 提供模型可读 DTO 和额度预测 |
| `internal/mcp` | 对外监听：页面和接口的 `admin_key` 鉴权，`/mcp` 的 MCP Streamable HTTP 协议、`mcp_key` 鉴权和 Origin 校验 |
| `internal/config` | 配置解析、默认值和取值范围；配置文件的读写（`Store`）和数据目录 |
| `internal/providers` | 每个服务一个文件：额度请求和解析、响应头解析、点火请求、候选模型、默认设置；注册表，见下文“服务” |
| `internal/quota` | 额度窗口和上游请求的类型，窗口种类判断，时间解析 |
| `internal/egress` | 按账号的代理发送 Codex 的额度请求 |
| `internal/models` | 缓存网关的模型列表，提供按新旧排列候选模型的工具 |
| `internal/ignite` | 点火时间计算、滑动重置判断、失败分类和失败保护 |
| `internal/failure` | 把点火和额度查询的上游错误分成凭证失效、账号停用、限流，并提炼一句话摘要 |
| `internal/notify` | 额度提醒和多账号合计的提醒、耗尽后的预计恢复、按渠道过滤、Bark 和 webhook 发送、第三方重置信号的读取和转发 |
| `internal/release` | 读取 GitHub 上的最新 Release，比较版本号 |
| `internal/store` | `state.json`、MCP 通知收件箱、额度历史和实例锁 |
| `internal/redact` | 错误文本离开进程或写入磁盘前的脱敏，见“错误文本的脱敏” |
| `internal/web` | 管理页面，HTML、CSS、JS 分文件编辑，运行时合成一个文档 |
| `npm/` | Magpie 插件外壳（npm 包 `magpie-lamplighter`）：Bun 入口启动程序并提供 tools，页面启动文件，见“插件外壳” |

## 进程和数据目录

`lamplighter -listen <地址>` 在 `-listen` 上开内部监听（默认 `127.0.0.1:8317`）。内部监听不要求密钥（接口要求进程的接口令牌，见“HTTP 接口”的“内部监听”），`-listen` 的主机部分必须是回环地址（`127.0.0.0/8`、`::1` 或 `localhost`），否则程序报错退出（`main.go` 的 `checkListen`）；需要从其他机器访问时使用对外监听。数据目录依次取 `-data-dir`、`LAMPLIGHTER_DATA_DIR`、`$XDG_STATE_HOME/lamplighter`（Magpie 的 Docker 镜像中为 `/config/state/lamplighter`，升级后保留）、Windows 的 `%LOCALAPPDATA%\lamplighter`、`~/.local/state/lamplighter`（`config.DataDir`）。Windows 上 `LAMPLIGHTER_DATA_DIR` 或 `XDG_STATE_HOME` 是 `D:`、`D:state` 这类只有盘符、没有根目录的路径时，程序报错退出：这类路径相对于该盘的当前目录，每个进程各有一个，插件外壳可能在另一个目录中找 `api-token`（外壳的 `dataDir` 拒绝同样的路径，见“插件外壳”）。目录中有：

- `config.json`：配置，权限 600。文件不存在时使用默认值；开头的 UTF-8 BOM 读取时去掉，保存时不写；存在但无法解析时程序退出并报告文件路径，不覆盖它。手工写入、`PATCH /api/config` 会拒绝的设置在启动时照常加载：`timezone` 无效（包括 `Local`）时记一条警告日志，按 `timezone` 为空处理，即使用 `timezone_offset_hours`，没有时使用进程的时区；`admin_key` 与 `mcp_key` 相同时见“HTTP 接口”的“对外监听”。
- `state.json`、`notifications.json`、`history/`、`instance.lock`、`api-token`：见下文“数据”。

启动顺序（`main.go` 的 `run`）：检查 `-listen`，创建数据目录，取得 `instance.lock`，然后读取 `config.json`，生成接口令牌并写入 `api-token`，开内部监听，按配置开对外监听，最后启动后台循环（它读取 `state.json`）。`instance.lock` 是独占文件锁（Unix 上用 `flock`，Windows 上以不共享的方式打开文件），保证同一时间只有一个进程使用数据目录。Magpie 的 `plugin update` 等命令会另起一个插件宿主，它启动的程序使用另一个端口和同一个数据目录；这个程序拿不到锁时每秒重试一次（`lockRetry`），不读取数据目录中的文件，也不监听任何端口，收到 SIGINT 或 SIGTERM 时直接退出。每次重试前和拿到锁后都检查是否已收到退出信号，已收到时释放锁直接退出，不读配置、不写 `api-token`、不绑定端口。拿到锁时前一个进程已经退出，所以从磁盘读到的是它最后写入的配置和状态。等待期间插件宿主调用 tool 连不上内部监听，约 10 秒后报错。

退出顺序（`main.go` 的 `shutdown`）：先调用 `server.Server.Shutdown`（步骤见“HTTP 接口”的“对外监听”中的“关闭”），它返回后不再写 `config.json`；再关闭内部监听，等其中的请求最多 5 秒（`shutdownTimeout`），超时时关闭连接；最后释放锁，`main` 随即返回，进程退出。后台循环 10 秒内没有结束时照样释放锁，它随进程结束；`state.json` 先写临时文件并落盘再改名（`store.StateFile.Save`），不会留下写了一半的文件。

## 插件外壳

npm 包 `magpie-lamplighter` 是 Go 程序在 Magpie 中的外壳，源码在 `npm/`，`package.json` 的 `magpie` 字段声明页面和端口选项。包中带有 linux、darwin、windows 各 amd64 和 arm64 的程序（`dist/bin/<GOOS>-<GOARCH>/lamplighter`，构建方法见[开发](./development.md#构建)）。Magpie 用 `bun add --ignore-scripts` 安装插件，不运行安装脚本，所以程序必须随包发布，不能在安装时下载。

**启动**：插件宿主（Bun）加载 `npm/index.js` 的默认导出 `{id, server}`，并以 `plugins.json` 中插件的 `options` 调用 `server`。宿主把模块导出的每个函数都当作插件函数，只有采用默认导出的写法，`lamplighter.js` 中的辅助函数才不会被当作插件函数加载。`server` 按 `process.platform` 和 `process.arch` 找到程序（缺少执行权限时补上），以 `-listen 127.0.0.1:<端口>` 启动，然后返回 tools；同一个宿主中只启动一次。端口取 `options.port`（1～65535 的整数，或这样的数字字符串），没有时为 8317，与 `main.go` 中 `-listen` 的默认值相同（`npm/test/package.test.mjs` 检查两处一致）。Magpie 的 CLI 进程（如 `magpie plugin update`）会另起一个宿主，并把 `options.port` 换成一个空闲端口，所以端口必须从选项读取。

**环境变量**：程序继承宿主的环境（`childEnv`），另外：

- 宿主的工作目录就是 Magpie 的配置目录（便携模式也是），环境中没有 `MAGPIE_CONFIG_DIR` 时把它设为宿主的工作目录。
- `MAGPIE_ADDR` 原样传递。网关不要求回环地址上的请求带密钥，因此不传密钥。
- Magpie 把宿主环境中的 `HTTPS_PROXY`、`HTTP_PROXY`、`ALL_PROXY`、`NO_PROXY` 改名为 `MAGPIE_` 开头的同名变量（Magpie 源码 `internal/plugin/host.go` 的 `hostEnv`）。这些变量的值是 Magpie 自己的请求所用的代理（`netproxy.Env`：Magpie 中设置的代理，否则是系统代理；设为直连时没有；SOCKS5 代理已桥接为 HTTP 代理）。改名是因为 Bun 只在启动时读一次 `*_PROXY`，之后所有 fetch 都经过它，按服务设置的直连就无法生效；改名后由 `host.js` 为每个 fetch 单独选择代理，并没有禁止插件使用代理的意图。`host.js` 也按同样的方式把代理传给插件启动的程序（`proxied`），所以 `childEnv` 把 `MAGPIE_HTTPS_PROXY`、`MAGPIE_HTTP_PROXY`（缺少时用 `MAGPIE_ALL_PROXY` 代替）和 `MAGPIE_NO_PROXY` 映射回 `HTTPS_PROXY`、`HTTP_PROXY`、`NO_PROXY`；环境中已有同名变量（不区分大小写）且值不为空时保留原值；值为空的同名变量与 Go 读代理变量时一样视为没有设置，先删去再写入映射的值。Windows 上变量名不区分大小写，所以 `MAGPIE_CONFIG_DIR` 和 `MAGPIE_*_PROXY` 也不区分大小写地读取，不会多出一个只差大小写的同名变量。Go 的代理设置不作用于回环地址，所以访问网关时不经过代理；账号自己的代理见“网络出口”。

**生命周期**：`Supervisor` 让程序保持运行。程序自行退出时，先等 1 秒再重新启动；每次快速退出后等待时间加倍，最长 30 秒；程序连续运行 60 秒以上再退出时，等待时间回到 1 秒。快速退出通常是因为端口被占用：Magpie 换下内存占用过高的宿主时，新宿主开始接收调用，旧宿主及其程序要等调用结束才退出。宿主退出时（`process` 的 `exit` 事件），外壳向程序发送 SIGTERM（Windows 上直接结束进程），程序收到后正常关闭。此外，Magpie 停止宿主时会结束整个进程树（Unix 上是宿主所在的会话，Windows 上是作业对象），程序不会残留。程序的标准输入为空，标准输出和标准错误输出交给宿主，Magpie 把宿主的标准错误输出写入日志。

**tools**：`npm/tools.js` 定义的工具与 `internal/mcp` 的 `toolDefinitions` 一一对应，名称、参数和说明相同（`npm/test/tools.test.mjs` 对照 `internal/mcp/server.go` 检查名称、参数和说明全文）。参数以 JSON Schema 声明，Magpie 照原样列出、不做校验，所以 `toolArguments` 按 MCP 服务的规则检查：拒绝工具不接受的参数（`Unknown argument: …`），`limit` 必须是整数，其余参数必须是字符串。`execute` 把参数转成字符串对象（`limit` 写成十进制数字），发到内部监听的 `POST /api/tools/{name}`，在 `X-Lamplighter-Page` 请求头中带上接口令牌。令牌每次调用都从数据目录的 `api-token` 读取（`callTool`）：程序每次启动都生成新令牌，端口上的程序也可能是另一个宿主启动的（如 Magpie 换下宿主时，旧宿主的程序仍在运行），同一端口上先后启动的宿主都从这个文件读到当前程序的令牌。外壳不传 `-data-dir`，数据目录按 `config.DataDir` 的规则从交给程序的环境（`childEnv` 的结果）求出（`dataDir`、`tokenPath`）；`config.DataDir` 拒绝的只有盘符的路径，`dataDir` 同样拒绝，这时外壳不启动程序，tool 调用报告这个原因。返回 `{"result": …}` 时把结果写成 JSON 文本作为工具的回答，返回 `{"error": "…"}` 时抛出该错误，Magpie 将其作为调用失败返回。读不到 `api-token`、内部监听拒绝连接（程序正在启动或重新启动），或内部监听以 403 拒绝令牌（程序重新启动后令牌已更换）时，每 250 毫秒重新读取令牌并重试，最多等 10 秒，仍失败时报告最后一次的原因：令牌文件的路径和读取错误，或内部监听拒绝了哪个文件中的令牌。403 的正文最多读 1 秒（`refusalWait`），超时时放弃这次请求，照常重读令牌重试。端口上可能是另一个会回显请求的程序，所以报告的错误中出现的令牌都替换为 `[API token]`。外壳在 54 秒时放弃请求，内部监听给工具 50 秒，这样调用总在 Magpie 的时限之前以 Lamplighter 自己的错误结束。Magpie 给插件 tool 10 分钟（`ToolTimeout`，按 v0.1.8235 核对），它的 MCP 路由对没有单独设置超时的插件服务最多等 610 秒（`pluginCallWait`）；Magpie 提交 a4932b01 之前的版本只给 55 秒，客户端自己的时限也可能更短，所以外壳不放宽自己的时限。单独提供这些工具的 MCP 地址是 `/mcp/magpie/tools/magpie-lamplighter`，其中的工具名不带前缀（如 `list_quotas`）；Magpie 的汇总入口 `/mcp/magpie/tools` 以插件的短名称加工具名命名它们（如 `magpie-lamplighter_list_quotas`）。两处的命名按 Magpie v0.1.5773 实测。

**页面**：`magpie.page.file` 指向 `npm/page/index.html`，它先加载 Magpie 的 `_magpie/bridge.js`，再由 `open.js` 跳转到 Lamplighter 自己的页面：经 `magpie web` 打开时，桥接脚本提供经 Magpie 反向代理的内部监听地址 `magpie.service`（来自 `magpie.page.service` 的 `{port: 8317, option: "port"}`），页面跳转到这个地址；在 Magpie 桌面窗口中没有这个地址，页面读取插件的 `port` 选项，跳转到 `http://127.0.0.1:<端口>/`。桥接脚本 3 秒内没有响应时使用默认端口。页面的沙箱策略不允许内联脚本，所以脚本放在单独的文件中。`magpie.options` 中的 `{"port": 8317}` 是 Magpie 插件页面“Options”编辑框中显示的示例。

## 与 Magpie 的接口

引擎只通过 `host.Host` 访问 Magpie，测试使用假的实现。`internal/magpie` 按下表实现它，同时实现四个可选接口：`host.IdentityChecker`（`ConfirmIdentity`）、`host.KeptRefresher`（`RefreshKept`）、`host.LimitNoticeReader`（`AgyLimitNotices`）和 `host.AgyRestLifter`（`LiftAgyRest`）。引擎用类型断言使用它们。宿主没有实现 `host.IdentityChecker` 时，引擎无法核对 agy-cli 账号的身份，不为这类账号发送点火请求；没有实现 `host.KeptRefresher` 时改用 `RefreshQuota` 加 `KeptQuotas`；没有实现 `host.LimitNoticeReader` 时状态接口不带限额记录；读取或解除暂停的接口缺失时不执行全局重置点火。

| 方法 | 来源 |
| --- | --- |
| `Accounts` | 网关的 `GET /v1/magpie/accounts`，只取 `kind` 为 `account` 的条目（API key 没有额度窗口）。每个账号的 `pin`（`<服务>/<id>`）是 Lamplighter 中账号的唯一键：`state.json`、`account_weights`、`account_order`、`account_names` 都以它为键，点火时作为 `X-Magpie-Account` 发送。`on` 为假的账号不监控。`User` 原样取 `user`（Magpie 的账号名，Magpie 按它的小写保存每个账号的设置）；`Email` 取 `user` 中的邮箱：Codex 的 Team、Business 等工作区席位和 Claude 的 Team、Enterprise 席位的 `user` 带上工作区（如 `a@b.com · Team`），`Email` 取 `·` 之前的部分，用于显示和打码 |
| `Credential` | Magpie 配置目录（`MAGPIE_CONFIG_DIR`，否则 `$XDG_CONFIG_HOME/magpie`，否则 `~/.config/magpie`）中的文件，见下文“凭证”。只读 Codex 账号；其他账号不读任何文件，返回“不读取 <服务> 账号的凭证”：Claude 和 agy-cli 账号的额度只来自网关（见“额度记录”） |
| `ConfirmIdentity` | 只读本地文件，核对 agy-cli 账号的登录属于这个账号（规则见“凭证”中的 Antigravity），返回登录的指纹；不发请求，不读代理设置，也不刷新 token。任何错误都表示没有核对成功。Codex 和 Claude 账号直接返回空指纹。点火在每个 agy-cli 请求发出前调用它，每次带跟踪的主动查询也调用它读指纹，见“凭证问题” |
| `KeptQuotas` | 网关的 `GET /v1/magpie/quotas?kept=1`：Magpie 记下的最近读数，不向厂商发请求。见下文“额度记录” |
| `RefreshQuota` | 网关的 `POST /v1/magpie/quotas/refresh?provider=<服务>&user=<账号名>`。发送前重新读取账号列表，确认目标仍是启用的订阅账号且有账号名：网关收到没有 `user` 的请求会刷新该服务的所有账号。确认失败或网关不可用时返回 `host.Error`，`Code` 为 `account_not_found`（没有这个 pin、不是订阅账号或没有账号名）、`account_off`（已在 Magpie 中停用）、`gateway_unavailable`（连不上网关、网关返回 5xx 或超时）或 `usage_withheld`（账号所属的服务 Magpie 不读取额度，`providers.UsageWithheld`，即已撤下的 `antigravity`；不发送刷新，见“额度记录”），`Message` 为中文短句；网关返回的 4xx 和格式错误照原样返回。Claude 的刷新会运行 Claude Code 的 `/usage`，所以同一个 Claude 账号 10 分钟（`claudeRefreshGap`）内只刷新一次；agy-cli 账号的刷新让 agy 读取额度，每次都向 Google 发请求，同一个账号 10 分钟（`agyRefreshGap`）内只刷新一次；其他账号 1 分钟（`refreshGap`）内只刷新一次，按上次发出刷新的时间计算，过早时返回包装 `host.ErrRefreshLimited` 的错误（`magpie.ErrRefreshLimited` 即它）；刷新发出之前的确认、读取失败的调用不计入。网关对同一张额度卡 30 秒内只读一次，最多等 30 秒；没有重新读取（30 秒内读过、读取失败或 Magpie 按设置暂不读取）时照样返回缓存的额度卡。所以发送刷新前先用 `kept=1` 记下这个账号的卡的读取时间（`readAt`，没有时取 `asOf`；`kept=1` 与刷新端点返回的卡都来自 Magpie 的 `CachedCards`，时间可以比较），刷新后在返回的卡中按服务和账号名（不区分大小写，不含 `from` 不为空的远程卡）找到这个账号：找不到，卡上有 `readDeferred`、`readError` 或 `error`，没有读取时间，或读取时间没有晚于刷新前时，返回 `Code` 为 `refresh_stale` 的 `host.Error`（`refreshStale`）。`Message` 是中文短句，带 Magpie 给出的原因时只保留一行、最多 120 个字符，邮箱只留用户名末两位（如 `***rk`），32 个字符以上的类 token 字符串替换为省略号（`shortReason`）。刷新前的读取完成后，发送前一刻调用调用方经 `host.WithBeforeSend` 给出的函数（`host.BeforeSend`）；刷新前的读取已完成、调用方的 context 却已结束，或这个函数返回错误时，不发送刷新，返回包装 `host.ErrRefreshUnsent` 的错误，也不计入刷新间隔。刷新间隔从这个函数返回之后、发送前一刻算起。调用方没有给出这个函数时（Codex 账号的刷新），间隔从第二次检查间隔时算起，之后不再检查调用方的 context，随即发送。调用方经 `host.WithStaleAge` 给出时长时（引擎的 Claude 后台刷新，6 小时），刷新前读到的这个账号的卡如果读取时间在这个时长之内、没有读取错误（`readError`、`error`，`readDeferred` 和 `not read yet` 不算，与引擎判断读取失败的规则相同），就不发送，返回同时包装 `host.ErrRefreshNotDue` 和 `host.ErrRefreshUnsent` 的错误，不调用 `host.BeforeSend`，也不计入刷新间隔；手动刷新不给这个时长。引擎在手动刷新、定时查询凭证已过期的 Codex 账号和读数过旧的 Claude 账号时调用，见下文“额度记录” |
| `RefreshKept` | 即 `RefreshQuota`，另外把刷新返回的这个账号的卡按 `KeptQuotas` 的规则转成 `host.KeptQuota` 一起返回（`keptOf`），引擎因此不必再读一次额度记录。刷新端点的卡来自 Magpie 的 `provider.SubscriptionQuota`，窗口可能只给出 `resetSecs`（距重置的秒数），按收到回答的时间换算成重置时间，与 `kept=1` 的换算相同。返回 `refresh_stale` 时也带上能转换的卡。比较的基准是刷新前 `kept=1` 中这张卡的读取时间，与引擎已应用的读数无关。以下情况返回包装 `host.ErrFormat` 的错误，既不算刷新成功，也不算 `refresh_stale`：这个账号的卡无法解码或无法转换（如参与转换的窗口缺少 `used`）；卡比刷新前的读数新，却没有 Lamplighter 认得的窗口（如窗口都是文字行或其他通道的卡），Magpie 读到了新读数，但其中没有可应用的额度。这个账号的卡无法解码，或比刷新前的读数新却无法转换时，`keptAfter` 再读一次 `kept=1`：其中这个账号的卡同样比刷新前的读数新并且能转换时，返回这张卡，算刷新成功，否则返回上述错误。所以没有错误时返回的总是比刷新前的读数新的卡。`kept=1` 和刷新的回答都逐张解码（`decodeCards`）：别的账号的卡解码失败时只跳过这张并写 warn 日志；Magpie 不读取额度的服务（`providers.UsageWithheld`）的卡在解码之前就跳过（`withheldCard` 只读卡的 `provider`），格式不对也不写日志。转换错误中的窗口名只写 Lamplighter 认得的名称，其他写成 `a window`（`windowName`）：窗口名来自 Magpie 的卡，可以是任何文字 |
| `AgyLimitNotices` | Magpie 配置目录中的 `limit-notices.json`，只读本地文件，不发请求。返回 agy-cli 账号仍有效的额度耗尽记录，见“额度记录”的“限额记录” |
| `LiftAgyRest` | 只读 `limit-notices.json` 和 `rests.json`，向回环网关核对账号及单模型暂停（`GET /v1/magpie/accounts`、`GET /v1/magpie/told`），确认后请求 `POST /v1/magpie/unrest`。见[全局重置点火](#全局重置点火) |
| `Models` | 网关的 `GET /v1/models` |
| `OpenModelStream` / `ReadModelStream` / `CloseModelStream` | 向网关发送点火请求（`openai-response` 为 `POST /v1/responses`，`claude` 为 `POST /v1/messages`，`openai` 为 `POST /v1/chat/completions`），带 `X-Magpie-Account`。`OpenModelStream` 的 context 只在响应头到达前取消请求；之后请求已到达厂商，只由 `CloseModelStream` 结束，调用方负责关闭每个打开的流。非 2xx 的错误正文在 10 秒内读完（`errorBodyWait`），不受 context 取消影响，状态码照常返回 |
| `Log` | 标准错误输出，由插件宿主转交 Magpie 的日志 |

Magpie 的文件和响应格式没有公开承诺。格式与预期不符时，实现返回包装 `host.ErrFormat` 的错误，不猜测字段。以下格式按 Magpie aceb854f 核对，agy-cli 的额度卡按 Magpie 8e0b490 的源码和实际返回的数据核对；agy-cli 账号的登录文件按 agy-cli 插件 0.1.151 和 0.1.262 核对，见“凭证”中的“agy-cli 账号的登录文件”；限额和暂停记录及对应网关接口按 Magpie v0.1.8230 的 `internal/gateway/limit_notice.go`、`rest_store.go`、`told_owner.go`、`routing.go` 和 `unrest_owner.go` 核对。

### 网关请求

`internal/magpie` 直接连接 `MAGPIE_ADDR`（`0.0.0.0:<端口>` 和 `:<端口>` 改为 `127.0.0.1:<端口>`，与插件宿主相同），不经过环境变量中的代理。网关对来自本机回环地址的请求不要求密钥；带有转发头（`X-Forwarded-For`、`Forwarded`、`X-Real-IP`、`Cf-Connecting-IP` 等）或浏览器特征（`Origin`、`Sec-Fetch-*`、以 `Mozilla/` 开头的 User-Agent）的请求按其他机器的请求处理，需要网关密钥（Magpie 的 `internal/gateway/lan.go`），因此请求中不带这些头。`MAGPIE_ADDR` 设为局域网地址时，请求不算来自本机，网关会拒绝，Lamplighter 不处理这种情况。

所有网关请求共用 `internal/magpie/client.go` 中的 HTTP 客户端（`gatewayClient`：不用代理，连接超时 10 秒，没有总超时，不跟随重定向）和辅助函数：`gatewayURL` 拼出地址，`newGatewayRequest` 加上 User-Agent `magpie-lamplighter`，`gatewayJSON`（无请求体）或 `gatewaySend`（可带 JSON 请求体）发送请求并解析 JSON 响应。请求没有得到回答（连不上网关、超时或被取消）时得到 `Code` 为 `gateway_unreachable` 的 `host.Error`（用 `errors.As` 取出），读取回答失败时得到普通错误；点火请求在收到响应头之前失败时同样处理。这些错误的文字只有请求方法、不带查询参数的路径和原因（如 `request canceled`、`request timed out`、`connection refused`，`failedRequest`），不带 URL：刷新请求的查询参数 `user` 是账号邮箱，`*url.Error` 的文字却带完整 URL。被 context 结束的请求仍包装 `context.Canceled` 或 `context.DeadlineExceeded`，可以用 `errors.Is` 判断。context 带自定义原因结束时（`context.WithDeadlineCause`，如手动刷新的截止时间），`net/http` 返回的错误只包装这个原因，所以 `failureOf` 按请求的 context 判断是超时还是取消；`RefreshKept` 在发送刷新前发现调用方已结束时，错误的文字是这个原因，同时包装原因和 context 自己的错误（`ended`）。`gatewayClient` 的 `CheckRedirect` 返回 `http.ErrUseLastResponse`：3xx 的回答原样交给调用方，按非 2xx 处理，不连接它指向的地址，也不会被当成额度或刷新的回答。测试可以用 `WatchGatewayDials` 接管它的所有新连接。网关返回非 2xx 时 `gatewayError` 给出 `host.Error`：`Code` 为 `gateway_http_error`，`Method` 为请求方法和路径，`Message` 为响应正文的前 4096 字节（正文更长时退到 UTF-8 字符的开头截断，正文中的非法字节原样保留），即客户端格式的错误对象：`/v1/messages` 为 `{"type":"error","error":{"type","message"}}`，其余为 `{"error":{"message","type","code","param"}}`（Magpie `writeErrorAs`）。`failure.Diagnose` 和 `ignite.Classify` 从中读取状态码和错误代码。

后台循环传入的 context 只在插件停止时取消，网关接受连接后不发响应头或正文发到一半停住时，没有期限的调用会一直挡住后台循环。所以 `Accounts`、`KeptQuotas` 和 `Models` 在入口设置整次调用的期限，覆盖响应头、正文和调用中附带的账号列表查询：`Accounts`（`accountsTimeout`）、`KeptQuotas`（`keptTimeout`）和 `Models`（`listTimeout`）为 20 秒。`RefreshQuota` 分两段计时：刷新前的账号列表和 `kept=1` 读取共 8 秒（`refreshLookTimeout`），刷新请求本身 32 秒（`refreshTimeout`），前面的读取慢不会挤占刷新的时间。32 秒要容纳网关为一张额度卡等待的 30 秒（Claude 的卡运行 Claude Code 的 `/usage`），两段合计 40 秒。两段都随调用方的 context 结束；调用方自己的期限或取消造成的错误照原样返回，不写成 `gateway_unavailable`。手动刷新怎样分配时间见“额度记录”的“刷新”。点火流的时限见“流式执行与取消”。

`magpie.Host` 自己保存运行中的状态：每个账号上次调用 `RefreshQuota` 的时间和打开的模型流，都是 `Host` 的字段，不同的 `Host` 互不影响。

### 凭证

Magpie 用 pin 中的 id 指认账号：Codex 账号是 `logins.json` 中该条目的 `id`，没有 `id` 时是 `"magpie login\n<agent>\n<小写账号名>"` 的 SHA-256 前 8 字节；插件账号的 id 总是用插件服务名（如 `agy-cli`）和账号名这样算出（`nameID`），与条目自己的 `id` 无关（Magpie 的 `LoginID` 按 `agent` 为服务名查找，插件条目的 `agent` 是 `plugin:<服务名>`）。

读取凭证时区分三种情况：可选的文件不存在时跳过；已知的没有可用凭证的状态返回普通错误或 `Expired`；其他格式返回包装 `host.ErrFormat` 的错误。`logins.json` 为 `null` 时按没有账号处理（Magpie 写空列表时可能写出 `null`），列表中不是对象的条目属于格式错误。

| 服务 | 凭证来源 |
| --- | --- |
| Codex（`codex`） | `logins.json` 中 `agent` 为 `codex` 的条目的 `auth`，即 Codex 的 `auth.json`：`tokens.access_token`、`refresh_token`、`account_id`（没有时取 `id_token` 中的 `chatgpt_account_id`）。access token 的 JWT `exp` 已过时设 `Expired`。只有 refresh token 时（Magpie 从 refresh token 导入的登录）返回 `Expired`；`tokens` 缺失或两个 token 都没有时属于格式错误 |
| Antigravity（`agy-cli`） | 只用于核对身份（`ConfirmIdentity`，代码在 `internal/magpie/agy.go`），`Credential` 不返回它。读取 agy 的登录文件，确认网关为这个账号运行的 agy 登录的是这个 Google 账号，见下文“agy-cli 账号的登录文件” |

Claude 账号没有凭证：`Credential` 不读取它的任何文件，直接返回错误，额度和套餐只来自额度记录和 Magpie 的刷新（见“额度记录”的“Claude 的读取”）。

Codex 的 token 刷新时会更换 refresh token，Lamplighter 只读取、绝不刷新，否则会让 Magpie 或 Codex CLI 掉线。

Lamplighter 不向 Anthropic 发任何请求：Claude 的额度和套餐只经网关从 Magpie 读取，点火请求经网关由 Magpie 的 Claude Code 发出。`no_anthropic_test.go` 守住这一点：发布的源码（不含测试）和文档中不得出现 Anthropic 的主机名、OAuth 接口和请求头、Claude Code 的 User-Agent 和 Claude 凭证的文件名（`anthropicWords`）。

Lamplighter 不向 Google 发任何请求：Antigravity 的额度只经网关从 Magpie 的额度记录和刷新读取，套餐只从 Magpie 的账号列表读取，点火请求经网关由 agy-cli 插件发出。agy 的登录文件只在 `internal/magpie/agy.go` 中读取，其中的 token 只用来算指纹（refresh token，没有时用 access token），不交给任何发请求的代码，也不写进日志、事件和接口。以下检查守住这一点：`no_google_test.go` 要求非测试源码中不出现 `testdata/google-words.txt` 列出的 Google 主机名、接口名和 OAuth 客户端，agy 登录相关的文件名只出现在 `agy.go` 中；`internal/engine/agy_egress_test.go` 的 `TestAgyAccountReachesOnlyMagpie` 用真实的 `magpie.Host` 和引擎的 `egress`，把 `http.DefaultTransport` 换成只允许连接假 Magpie 网关的实现，跑一遍身份核对、定时查询（含读指纹）、读取额度记录、手动刷新和点火，确认没有发往别处的连接，并且只有手动刷新这个账号时请 Magpie 读取了一次。网关客户端（`gatewayClient`）有自己的 transport，测试经 `magpie.WatchGatewayDials` 接管它的连接，同样只允许连接假网关，并确认它确实连接过；`internal/magpie` 的 `TestGatewayClientFollowsNoRedirect` 确认网关对账号列表、额度记录、刷新和点火请求返回 302 或 307 指向别的地址时，请求以这个状态码出错，那个地址没有被连接；`scripts/check-dist.mjs` 在打包前检查六个平台的程序中没有这些名字。

`Fingerprint` 是 refresh token 的 SHA-256 前 8 字节，没有 refresh token 时用 access token，见“凭证问题”。`ProxyURL` 的取法见“网络出口”。

#### agy-cli 账号的登录文件

规则按 agy-cli 插件（`@magpie-community/opencode-agy-cli-auth`）核对：条目格式按 0.1.151，状态目录和登录文件按 0.1.262（magpie-community/plugins 的提交 972fa51b）。以下“插件”指这个插件，函数名出自它的 `account.mjs`、`signin.mjs`、`index.mjs` 和 `gateway-free.mjs`。

**条目。** 插件的账号在 `logins.json` 中 `agent` 为 `plugin:agy-cli`，条目的 `home` 是该账号在 `plugin-auth.json` 中的键（如 `agy-cli`、`agy-cli#k3x9a2`）。键下的条目由 Magpie 的 `host.js` 按插件 `signedInAs` 的结果保存，只接受两种：

- `{"type": "api", "key": "agy:<home>", "metadata": {"agyHome": "<home>", "email"}}` 是有自己目录的账号，agy 的登录文件在插件状态目录下的 `accounts/<home>` 中。
- `{"type": "api", "key": "agy", "metadata": {"email"}}` 是 agy 自己登录的账号，见下文“agy 自己的账号”。

其他条目（`type` 不是 `api`、缺少 `agyHome` 但 `key` 不是 `agy`、`agyHome` 与 `key` 不符、`logins.json` 条目没有 `home`）都属于格式错误，不读 agy 自己的登录文件：那份文件存放的是 agy 当前登录的账号。

**状态目录。** 状态目录名为 `agy-bridge`，所在的目录由插件和 Lamplighter 各自确定：插件用 `XDG_STATE_HOME`，没有设置时用 `~/.local/state`（`accountsDir`），设置为相对路径时原样使用；Lamplighter 只接受绝对路径的 `XDG_STATE_HOME`，没有设置或不是绝对路径时都用 `~/.local/state`，因为相对路径取决于插件进程的工作目录，Lamplighter 无从得知；所以 `XDG_STATE_HOME` 是相对路径时两者找的位置不同，Lamplighter 可能找不到登录文件。插件 0.1.258 之前目录名为 `magpie-agy-bridge`，插件进程第一次用到状态目录时把旧目录改名为新目录，改名失败（如 Windows 上旧版插件留下的 agy 仍占用其中的文件）时继续用旧目录。Lamplighter 和插件的 `stateDir` 一样按目录选择（`agyStateFolder`）：`agy-bridge` 存在时只读它；不存在时读 `magpie-agy-bridge`；两个都不存在时按 `agy-bridge` 查找，结果是找不到登录文件。两个目录都在时不读旧目录，因为插件只用新目录，旧目录中可能留有过期的登录。判断目录是否存在时遇到其他错误，直接返回错误。

**登录文件。** agy 在一个目录（账号自己的目录，或用户主目录）的 `.gemini/antigravity-cli/` 下有两个登录文件：`antigravity-oauth-token`，以及 agy 1.5.30 起 unified 登录用的 `antigravity-oauth-token-unified`。Lamplighter 和插件的 `tokenFiles`、`readTokenText` 一样选文件（`agyTokenFiles`、`readAgyToken`）：

- 空的标志文件 `antigravity-oauth-token-unified-session` 存在时先读 `-unified`，不存在时先读 `antigravity-oauth-token`。
- 先读的文件不存在时才读另一个。所以有标志但没有 `-unified` 文件时读 `antigravity-oauth-token`，这是插件的行为；插件按 agy 的 `slottedTokenStorage` 实现，Lamplighter 无法另行核实 agy 本身。插件写 unified 登录时先写 `-unified` 再建标志，另一个文件保持不动（`writeTokenText`），所以正常情况下有标志时 `-unified` 文件存在，`antigravity-oauth-token` 可能是过期的旧登录。
- 两个都不存在时返回“找不到 agy 的凭证文件”，包装 `fs.ErrNotExist`。
- 判断标志时遇到不存在以外的错误、先读的文件存在但读取失败或格式不对时，直接报错，不改读另一个文件。

文件的内容是 `{"token": {"access_token", "token_type", "refresh_token", "expiry", "expires_in"}, "auth_method", "id_token_email"}`，unified 登录还带 `"unified": true`；也可能带 go-keyring 的 `go-keyring-base64:` 或 `go-keyring-encoded:` 前缀。`expiry` 必须是 RFC 3339 时间，缺失或无法解析时属于格式错误，错误中不带字段的值。两个 token 都为空时表示 agy 没有登录这个账号。

**邮箱核对。** `id_token_email` 是 agy 登录的 Google 账号（插件 `emailOf` 读的也是它），与条目的 `metadata.email`（没有时取 `logins.json` 中是邮箱的账号名）不区分大小写比较，不一致时返回 `errAgyOtherAccount`，错误中的邮箱只留用户名末两位。有自己目录的账号，目录中只有该账号的登录，只在两边邮箱都有且不一致时拒绝。

**agy 自己的账号。** 这个账号的登录是 agy 当前登录的那一份，可能已换成其他 Google 账号，所以 Lamplighter 只在能读到它、并且它写的是这个账号的邮箱时确认：

- macOS 和 Windows 上它在系统钥匙串中，Lamplighter 不读钥匙串（读取可能弹出授权框），返回 `errAgyKeyring`。
- Linux（如 Magpie 的 Docker 镜像）上它在 `~/.gemini` 中，按上文“登录文件”读取。agy 改登了其他账号时返回 `errAgyOtherAccount`；任一边缺少邮箱时返回 `errAgyUnproven`。读这个文件不经过插件状态目录，状态目录出错不影响它。
- 插件在 Antigravity app 的网关开启时让 agy 改用状态目录下的 `agy-own`（`gatewayFreeDir`）。这个目录把 `~/.gemini` 的每一项链接过来，只有 `config/config.json` 不同，agy 读的仍是 `~/.gemini` 的登录文件，所以 Lamplighter 只读 `~/.gemini`。`agy-own` 中已有同名的真实目录或文件时，插件保留它、不换成链接（`linkOne`），例如 `~/.gemini/antigravity-cli` 还不存在时 agy 已在 `agy-own` 中运行过；这时 agy 读的是 `agy-own` 里的登录文件，Lamplighter 不处理这种情况。

Lamplighter 不按插件为 agy 自己的账号保留的登录（状态目录的 `accounts/own<...>`，插件的 `keptHome`、`keptFor`）核对。插件按内存中缓存的 agy 登录（`storedSignInNow`）决定用保留的登录还是 agy 当前的登录运行这个账号，Lamplighter 看不到这个缓存：agy 在 Magpie 之外改登其他账号后，插件可能仍按缓存用 agy 当前的登录发出请求，按保留的登录核对就会给另一个账号点火。

`errAgyKeyring`、`errAgyOtherAccount` 和 `errAgyUnproven` 都包装 `host.ErrIdentity`，不属于格式错误：这时无法确认网关会用哪个 Google 账号发送这个账号的请求，引擎不点火，见“凭证问题”。`metadata.email` 只在 Magpie 登录时由插件写入（`signedInAs`），在 agy 中重新登录不会补上；插件的“使用 Google 登录”在 agy 已登录时直接保存 agy 当前的账号，仍是 agy 自己的账号。所以错误提示让用户在 Magpie 中用“添加另一个 Google 账号”重新添加，这样添加的账号有自己的目录。

### 额度记录

`KeptQuotas` 把 `kept=1` 返回的每张 `kind` 为 `subscription` 的额度卡，按服务和账号名（`user`，不区分大小写）对应到 `Accounts` 中启用的账号的 pin，转成 Lamplighter 的额度组和窗口 ID（Codex 与它的 `Fetch` 相同），并带上卡的套餐（`plan`，存进 `KeptQuota.Plan`）。卡上有 `readError` 或 `error` 时，`KeptQuota.Unreadable` 为真，原因存进 `KeptQuota.Reason`（`cardReason`，写法同 `shortReason`），表示 Magpie 最近一次读取失败，卡上的窗口是更早的读数，或 Magpie 按 `elapsed` 自己换成回满的窗口；同时带 `readDeferred` 的 `readError`（读取被推迟）和以 `not read yet` 开头的错误（Magpie 还没有读过）不算读取失败。来自远程 Magpie 的卡（`from` 不为空）、对应不上的卡和关闭的账号的卡不转换。读取时间取 `readAt`，没有时取 `asOf`。没有读取时间或没有 Lamplighter 认得的窗口的卡不输出，标明读取失败的除外：这样的卡输出为没有额度组、没有读取时间的 `KeptQuota`（`keptOf`），表示 Magpie 没有可用的读数，例如从没读过的账号，或 Claude 拒绝了登录、Magpie 不再显示旧读数的账号。有读取时间、没有标明读取失败、却没有 Lamplighter 认得的窗口的 Claude 卡（如只有文字行，或只有不认得的模型的周额度）输出为有读取时间、没有额度组的 `KeptQuota`，表示这次读数中账号没有 Lamplighter 认得的窗口，`RefreshKept` 返回这样的卡也算刷新成功；Codex 的这种卡不输出。`data` 先读成 `[]json.RawMessage`，再逐张解码（`decodeCards`），所以一张卡字段类型不对（例如 `readAt` 不是时间、`used` 是文字）或无法转换时，只有这张卡不输出，其他卡照常返回（Claude 账号的额度和 Codex 的过期凭证都靠它们），停用账号的坏卡也不影响别的卡。错误写一条 warn 日志，按卡所属账号的 pin 记，认不出账号时按服务和打码的账号名，再认不出时按卡在列表中的序号记；同一账号的同一个错误只写一次（`noteCardError`、`noteBadCards`）。

| Magpie 的窗口名 | 额度组 key | 窗口 ID |
| --- | --- | --- |
| Codex 的 `5 hours`、`7 days` | `codex:main` | `five-hour`、`seven-day` |
| Codex 的其他 `<n> hours`、`<n> days` | `codex:main` | `window-<长度>`，如 `window-30d` |
| Claude 的 `5 hours`、`7 days` | `claude:main` | `five-hour`、`seven-day` |
| Claude 的 `7 days · Opus`、`7 days · Sonnet` | `claude:seven-day-opus`、`claude:seven-day-sonnet` | `seven-day-opus`、`seven-day-sonnet` |
| Claude 的 `7 days · Fable` | `claude:seven-day-fable` | `seven-day-fable` |
| agy-cli 的 `Gemini · 5 hours`、`Gemini · 7 days`（`pool` 为 `Gemini`） | `antigravity:gemini-models` | `gemini-5h`、`gemini-weekly` |
| agy-cli 的 `Claude & GPT · 5 hours`、`Claude & GPT · 7 days`（`pool` 为 `Claude & GPT`） | `antigravity:claude-and-gpt-models` | `3p-5h`、`3p-weekly` |

剩余额度为 `100 - used`。文字行（`text`）、无限额度（`unlimited`）、其他通道（`lane`）、钱包余额（`balance`）和其他名称的窗口（如 `Allowance`、`Extra usage`）不输出。Magpie 为还没有开始 5 小时窗口的 Claude 账号补一个没有重置时间、用量为 0 的 `5 hours` 窗口；读数之后窗口已过了重置时间时，Magpie 也这样显示（Magpie `internal/provider/subscription_usage.go` 的 `elapsed`）。Claude 的这种窗口表示额度是满的，按剩余 100、没有重置时间输出（`counted`）；已用过（`used` 大于 0）却没有重置时间的窗口照样输出，没有重置时间，引擎不把它当作没有开始的窗口；没有用量、没有重置时间的窗口也可能是 Magpie 没有读出重置时间，引擎按这个窗口上次读到的重置时间区分（见“点火”的“时间”）；Codex 的额度接口总给出重置时间，这种窗口不输出。参与转换的窗口缺少 `used` 时返回 `host.ErrFormat`。

agy-cli 的卡（Magpie `internal/provider/google.go` 的 `PooledWindows`）每个额度池有一个 5 小时窗口和一个 7 天窗口，窗口名为 `<池> · <n> hours` 或 `<池> · <n> days`，带 `pool` 和 `aside`。文字行、无限额度、其他通道和钱包余额不是读数，`keptAgy` 先跳过它们（`noReading`），不检查它们的 `pool` 和名称；其余窗口按 `pool`（不区分大小写，`AntigravityPoolOf`）归入额度组，窗口名去掉池名之后必须是 5 小时或 7 天，否则返回 `host.ErrFormat`：不认得的池、池名与 `pool` 不一致、其他长度的窗口和重复的窗口都算格式错误，不猜测。剩余额度为 `100 - used`；没有用量、没有重置时间的窗口是 Magpie 显示的还没开始的窗口，按剩余 100、没有重置时间输出。读数之后过了重置的窗口，Magpie 显示为没有用量、没有重置时间，并带 `notReadSince`（过了的那个重置时间，Magpie `internal/provider/subscription_usage.go` 的 `elapsed`）：它按剩余 100、没有重置时间输出，`notReadSince` 存进 `quota.Window.Elapsed`；带 `notReadSince` 却有用量或重置时间的窗口返回 `host.ErrFormat`。卡上没有读取时间、没有窗口，错误是以 `not read yet` 开头的（Magpie `internal/provider/agy_asked.go` 的 `errAgyNotAsked`：Magpie 只在被要求时读取）时，输出为 `NotRead` 的 `KeptQuota`，表示 Magpie 还没读过这个账号；其他错误（如 agy 没有登录这个账号）照常标明读取失败。有窗口却没有读取时间的卡不算没读过：窗口照样按上面的规则检查，格式不对时返回 `host.ErrFormat`；窗口没有问题时，卡上标明读取失败的输出为没有额度组的读取失败，否则同样返回 `host.ErrFormat`。

Magpie 从 v0.1.5042 起不读取已撤下的 `antigravity` 插件账号的额度（`providers.UsageWithheld`）。旧版 Magpie 仍给出的这种卡由 `decodeCards` 在解码之前跳过，不解码、不转换，也不算错误；`keptOf` 只转换 Codex、Claude 和 agy-cli 的卡。`RefreshKept` 先读取账号列表（`/v1/magpie/accounts`），发现账号属于这个服务时返回 `usage_withheld`，不读取额度记录，也不发送刷新。Lamplighter 不加载这种账号（见“服务”），agy-tui 插件的账号也不加载。

被动数据：引擎每 60 秒（`keptInterval`）读一次 `KeptQuotas`，在本轮主动查询之后应用每个账号比上次更新的读数（`pollKept`、`takeKept`、`applyKeptQuota`）；正在后台刷新的 Claude 账号的卡不应用，见下文“后台刷新”的“锁住账号”；读取时间不晚于上次应用的读数时不再应用卡上的窗口（Claude 账号的套餐、读取问题和更早的正常卡按下文“Claude 的读取”处理），Magpie 不读取额度的账号（`Cred.usageWithheld`）的卡跳过。账号不再加载（关闭监控、在 Magpie 中停用或删除）时，引擎忘记它上次应用的读取时间，重新加载后同一张卡照样应用。Magpie 根据它转发的请求更新这些读数，Lamplighter 因此不需要逐请求的响应头。它们也是 Claude 账号唯一的额度来源，见下文“Claude 的读取”。

**过期的凭证**：Codex 账号的 `Credential` 返回 `Expired` 时，引擎不向厂商查询，改用该账号在额度记录中的读数（`keptFallback`）：比已应用的读数新时应用，没有读数时报告错误。

**刷新**：手动刷新（页面的刷新按钮、`POST /api/refresh` 和 MCP 的 `refresh_quotas`，包括只刷新一个账号）时，凭证已过期的 Codex 账号和所有 Claude 账号由引擎先调用 `RefreshQuota` 让 Magpie 重新读取这个账号的额度，再应用刷新返回的这个账号的卡（`refreshKept`，宿主实现 `host.KeptRefresher` 时）；回答中没有这张卡，或刷新失败时，再读一次额度记录，最多等 5 秒（`keptRereadWait`）；`RefreshQuota` 失败时照样应用已有的读数，并在账号的错误中写明刷新失败的原因。宿主实现 `host.KeptRefresher` 时，只有刷新返回了这张卡才算成功：这张卡比刷新前 Magpie 的读数新，再读的额度记录只比引擎已应用的读数新，可能是刷新前就有的读数；刷新返回成功却没有卡时按包装 `host.ErrFormat` 的错误处理。没有实现时，再读的读数比刷新前已应用的新才算成功。`RefreshQuota` 返回 `Code` 为 `refresh_stale` 的 `host.Error`（Magpie 这次没有读到新额度），或（宿主没有实现 `host.KeptRefresher` 时）返回成功但额度记录中的读数不比刷新前已应用的新时，同样应用已有的读数用于显示，但这次刷新算失败，原因为“Magpie 这次没有读到新额度”，`refresh_stale` 的 `Message` 跟在冒号后（最长 120 个字符，`staleRefresh`）。定时查询找到旧读数不算错误。`RefreshQuota` 返回 `Code` 为 `account_off`、`account_not_found` 或 `gateway_unavailable` 的 `host.Error` 时，原因写成固定的短句（“账号在 Magpie 中已关闭”“Magpie 中找不到这个账号”“Magpie 网关不可用”，`refreshReasons`），不带 Magpie 的原文。只刷新一个账号时，`engine.manualPoll` 把这个账号的错误交回调用方：`POST /api/refresh` 返回 `ok: false` 和错误文字；MCP 的 `refresh_quotas` 返回 `ok: false` 和 `error`，只在错误是 `refreshFailure`（上述三种原因、没有读到新额度、冷却中，以及账号已不在凭证列表中）时写明原因：没有读到新额度时 `error` 就是上面的原因，冷却中时给出账号冷却原因并附 `cooldown: "account"`（引擎持久限频触发时同时给 `retry_after_seconds` 和 `retry_at`），其余在原因前加“Magpie 刷新额度失败：”；其他错误的文字可能带上游响应或账号名，只提示查看 `list_quotas`。账号在刷新时已不在凭证列表中（在 Magpie 中关闭、删除，或服务未开启监控）时返回 `errRefreshAccountGone`。刷新全部账号时只报告凭证列表读取失败，各账号的错误在状态中。经 Magpie 调用的 tool 最多等 50 秒（内部监听的工具路由的时限，见“插件外壳”），所以手动刷新按整次调用分配时间：从 `manualPoll` 开始计时，读取账号列表也算在内，最长 48 秒（`manualRefreshBudget`）；发来命令的请求有期限时（`command.deadline`，如工具路由的 50 秒），最晚在它之前 1 秒（`replyMargin`）结束（`manualRefreshEnd`）。整轮手动刷新（读取账号列表、主动查询、`RefreshQuota` 和再读额度记录）共用一个在结束时间到期的 context，所以刷新全部账号时，无论有多少账号等待 Magpie，都在结束时间之前结束：到期时还没有查询的账号本轮不再查询，错误为“超过手动刷新的时限，未完成”（`errManualTimeUp`），本轮的凭证通知也留给下一轮发送；Magpie 不读取额度的账号没有可刷新的额度，这一轮不请 Magpie 读取的 Antigravity 账号也只读额度记录，到期时同样跳过，但不写这个错误。所有 `RefreshQuota` 共用从它派生的 context，在结束时间之前 5 秒（`keptRereadWait`）到期，留给之后再读一次额度记录。每轮查询（定时查询、重置前后的查询和手动刷新）按 Magpie 账号列表的顺序查询账号（`pollWith`）。手动刷新的 Claude 账号例外：它的刷新可能要等 Claude Code 的 `/usage`，所以等其他账号都查完之后才刷新，不会用掉 Codex 的查询和续期的时间。这一轮先查了其他账号时，待发送的凭证通知（`flushCredentialNotices`）也在 Claude 刷新之前发，不会因到期而留到下一轮；只刷新一个 Claude 账号，或只有 Claude 账号时，先刷新再发凭证通知，通知不占用刷新的时间。一次 `RefreshQuota` 最多用 40 秒（见“网关请求”）。刷新因这些期限失败时，原因同样为“超过手动刷新的时限，未完成”；插件停止造成的取消不写这个原因。定时查询和重置前后的查询遇到刷新后会续期的过期凭证（`host.Credential.RenewedByRefresh`：Codex 的登录）时调用 `RefreshQuota`，每个账号每 30 分钟最多一次（`scheduledRenewGap`），失败的调用也计入；每轮最多刷新一个账号（`renewDue`），一次刷新最多 45 秒（`scheduledRenewTimeout`，覆盖 `RefreshQuota` 自身的 40 秒），以限制一轮占用后台循环的时间。其余时候只读额度记录。Magpie 不为空闲的账号读取额度，不刷新时这些账号的读数不会更新，图表会缺一段数据。刷新失败时照样应用已有的读数，错误写进账号的状态和日志。Codex 和 Claude 点火后的确认查询不刷新；Antigravity 账号只在页面上或经 MCP 的 `refresh_quotas` 单独刷新它时才请 Magpie 读取，见下文“Antigravity 的读取”。页面保存账号备注后用 `view: true` 调用 `POST /api/refresh`（`Engine.RefreshView`，`queryView`），只为更新显示：Claude 账号只读额度记录，不请 Magpie 刷新，也不占用 10 分钟的手动刷新间隔；其他账号与普通手动刷新相同，凭证已过期的 Codex 账号照样请 Magpie 刷新。

**Claude 的读取**：Claude 账号（服务定义的 `Kept` 为真，`Cred.keptOnly`）的额度只来自 Magpie，Lamplighter 不读它的凭证，也不向厂商发请求（`queryKept`）：

- 定时查询、重置前后的查询和点火确认都只读 `KeptQuotas`，应用这个账号比已应用的新的读数（`applyKeptCard`、`takeKept`），这个账号正在后台刷新时除外（见下文“后台刷新”的“锁住账号”）。读到额度记录就算查询成功（`noteCredentialOK`）；额度记录中没有这个账号时，错误为“Magpie 没有这个账号的额度记录”。
- **读取问题**：卡上标明 Magpie 上次读取失败（`KeptQuota.Unreadable`，见上文）时，查询的错误为“Magpie 上次读取这个账号的额度失败：原因”。这张卡上的窗口不是读数：可能是更早的读数，也可能是 Magpie 按 `elapsed` 自己换成回满的窗口，所以不应用（`applyKeptQuota`），不写历史，不进合计，不处理提醒，也不用于点火和点火确认，Lamplighter 刚重启、还没有这个账号的窗口时也一样。账号保留上一次可用读数的窗口，也不记下这张卡的读取时间。Magpie 只给出错误、没有窗口的卡时，账号的窗口全部移除（`pruneKeptWindows`），旧读数不当作当前值保留；要求重新登录的卡（见下文“需要重新登录”）即使还带着更早的窗口，也同样移除，这些窗口不进合计和预测。一张卡算不算读不到、是否要求重新登录、是否移除窗口，都由 `unreadOf` 一处决定，运行中和重启后规则相同；页面上这个账号立即只显示这张卡的错误，原来显示的其他错误（如手动刷新的“这个账号刚刷新过，请稍后再试”）也换掉，引擎也忘记上次应用的读取时间（`takeKept`），Magpie 之后再给出同一份可用读数时照样应用。
  - **更早的正常卡**：`keptGood` 按账号记下最新正常卡的读取时间，Claude 还保存转换后的卡片内容。读不到的卡不清除这份记录；Magpie 明确表示还没读过该账号或引擎卸载该账号时才清除。`takeKept` 不应用读取时间更早的正常卡，不更新套餐，不解除读取问题（`keptTrouble`）、登录失效或自动点火暂停。查询优先报告已有的读取问题，否则提示“Magpie 给出的额度记录早于已显示的读数，没有应用”（`errOlderKeptCard`）。手动和后台刷新收到更早的卡时都不算刷新成功。系统时钟回拨时无法区分旧卡和回拨后的新读数，仍按卡上的读取时间判断。
  - **Claude 同一读数的两个时间戳**：[Magpie 的两条读取路径](https://github.com/yetone/magpie/issues/12090)可能给同一份响应头标上略有差异的时间。若 Claude 正常卡比最新正常卡早不超过 1 毫秒，且除 `ReadAt` 外的全部内容相同，`repeatedClaudeCard` 将它识别为重复读数。窗口到期后，Magpie 也可能用回满的窗口显示同一份读数。此时用 `renewElapsed` 的规则换算快照再比较：窗口的剩余必须为 100、没有下次重置时间，且 `notReadSince`（`Window.Elapsed`）必须与快照中已过的重置时间完全一致。其余内容仍须相同。重复读数不会改写快照，查询和被动读取只消除 `errOlderKeptCard` 提示，其余处理与更早的正常卡相同。
  - **时间相同或更晚的正常卡**：即使是每分钟的被动读取，也会清除单独的 `errOlderKeptCard` 提示。Magpie 先没有这个账号的卡、之后又给出同一张卡时，读取问题结束，自动点火恢复；只带错误的卡之后再给出同一份读数时窗口恢复。
  - **保留额度组**：账号还在 Magpie 的账号列表中时，它的额度组不随窗口移除，标为读不到（`GroupView.unread`），组的 key、名称、`source_label`、服务和 `auth_index` 都不变，历史、事件、点火表和 MCP 仍按这个组显示（`keepUnreadGroups`）。运行中已有的额度组全部保留，只去掉窗口。Lamplighter 在读不到期间启动、内存中还没有这个账号的额度组时，不论卡上有没有更早的读数，都按服务的 `Provider.KeptGroups` 建，不看卡上有哪些额度组：第一项（Claude 的 `claude:main`）总是建，其他额度组（`claude:seven-day-opus`、`claude:seven-day-sonnet`、Fable）只在 `state.json` 的 `groups` 中有这个账号的这个组时才建，名称取服务的定义；`KeptGroups` 之外的额度组不建。读不到的额度组没有窗口，不进合计，不处理提醒；主额度组（有 5 小时窗口的那个）仍是点火目标，自动点火等待（`held` 为 `unread`），可以手动点火。Magpie 再给出可用读数时清掉读不到的标记，读数中没有的读不到的额度组随之删除。状态接口的额度组带 `unread: true`，账号带 `unread`（`unreadable` 或 `sign_in`）和 Magpie 给的原因 `unread_reason`，点火目标带同样的 `unread` 和 `unread_reason`。页面的历史接口为读不到的额度组在历史中有过的每个窗口都给出系列，所选范围内没有样本时也给：范围前一天内（`historyLead`）的最后一个样本作为唯一的点，再早时没有点（`historyContext`），页面因此保留这个账号的行和它所在的合计行。Opus、Sonnet、Fable 窗口的 ID 说明不了周期，额度组没有窗口时由 `providers.WindowKind` 和 `providers.WindowLabel` 按 ID 认出 7 天和名称，所以 7 天图表和 `get_quota_history` 的 `window=7d` 照样返回它们，Opus、Sonnet 也不会混进主额度组的 7 天行。
  - **需要重新登录**：卡上的错误是 Magpie 要求在 Magpie 中重新登录这个账号的说法时（`magpie.SignInRequired`，对照 Magpie 的 `provider/claude_auth.go` 和 `claude_dirs.go`：如“could not authenticate this account; sign in again in magpie”“is no longer signed in; sign in again in magpie”“Not logged in”），`KeptQuota.SignInRequired` 为真，引擎按凭证失效处理（`noteSignInRequired`，原因 `auth`，来源 `query`，不等查询发现的 3 次和 30 分钟），见“点火”的“凭证问题”；Magpie 之后读到这个账号就恢复。说法按子串、不分大小写比较，Magpie 改了措辞就会漏判，这时只算读不到。`/usage` 暂时不可用这类错误不算凭证失效。凭证失效只在被跟踪的读取中记录。手动点火的确认读取（`takeKept` 的 `track` 为假）只用来判断这次手动点火是否成功：读到标明读取失败或要求重新登录的卡、没有卡时，什么都不改，不记读取问题（`keptTrouble`）、不标读不到、不移除窗口、不改账号的错误、不记凭证失效、不发通知，也不暂停自动点火，留给之后的读取；读到正常的新读数时与被跟踪的读取一样完整应用，包括 `noteKeptReading`（新读数让自动点火再试，见“凭证问题”），所以这份读数之后被去重时状态也一致。被动读取（`pollKept`）读到这个账号没有标明读取失败的卡时，与查询一样结束凭证问题（`noteKeptCardOK`），发恢复事件和通知，之后再失效时算新的问题。账号有读取问题（`keptTrouble`：卡标明读取失败，或额度记录中没有这个账号的卡）时，问题立即写进账号的错误（`setKeptTrouble`），页面不必等下一轮查询；账号已经显示其他错误时保留那条，只有错误的卡除外（见上一句）；问题结束时清掉同一条错误；窗口不按回满处理，不处理提醒，不自动点火，点火也不算确认（见“点火”的“时间”和“确认”），直到 Magpie 给出可用的读数。
- **后台刷新**：定时查询和重置前后的查询只读额度记录。主循环在每一轮的查询之后，请 Magpie 刷新一个读数已有 6 小时（`keptRefreshAge`）没有更新、或 Magpie 没有它的读数的 Claude 账号（`startKeptRefresh`，代码在 `internal/engine/kept_refresh.go`）。
  - **执行**：刷新可能要等 Claude Code 的 `/usage`，所以向 Magpie 发出刷新、等它回答的这一个请求在独立的 goroutine 中进行（`keptJob`、`sendKeptRefresh`），同一时间最多一个。goroutine 不读额度记录，不应用卡，也不改动引擎的状态，其余的事都由主循环做：开始前读一次额度记录并应用（最多 5 秒，`keptRereadWait`）、选账号；刷新返回后应用这个账号的一张卡（见“锁住账号”），记录尝试和发送的时间，保存 `state.json`，写账号的错误（`finishKeptJob`）。刷新的结果经 channel 交给主循环，与管理操作和被动数据一样在主循环的 `select` 中处理。刷新等待 Magpie 回答期间，主循环照常做定时查询、重置前后的查询、点火、重置信号的读取和管理操作，这些工作不因后台刷新取消。开始前的读取、刷新回答中没有卡时的再读（最多 5 秒），以及应用卡时发出的通知（如套餐变化、额度提醒），仍在主循环中同步进行，这期间其他工作要等它们完成。goroutine 给宿主的 context 最多 75 秒（`keptJobTimeout`）：刷新本身 45 秒（`scheduledRenewTimeout`），加上发送前等主循环保存的 30 秒。goroutine 随这个请求结束。
  - **锁住账号**：Magpie 的卡上没有可靠的版本号，主循环分不清刷新期间读到的卡和刷新回答的卡哪张更新，所以从开始后台刷新（选定账号）到主循环处理完它的结果，这个账号被锁住（`keptLocked`）：其他读取（定时的 `pollKept`，以及定时查询、重置前后的查询、点火确认和只更新显示的手动刷新中的 `queryKept`）都不应用这个账号的卡，卡上的套餐、读取问题和缺卡都不记录；其他账号照常。锁住期间查询这个账号的错误是它现有的读取问题（`keptTrouble`），没有时算查询成功，与锁住前最后应用的卡一致；重置时间已过的窗口照常按回满处理（`renewElapsed`），提醒照常按现有的窗口处理（`keptAlerts`）。刷新返回后，主循环只应用一张卡（`settleRefresh`）：刷新回答中有这个账号的卡时只应用它，不再读额度记录；没有时（宿主没有实现 `host.KeptRefresher`，或刷新失败、回答中没有卡）再读一次额度记录（最多 5 秒），应用其中这个账号的卡。所以回答的是只有错误的卡（“已退出登录”等）时，即使锁住期间 Magpie 已显示账号恢复，这张卡照样移除窗口、写入读取问题。刷新回答的卡如果是更早的正常卡（见“Claude 的读取”的“更早的正常卡”），什么都不改，这次刷新算没有带来新读数，账号有读取问题时错误中也带上它。解锁之后的下一次读取按原有规则应用（`takeKept`），与手动刷新之后的下一次读取相同：读数比已应用的新才应用窗口，套餐和读取问题照样记录；上面的例子中，下一次读取就显示账号已恢复。点火确认在两次读取之间的等待中（`waitWithUsage`）也处理后台刷新的结果，后台刷新一返回就解锁，之后的确认读取照常应用新卡。
  - **发送前保存**：宿主在发出刷新前一刻调用 `host.BeforeSend` 时，goroutine 请主循环把这次刷新记为已尝试、已发送并保存 `state.json`（`askSave`、`answerKeptAsk`），收到主循环的答复后才发送；保存失败时不发送。写入 `state.json` 的发送时间与手动刷新的规则相同，是开始保存的时刻加 30 秒（`keptSaveLimit`，见下文的 `markKeptSent`）。与手动刷新不同，内存中的记录在刷新返回之前一直是这个预写的时间：goroutine 收到答复之后才发送，主循环在这期间的保存不能写入更早的时间。刷新返回后，主循环把发送时间改为返回的时刻，返回的时刻晚于预写的时间时保留预写的时间，两者都不早于实际发送，所以后台刷新之后这个账号的 10 分钟间隔最多长约 30 秒。答复中带着预写的时间，goroutine 收到答复时已经过了这个时间就不发送（`errKeptSendLate`），所以实际发送不会晚于它。主循环答复前，账号已不在监控中时也不发送（`keptOnlyMonitored`）：是否监控 Claude 按引擎收到的最新配置（`Configure`）判断，关闭监控后不必等下一轮 `loadCreds` 重新载入账号。保存期间可能收到关闭监控的配置，所以主循环在保存完成、答复之前再查一次，这时已关闭就恢复原来的尝试时间和发送时间并保存（与保存之后发现没有发出时相同），不发送；账号在 Magpie 中停用或删除后，`loadCreds` 不再载入它，宿主发送前读取账号列表时也会拒绝。选账号时（`keptRefreshPick`）同样跳过不再监控的服务的账号。主循环空闲时、点火确认的等待中（`waitWithUsage`）和手动刷新等这个后台刷新时都会答复。goroutine 最多等 30 秒（`keptAskWait`），主循环在忙其他工作（如手动刷新另一个 Claude 账号）没有及时答复时不发送，原因为后台循环繁忙（`errKeptLoopBusy`）；插件停止时也不再等待。
  - **名额**：只有定时查询或重置前后的查询读到了 Claude 账号的额度记录之后才刷新（`keptRefreshWanted`，读取额度记录失败时不设；后台刷新进行期间读到时保留，留给这次刷新结束之后的一轮）。从一次定时查询到下一次定时查询，包括其间的重置前后查询，最多刷新一个 Claude 账号（`keptRoundRefreshed`），与 Codex 过期凭证每轮一次的续期（`roundRenewed`）分开计算；在下一次定时查询开始之后才结束的刷新用掉下一轮的名额。开始刷新之前，主循环再读一次额度记录，应用监控中的 Claude 账号的卡（`takeKeptOnly`），然后才分配名额：给按最新的卡仍然到期的账号中上次后台尝试最早的一个（同样早时给 pin 较小的，`keptRefreshPick`），与这一轮查询的是哪个账号无关。所以这一轮的查询之后 Magpie 已经重新读取的账号，或卡上不再标明读取失败、还没到退避时间的账号，不会被刷新，名额给下一个到期的账号；没有到期的账号时不刷新，名额留着；这次读不到额度记录时这一轮不刷新。查询间隔比 6 小时的退避长时，每个账号也轮得到。引擎给宿主的 context 带上 `host.WithStaleAge(keptRefreshAge)`：宿主发送前自己又读一次额度记录，这张卡如果已经不再需要刷新（读取时间在 6 小时内且没有读取错误），就不发 POST（`host.ErrRefreshNotDue`）。例如引擎读到的新卡转换失败、按缺卡处理而选中了这个账号，或 Magpie 在两次读取之间刚读过它时。这按没有发出处理，不算失败，不用掉名额，账号也不显示错误；但记下这次后台尝试的时间（`tried`），让这个账号在退避时间（`keptRefreshGap`，没有连续失败时 30 分钟）内不再到期、排在其他账号之后，并重新设置 `keptRefreshWanted`，让之后的一轮把名额给下一个到期的账号。否则引擎转换不了、宿主却读得出读取时间的卡会让这个账号一直排在最前，后面的账号轮不到。
  - **结果**：刷新的错误写进账号的错误。只有发出的刷新用掉名额，发出的刷新记下后台尝试的时间（`tried`）和是否带来新读数。没有发出的刷新（`state.json` 保存失败，后台循环繁忙，宿主在发送前拒绝，或卡已不需要刷新，包装 `host.ErrRefreshUnsent`，见下一条）不用掉名额，并重新设置 `keptRefreshWanted`，之后的一轮照样可以刷新：卡已不需要刷新（`host.ErrRefreshNotDue`）时记下尝试、不算失败，见上一条；后台循环繁忙时不记尝试、不算失败，账号也不显示错误；宿主因自己的 10 分钟限制拒绝（`host.ErrRefreshLimited`，如这个账号刚被引擎没有记录的刷新刷新过）时同样不记尝试、不算失败、不显示错误，只是在这次尝试前后 10 分钟（`keptSendGap`）内不再选这个账号（`keptLimited`，只在内存中，宿主的限制也只在内存中；与发送和尝试的时间一样按 `within` 判断，时钟回拨超过 10 分钟后照样可以选）；其余情况（如保存失败、宿主在 Magpie 中找不到这个账号或账号已停用）记下尝试并算一次失败，这个账号按退避时间等待，名额给下一个到期的账号。否则宿主一直拒绝的账号会一直排在最前，其他账号的后台刷新永远轮不到。发出之后账号已不在监控中时，刷新照样用掉名额，并按宿主是否返回错误记下是否成功，只是不再应用卡，也就不发通知：主循环在应用卡前一刻（需要再读额度记录时在再读之后）检查是否监控。goroutine 中出现 panic 时无从得知刷新是否发出，按发出处理：保留发送时间，算失败，用掉名额。尝试的时间随发送前的保存写入 `state.json`（`answerKeptAsk`），主循环其他时候的保存不会提前写入它；保存之后才发现没有发出时，引擎先在内存中恢复原来的尝试时间，再做撤回发送时间的保存（`settleSent`、`prewriteKeptSent` 的 `unsent`），所以撤回的保存不写入这次尝试；之后引擎按上面的规则把尝试时间记为这一次（后台循环繁忙和宿主的 10 分钟限制除外），由之后的保存写入 `state.json`。刷新是否带来新读数与手动刷新的判断相同（`settleRefresh`，见上文“刷新”）：宿主实现 `host.KeptRefresher` 时，刷新返回了这个账号的卡、没有返回错误才算（宿主只在回答的卡比刷新前 Magpie 的读数新时这样返回）；没有实现时，再读的读数比刷新前已应用的新、卡上没有标明读取失败才算；`refresh_stale`、再读失败都不算。没有带来新读数的刷新算失败：下一次至少隔 30 分钟（`scheduledRenewGap`），连续失败时间隔逐次加倍，最长 6 小时（`keptRefreshGap`）；卡上标明 Magpie 读取失败时，再刷新多半同样失败，间隔为 6 小时。Magpie 刷新 Claude 账号时可能运行 Claude Code 的 `/usage`，也可能推迟读取或读取失败（如用 setup-token 添加的账号无法用 `/usage` 读取），所以空闲的 Claude 账号最多大约每 6 小时运行一次 Claude Code。
- 手动刷新按上文“刷新”请 Magpie 刷新，同一个 Claude 账号 10 分钟内只发一次（`keptSendGap`）：引擎在发送前检查，过早时不发请求，原因为“这个账号刚刷新过，请稍后再试”（`errRefreshLimitedReason`），照样应用已有的读数；`RefreshQuota` 自己也有同样的限制。只有发出的刷新开始计时：引擎用 `host.WithBeforeSend` 给宿主一个函数，宿主在读完账号列表和额度记录、发出刷新请求前一刻调用它（`host.BeforeSend`），引擎这时把这次刷新写入 `state.json`（`markKeptSent`），所以等待 `/usage` 期间插件被结束，这次刷新照样计入间隔。间隔不能因为保存的用时或时间按秒记录而短于 10 分钟，所以写入 `state.json` 的发送时间是开始保存的时刻加 30 秒（`keptSaveLimit`）；保存完成后，内存中的记录改为保存完成、紧接发送的时刻，下次保存时写入。两个时间都按秒向上取整（`ceilUnix`），都不早于实际发送的时刻。以下情况这个函数返回错误，宿主不发送刷新，按没有发出处理，引擎撤回这条记录：`state.json` 保存失败（插件重启后无从得知发过这次刷新，原因为“保存 state.json 失败，没有发出刷新请求，详见日志”，日志写明保存的错误）；保存用时超过 30 秒；保存完成时这次刷新已到期限。宿主在发送前就失败时，错误同样包装 `host.ErrRefreshUnsent`，引擎撤回这条记录。宿主不调用这个函数时，引擎在刷新返回后按返回的时刻记录。宿主在登记时间后再次检查取消。标准 HTTP 客户端还用 `httptrace.GotConn` 区分等待连接和已取得连接：取得连接前取消的 POST 按未发送处理；取得连接后无法确定 Magpie 有没有收到，保留刷新间隔。
- **手动刷新碰上后台刷新**：手动刷新的 Claude 账号正在后台刷新时，手动刷新等后台这次的结果（`awaitKeptJob`），期间照常答复后台刷新的保存请求。后台刷新的结果这时由手动刷新处理（`finishKeptJob`），需要时再读额度记录、应用卡和发送通知都用手动刷新的 context，与手动刷新自己发出的刷新一样在手动刷新的时限内结束。后台刷新发出了，就用它的结果作答，不再自己发送；没有发出（如卡已不需要刷新、保存失败），手动刷新照常自己刷新。到手动刷新的时限（给 `RefreshQuota` 的 context 到期）仍未完成时，账号仍然锁住，手动刷新不读额度记录，页面保留已应用的读数，错误为“Magpie 刷新额度失败，已显示 Magpie 记下的读数：后台正在刷新这个账号，到手动刷新的时限仍未完成，请稍后再试”（`errKeptRefreshPending`）。手动刷新本身仍在主循环中同步进行。
- **停止**：插件停止时，主循环取消后台刷新，等它的 goroutine 结束、处理完它的结果（`stopKeptRefresh`）之后，才写入最后的样本并保存 `state.json`：没有发出的刷新已撤回记录，发出的刷新保留发送时间，不再读取和应用额度记录。刷新回答中没有卡、主循环再读额度记录期间插件停止时也一样：这次读取因停止而失败，主循环不应用任何卡，也不记录这次刷新是否带来新读数，连续失败次数不变。主循环从开始后台刷新到处理完它的结果之间始终持有它（`Engine.keptJob`），goroutine 交出结果是它做的最后一件事，所以停止时总能等到它结束；处理结果时先结束这次刷新，所以处理中途 panic 也不会留下已经没有 goroutine 的后台刷新。
- **记录**：上次发出刷新的时间、上次后台尝试的时间、连续失败次数和上一张卡是否读取失败存在 `state.json` 的 `kept_refresh` 中（按账号 pin，`store.KeptRefreshState` 的 `sent`、`tried`、`failures`、`unreadable`，时间为 Unix 秒），重启插件后 10 分钟间隔和退避照样有效。同一处的 `refreshed` 是 Lamplighter 上次请求的刷新带回的新卡的读取时间（RFC 3339），用于显示来源，见“被动数据”的“显示来源”。没有这个字段的旧 `state.json` 照常读取，视为没有记录。读取 `state.json` 时，晚于当前时间的 `sent` 一律改为当前时间（`clampKeptSent`）：预写的发送时间最多比实际发送晚约 30 秒，时钟回拨后还会更晚；这样改后 10 分钟间隔从启动时算起，时钟回拨后照样有效，也不会更长。
- **已知边界**：以下情况只在极端的时序或 panic 下出现，后果偏保守，或与手动刷新相同，所以不另做处理。
  - 撤回发送记录时 `state.json` 也保存失败，并且在下一次保存成功之前插件重启时，磁盘上留下的是预写的发送时间。它与刷新已经发出、来不及写入准确时间就退出的情况无法区分，所以这次没有发出的刷新也按发过处理，这个账号最多 10 分钟不能刷新。插件不重启时，内存中的记录已经撤回，下一次保存时写入。
  - 主循环同步做耗时的工作（如手动刷新另一个 Claude 账号、读取重置信号）超过 30 秒时，期间到达发送前一刻的后台刷新不发送（见“发送前保存”），等之后的一轮再刷新。
  - goroutine 核对过答复中的时间（`sendBy`）之后、宿主发出请求之前，进程如果被暂停超过剩余的时间，实际发送会晚于预写的发送时间，记录的发送时间略早于实际发送。手动刷新在保存完成到发送之间也有同样的情况。
  - 手动刷新等同一个账号的后台刷新时，会答复后台刷新的保存请求。这次保存是同步的磁盘写入，不能中途取消，磁盘很慢时手动刷新可能晚于自己的时限结束；手动刷新自己发送前的保存（`markKeptSent`）也是这样。
  - 主循环答复保存请求之后、处理刷新结果之前出现 panic 时，预写的发送时间和尝试时间留在 `state.json` 中。重启后，即使这次刷新实际没有发出，也计入 10 分钟间隔和后台刷新的退避，这个账号的下一次刷新因此推迟。
  - 主循环保存完成、再查过监控并答复之后才关闭 Claude 监控时，刷新照样发出；返回后主循环不应用卡，见“结果”。
  - 点火确认期间，同一个账号的后台刷新一直没有返回（后台刷新最长 75 秒，确认的等待共约 75 秒）时，账号始终锁住，确认读不到新卡，点火记为未确认。
- 点火确认反复读额度记录，不请 Magpie 刷新，见“点火”的“确认”。
- **过了重置的窗口**：Magpie 不重新读取空闲的账号，读数停在重置之前；Magpie 自己显示这样的窗口已回满，但不更新读取时间。每次 `pollKept` 和 `queryKept` 都由 `renewElapsed` 把重置时间已过的窗口换成剩余 100、没有重置时间的窗口（新周期尚未开始），读取时间取重置时间，读数晚于重置时取读数的时间。只有重置时间已知、账号没有读取问题时才这样换：没有重置时间的窗口不换，Magpie 读取失败时也不换；agy-cli 账号的占位 5 小时窗口（额度组的 `placeholder`，见“点火”的“agy-cli 未开始的窗口”）的重置时间是编出来的，也不换。换上的窗口与 Magpie 的读数一样写历史，参与提醒和合计；点火不看窗口（见“点火”的“时间”）。
- **重置时间未知的满额窗口**：新读数中剩余 100、没有重置时间的 5 小时窗口，在这个额度组上一次带重置时间的读数的重置时间（`keptFiveReset`，只在内存中）还没到时，不应用（`withoutUnknownResets`）：Magpie 只是没有读出重置时间，这份读数不能说明窗口已经回满。这个窗口不写历史，不记为重置，不发回满通知。正在显示的窗口保持不变，到它的重置时间后由 `renewElapsed` 换成回满的窗口，或由之后的读数替换；窗口已被移除时（如只有错误的卡之后），也不显示这次的读数。这样的卡记入 `keptHeld`：之后 Magpie 再给出同一张卡（读取时间相同），而上次的重置时间已过、满额窗口不再被滤掉时，整张卡再应用一次（`applyKeptQuota`），已移除的 5 小时窗口由此恢复，不必等 Magpie 的下一次读数；仍被滤掉时不重复应用。同一张卡上的其他窗口照常应用。这时保留的 5 小时窗口不按这张卡的读取时间重新观测：`applyGroupsFrom` 只对读数中给出的 5 小时窗口调用 `ignite.Observe`，所以点火的重置观测、重试时间和熔断保持不变。
- **消失的窗口**：新读数中没有的窗口和额度组（如 Max 20x 账号不再给出的 5 小时窗口，或不再给出的单独周额度）被移除（`pruneKeptWindows`），状态中的窗口基线标记 `Rebase`；5 小时窗口消失时清掉点火的窗口观测。没有 Lamplighter 认得的窗口的新读数移除账号的全部窗口，不算缺卡。
- **提醒**：每次 `pollKept` 还对 Claude 账号现有的窗口处理一次提醒（`keptAlerts`、`processAlerts`），所以读数没有变化时，重置前提醒照样按时发出，发送失败的回满通知下一次再发。`keptAlerts` 跳过 30 秒内处理过提醒的额度组，经哪条途径处理的都算；新读数和 `renewElapsed` 换上的窗口不受这个限制，应用时照常处理提醒。账号有读取问题时 `keptAlerts` 不处理。同一张卡会被反复处理，所以通知基线按 Magpie 的读取时间（`WindowView.ReadAt`，经 `notify.Group.ReadAt`）记录这些窗口的读数时间，不按处理的时刻，见“通知”。组的 `last_seen` 取组内最近的读取时间。复查前后通知基线没有变化时，`keptAlerts` 不要求写入 `state.json`。
- 套餐取卡的 `plan`，见“套餐”；凭证问题见“凭证问题”。

在 Magpie 以外（如 Claude 网页版、其他机器上的 Claude Code）用掉的额度，要等 Magpie 重新读取这个账号后才出现在读数中。

**Antigravity 的读取**：agy-cli 账号（服务定义的 `Kept` 和 `ReadWhenAsked` 为真，`Cred.askedOnly`）的额度同样只来自 Magpie（`queryKept`），但 Magpie 每读一次都通过官方 agy 客户端向 Google 发请求，所以 Lamplighter 只在用户要求时请 Magpie 读取：

- **读取**：定时查询、重置前后的查询和 `pollKept` 只读 `KeptQuotas`，应用比已应用的新的读数，写历史样本，处理提醒，与 Claude 相同。Magpie 只在用户刷新这个账号时读取（在 Magpie 中、在 Lamplighter 页面上，或经 MCP 的 `refresh_quotas` 指定单个账号），也可能自己定时读取 agy 当前登录的账号，所以读数可能已经很旧。状态接口的窗口带 `read_at`（Magpie 的读取时间），来源为 `active`（见“被动数据”的“显示来源”），页面和 `list_quotas` 按 `read_at` 显示读数的时间。`renewElapsed` 换上的回满窗口（见上文“过了重置的窗口”）不是 Magpie 的读数：`read_at` 仍是被换掉的那次读数的时间（`WindowView.MagpieReadAt`），过了的重置时间记在 `quota.Window.Elapsed`，与 Magpie 给出的带 `notReadSince` 的窗口相同，供历史使用，点火不用。这两项在应用窗口时就写好（`applyGroupsFrom` 的 `readBy`），写历史、处理提醒时状态接口给出的已是 Magpie 的读取时间。
- **历史**：样本的时间是 Magpie 的读取时间，过了重置的回满窗口（`Elapsed`）是那个重置时间（`askedSampleTime`），按历史文件的精度只存到秒。一个窗口的样本只在这个时间晚于本进程上次为它取的样本时才写（`recordAskedSamples`、内存中的 `askedLast`），所以同一进程里 Magpie 的同一张卡、在 Magpie 中关闭再开启账号后再次应用时都不再写。这一判断不持久化：重启后再次应用同一张卡可能再写一次，写出的是时间和数值都相同的样本，历史接口读取时合并（见“数据”）。样本排在 `askedUnwritten` 中逐条写入（`writeAsked`），写成一条就移出一条；写入失败的样本和它之后的留下，下一次写样本或 `flushSamples` 时从它开始再写，已写的不会重写。每条写入前检查历史保留截止日（`historyCutoff`，与 `Prune` 相同），早于它的样本（包括排队期间过了截止日的）直接丢弃，不会重新建出已删的日文件。Claude 和 Codex 的样本仍按应用的时间写，不受影响。历史中这些账号的窗口 ID（`gemini-5h`、`3p-5h`、`gemini-weekly`、`3p-weekly`）由 `providers.WindowKind` 认出 5 小时和 7 天（它也认出 Claude 的 `seven-day-opus`、`seven-day-sonnet`、`seven-day-fable`），当前没有对应窗口（没读过、窗口已移除）时，按窗口种类查询的图表和 `get_quota_history` 照样返回它们；账号不再加载时只有 `get_quota_history` 返回，管理历史不返回引擎不认识的额度组（见“数据”）。
- **刷新**：只有页面上单独刷新这个账号（`POST /api/refresh` 带这个账号的 `auth_index`，`queryManual`）或 MCP 的 `refresh_quotas` 指定唯一单个账号（`queryTool`）时请 Magpie 读取（`refreshAsked`）。刷新全部账号（包括无参数的 `refresh_quotas`）、页面保存备注后的刷新（`view`）、定时查询、探测和后台刷新（`keptRefreshPick` 不选这些账号）都只读额度记录。页面和 `refresh_quotas` 共用同一个账号的 10 分钟手动刷新间隔，按上次发出刷新的时间至少 10 分钟（`keptSendGap`），记在 `state.json` 的 `kept_refresh` 中，重启后仍有效；`internal/magpie` 在内存中再守一次（`agyRefreshGap`）。宿主实现 `host.KeptRefresher` 时，`settleRefresh` 对 agy-cli 账号也要求返回卡不标明 `Unreadable`、`NotRead` 且读取时间晚于刷新前已应用的读数，避免失败或旧读数报为新读数。
- **没有读过**：卡标明 Magpie 还没读过这个账号（`KeptQuota.NotRead`）时，账号的窗口全部移除，忘记上次应用的读取时间（`takeKept`），状态接口的账号带 `usage_not_read`，不写错误。页面在卡片上说明 Magpie 还没读过这个账号、可以点“刷新”读一次；`list_quotas` 把它列在 `accounts_without_windows`，带 `usage_not_read` 和 `usage_note`（`notReadNote`）。单独刷新这个账号之后 Magpie 仍没有读数时，错误写明“Magpie 还没有这个账号的读数”。
- **读取失败**：卡标明 Magpie 最近一次读取失败（如 agy 的登录需要续期）时，与 Claude 不同，卡上的窗口照常应用：它们是用户上次要求时的读数，Magpie 的定时读取失败不影响它们。失败原因写进账号的错误；点火不因此等待（`keptHeldLocked` 不管这些账号）。`kept=1` 中没有这个账号的卡（如卡的格式不对被跳过）时，账号保留原来的窗口，错误为“Magpie 没有这个账号的额度记录”，不当作没有读过。
- **凭证问题**：点火发现凭证失效后，Magpie 的新读数不结束问题（`noteKeptReading` 不管这些账号）：Magpie 可能仍用 agy 当前的登录读取，点火却一直用它失败。只有 agy 的登录指纹变化才恢复自动点火，见“凭证问题”。
- **额度组**：`loadCreds` 按服务的 `Groups` 为这些账号建立额度组（`GroupView.asked`），没有读数时也保留，供点火使用；新读数中没有窗口的额度组不移除（`pruneKeptWindows`）。点火的时间见“点火”的“时间”。
- 套餐取 Magpie 账号列表中的 `plan`，不取卡上的，见“套餐”。

**限额记录**：`agy usage` 拒绝查询、`agy acp` 仍能识别套餐时（agy-cli 插件的 `servedIneligible`，`KeptQuota.UsageRefused`），Magpie 的卡只有错误，没有窗口。Magpie 把厂商拒绝请求的记录存在配置目录的 `limit-notices.json` 中，状态接口用它指明哪些模型的额度已用完：

- **页面显示条件**：账号最近一张卡是 `UsageRefused`（`Engine.keptRefused`），账号没有凭证问题，额度组没有窗口。三项都满足时才读文件，每次生成状态接口的回答时读一次（`Engine.AddLimitNotices`），读取时不持有 `engine.mu`。没有读过、缺卡、登录失效等其他失败都不附带记录，因为它们可能表示账号需要登录、验证或已停用。
- **文件格式**：JSON 对象，键为 `agy-cli@<小写账号名>/<模型>`，只限制整个账号的记录没有 `/<模型>`。值的字段有 `key`（与键相同）、`why`（`quota` 或 `rate`）、`status`、`model`、`at`（拒绝的时间）、`until`（恢复时间，厂商没有给出时缺失）、`agent`（`plugin:agy-cli`，键中没有 `plugin:`）、`user`（账号名，保留大小写）、`rate`（为假时缺失）和 `error`。时间是 RFC 3339，带小数秒，时区为 Magpie 所在机器的时区。
- **筛选**（`limitNotice.standing`）：只取 `why` 为 `quota`、`status` 为 429、键中有模型、`until` 晚于现在且距 `at` 不超过 35 天的记录。键中的账号和模型须与 `user`、`model` 一致，模型名只能含字母、数字、`.`、`_`、`-`，且不被 `redact.Text` 改写：含 32 个以上连续的字母、数字、`_`、`-`（中间没有 `.`）的模型名会被当作密钥，这条记录略过。`agent` 和 `user` 可以缺失（旧版 Magpie 写的记录）。不符合的记录只跳过自己。不按 `rate` 筛选：Magpie 的 `rateUntilSaid` 匹配整段错误，agy-cli 的错误类型固定为 `rate_limit_error`，所以同一句额度耗尽提示，来自流式 `/v1/responses` 的记录没有 `rate`，来自其他请求方式的为真。普通限流的 `why` 为 `rate`，agy 安全预检的限流只记在整个账号上，都不会输出。
- **输出**：按 `InGroup` 归入模型所属的额度组，只输出模型名和 UTC 的恢复时间。`error` 不解码，账号名和键不输出，也不写进日志。文件不存在时没有记录；文件超过 1 MiB 或不是 JSON 对象时写 debug 日志，状态接口照常返回。
- **用途**：记录只说明某个模型被拒绝，不说明是 5 小时还是 7 天窗口，也不代表整个额度组用完，所以不转换成窗口，不写入引擎状态、历史、合计、预测、定时点火和通知。[全局重置点火](#全局重置点火)另读原文件，并核实网关当前仍有暂停。MCP 直接调用 `Engine.Status`，结果中没有记录。
- **恢复**：Magpie 在 `until` 过后、解除暂停或这个模型再次成功回答后删除记录。额度提前恢复而模型还没有成功回答过时，记录仍在。

## HTTP 接口

Lamplighter 有两个监听，使用同一套路由（`server.Server.routes`）：

- 内部监听：`-listen` 的地址，只能是回环地址，不要求密钥，`/api/*` 要求接口令牌。Magpie 的页面服务（`magpie.page.service`）和插件宿主的 tool 经它访问。路由外面另有 Host 检查、令牌检查、浏览器请求检查和 CORS，见下文“内部监听”。
- 对外监听：配置中的 `public_listen`（默认 `127.0.0.1:8318`），供服务器前面的域名或反向代理使用。`GET /` 和 `HEAD /` 不要求密钥，`/api/*` 要求 `admin_key`，`/mcp` 要求 `mcp_key`，见下文“对外监听”。

路由：

| 方法和路径 | 作用 |
| --- | --- |
| `GET /` | 管理页面 |
| `GET /api/status` | 状态页数据，配置中的密钥只显示是否已设置（`admin_key_set`、`mcp_key_set`）；`public` 和 `mcp` 是对外监听的状态，见下文“对外监听”；`magpie_warmup` 是 Lamplighter 会点火、Magpie 也开启了预热的账号 pin 列表，见“Magpie 的预热”。`providers` 按显示顺序列出支持的服务（`id`、`title`、能否点火 `ignite`、中英文的模型提示 `model_hint`、可勾选的点火额度组 `groups` 及说明 `groups_hint`），`group_order` 是额度组的显示顺序；每个窗口带 `kind`（`5h` 或 `7d`，其他长度的窗口没有这个字段）；重置时间未知的窗口没有 `reset`；读数来自 Magpie 的窗口（`WindowView.MagpieReadAt` 非零，agy-cli 账号的窗口总是）带 `read_at`（Magpie 的读取时间），其他窗口没有这个字段；没有窗口的 Antigravity 额度组可以带 `limit_notices`（`[{"model": "gemini-4-neon", "until": "2027-02-03T14:48:17Z"}]`），见“额度记录”的“限额记录” |
| `GET /api/history?range=…&window=5h\|7d` | 额度历史和点火事件，参数和返回格式见下文“额度变化图表”。扫描历史文件用请求的 context，请求结束（客户端断开、监听关闭）时停止 |
| `POST /api/refresh` | 手动刷新，`{"auth_index": "<pin>"}` 只刷新一个账号：Claude 账号和凭证已过期的 Codex 账号请 Magpie 刷新额度，其他账号主动查询。带 `"view": true` 时只为更新显示，Claude 账号只读额度记录，不请 Magpie 刷新，其他账号照常。见“与 Magpie 的接口”的“额度记录” |
| `POST /api/ignite` | 立即点火，`{"target": "<额度组 key>"}` |
| `POST /api/test-notify` | 同时向已配置的渠道发送测试通知，`results` 中每个渠道一项：`channel`、`ok`、`error`，webhook 还有 `response`（允许显示时取脱敏后的前 200 字，见“渠道”）和 `unchecked`（没有设置 `success_json`，只检查了 HTTP 状态码） |
| `POST /api/language` | 记录通知语言，`{"language": "zh-CN"}`；中文的各种写法记为 `zh`，其他语言记为 `en` |
| `POST /api/check-update` | 检查新版本，返回状态；页面打开时调用 |
| `GET /api/resets?source=codex\|agy&page=…` | [重置排期和历史记录](#重置排期和历史记录)。`page` 从 1 开始，每页最多 10 条。返回 `items`、`more`、上游记录数 `total` 和缓存剩余秒数 `fresh_for` |
| `GET /api/reset-observations` | [账号实测](#重置排期和历史记录)。按时间升序返回提前恢复的额度组 `group`、窗口类型 `kind` 和采样时间 `at`（Unix 秒） |
| `GET /api/config` | 已保存的配置原文，含密钥，供设置页填表 |
| `PATCH /api/config` | 替换给出的顶层键，值为 `null` 时删除该键；合并结果必须能解析并通过 `config.Config.Check`，然后整体写入 `config.json` 并应用。返回保存后的原文。`Check` 拒绝去掉首尾空白后相同的非空 `admin_key` 和 `mcp_key`，以及 `time.LoadLocation` 不认识的非空 `timezone` 和 `Local`（`time.LoadLocation` 把它当作进程的时区，空值已表示这个意思），还拒绝不是 http 或 https 地址的非空 `mcp_public_url`（见“页面功能”的“页面状态”），返回 400，错误信息只写字段名，不含值。`remember_chart_filters`、`remember_chart_expanded` 不为真时，合并结果中的 `chart_view`、`chart_expanded` 在解析之前被删除，类型不对的值也不会让请求失败；所以开关关闭后，别处尚未刷新的页面写入的状态不会留下，请求照常成功。只含页面状态键的请求（`config.IsPageState`）只写盘，并用 `engine.ConfigurePageState` 更新引擎内存中配置的这几个字段，供状态接口返回：不调用 `engine.Configure` 和 `mcp.Configure`，不唤醒后台循环，`config_applied_token` 不变。合并、写盘、应用到引擎和对外监听、生成响应在 `server.Server.patchMu` 内依次完成，并发的请求按保存的顺序应用，运行中的配置与文件一致。进程开始退出后返回 503，不写盘 |
| `POST /api/tools/{name}` | 执行一个 MCP 工具，请求体为参数对象，返回 `{"result": …}` 或 `{"error": "…"}`；插件宿主的 tool 经这里调用，最长 50 秒 |

`account_names` 以 pin 为键保存账号名称：Magpie 没有让插件修改账号名称的接口。

### 内部监听

内部监听的处理器是 `server.guardInternal` 包着的路由，代码在 `internal/server/internal.go`。HTTP 服务（`main.go` 的 `newInternalServer`）读请求头限时 10 秒、读整个请求 30 秒、空闲连接 2 分钟，请求头最多 64 KiB，写超时为 200 秒（`internalWriteTimeout`），从读完请求头起算，`server.readJSON` 读完请求体后重新计时：tool 调用最长 50 秒，页面的操作最多等后台循环 3 分钟。

**Host 检查**：请求的 Host 不是 `localhost` 或回环 IP（`127.0.0.0/8`、`::1`，端口不限）时返回 403，包括 `GET /`、`/api/*` 和预检请求。内部监听不要求密钥，页面中带有接口令牌，恶意域名把自己的名字重新解析到 `127.0.0.1` 后，在浏览器中与内部监听同源，能读到页面中的令牌，再用它读取 `GET /api/config` 中的密钥；这类请求的 Host 是那个域名。合法的访问都用回环地址：Magpie 的页面服务代理把 Host 设为 `127.0.0.1:<端口>`（Magpie 源码 `internal/gui/pageservice.go` 的 `servePageService`），桌面窗口中的页面直接打开 `http://127.0.0.1:<端口>/`，插件宿主经 `127.0.0.1` 调用 tool。`-listen` 只能绑定回环地址（见“进程和数据目录”），Host 检查防的是浏览器中的 DNS 重绑定。

**接口令牌**：`main.go` 的 `run` 取得实例锁、读取配置之后，用 `server.NewToken` 生成令牌（`crypto/rand` 的 32 字节随机数，以 base64url 无填充编码），交给 `server.New`，进程运行期间不变。令牌在开内部监听之前写入数据目录的 `api-token`（`writeToken`：先写同目录下的临时文件，改权限为 600，再改名覆盖，读者只会读到完整的旧令牌或新令牌；Windows 上没有 Unix 权限位，文件的访问权限取决于数据目录，默认的 `%LOCALAPPDATA%\lamplighter` 只有当前用户能访问）。Windows 上有进程打开着 `api-token` 时，改名覆盖它可能失败：即使对方像 Node.js 一样允许删除这个文件，覆盖仍会报访问错误；插件宿主（Bun）读令牌时、杀毒软件扫描时都可能打开它。所以改名失败时每 50 毫秒重试一次（`tokenRenameRetry`），最多 5 秒（`tokenRenameWait`），仍失败时程序在开内部监听之前报错退出，由外壳重新启动；临时文件随即删除，`api-token` 仍是旧令牌。插件宿主的 tool 调用从这个文件读取令牌，见“插件外壳”。内部监听的 `GET /` 返回 `web.PageWith(令牌)`：它把页面中的 `<meta name="lamplighter-page" content="">` 填上令牌，页面没有这个标签时原样返回。页面请求接口时在 `X-Lamplighter-Page` 请求头中带上令牌。对外监听返回不带令牌的 `web.Page()`。

**令牌检查**：除下面的 `Origin: null` 预检外，所有 `/api/*` 请求都要在 `X-Lamplighter-Page` 中带上令牌（两边先求 SHA-256 再常数时间比较），否则返回 403，不执行路由；令牌为空时拒绝所有 `/api/*` 请求。`GET /` 不检查令牌。令牌只在内部监听返回的页面和数据目录的 `api-token` 中，浏览器中的其他网页拿不到。同一台机器上的程序可以打开内部监听的页面取得令牌，令牌不能把它们隔开。

**浏览器请求和 CORS**：Magpie 的插件页面在 `sandbox="allow-scripts"` 的 iframe 中运行，页面服务代理还加上 CSP `sandbox`，页面是不透明源，请求自己的 `api/…` 时带 `Origin: null`，没有 CORS 头就读不到响应。任何网页都能向内部监听发请求（包括在 sandbox iframe 中带 `Origin: null`），读不到响应时路由也已经执行，刷新、点火、测试推送和修改配置都会生效。所以浏览器发出的 `/api/*` 请求在执行路由之前还要检查来源：

- `/api/*` 的 `OPTIONS` 预检且 `Origin` 为 `null`：返回 204，带 `Access-Control-Allow-Origin: null`、`Access-Control-Allow-Methods: GET, POST, PATCH`、`Access-Control-Allow-Headers: Content-Type, Authorization, X-Lamplighter-Page`、`Access-Control-Max-Age: 600`、`Vary: Origin`。预检本身不带自定义请求头，所以不检查令牌；预检不执行路由。
- 带 `Origin` 或 `Sec-Fetch-Site` 请求头的 `/api/*` 请求（包括其他预检）是浏览器发出的，网页无法去掉这两个头。只有同时满足以下两条才执行路由，否则返回 403（`请求不是来自 Lamplighter 页面`）：`X-Lamplighter-Page` 等于令牌；来源是插件页面，即 `Origin` 为 `null`、`Origin` 与内部监听同源（`http://` 加请求的 Host），或没有 `Origin` 而 `Sec-Fetch-Site` 为 `same-origin`。`Origin` 为 `null` 时响应带 `Access-Control-Allow-Origin: null` 和 `Vary: Origin`。
- 不带这两个头的请求只检查令牌，不对或缺少时返回 403（`请求缺少正确的 X-Lamplighter-Page 令牌`），通过时照常处理，不加 CORS 头：插件宿主（Bun）调用 `POST /api/tools/{name}` 时不带它们。
- 不返回 `Access-Control-Allow-Credentials`。`GET /` 不是 `/api/*`，不做这项检查，也不加 CORS 头，浏览器可以直接打开。

对外监听不加 CORS：独立访问时页面与接口同源，鉴权靠 `admin_key`。

### 对外监听

对外监听由 `mcp.Server` 持有（自己的 `net.Listen` 和 `http.Server`）。`server.New` 用 `mcp.Server.SetWeb` 把上述路由交给它，`server.Server.apply` 每次应用配置时调用 `mcp.Server.Configure`。监听上提供两部分，各自按配置开启：

| 部分 | 开启条件 | 鉴权 |
| --- | --- | --- |
| 页面和接口（`/mcp` 以外的路径） | `web_enabled` 为真且 `admin_key` 非空 | `Authorization: Bearer <admin_key>` |
| `/mcp`，见“MCP” | `mcp_enabled` 为真且 `mcp_key` 非空 | `Authorization: Bearer <mcp_key>`，以及 Origin 校验 |

- 两部分都没有开启时不监听，端口释放。`admin_key` 不校验格式，非空即可；设置页生成的密钥为 `lladm_` 加 32 字节随机数的 base64url 编码。
- `admin_key` 与 `mcp_key` 不能相同：同一把密钥会同时打开接口和 `/mcp`。`PATCH /api/config` 拒绝这样的配置；手工编辑的 `config.json` 在启动时含有相同的密钥时，`server.Server.apply` 以 `mcp.Config.Refused` 交给 `mcp.Server.Configure`，对外监听两部分都不提供，记一条错误日志，`status.public.error`（开启 MCP 时还有 `status.mcp.error`）说明原因，不含密钥。
- `GET /`（以及 `HEAD /`）不要求密钥：页面本身不含数据，浏览器打开页面时也带不上请求头。页面请求接口收到 401 后让用户输入管理密钥，见“管理页面”。对外监听返回的页面带 `Content-Security-Policy: frame-ancestors 'self'`，其他网站不能把它放进 iframe；内部监听还允许 Magpie 的桌面窗口嵌入，见“与 Magpie 窗口的通信”。其他路径（包括不存在的路径）缺少密钥或密钥错误时返回 401 和 `WWW-Authenticate: Bearer`，不暴露有哪些路由；带对密钥后，不存在的路由返回 404。页面和接口没有开启时，`/mcp` 以外的路径都返回 404；`/mcp` 没有开启时返回 404。
- 两把密钥只开放各自的部分：`admin_key` 不能访问 `/mcp`，`mcp_key` 不能访问页面和接口。比较方法相同：认证方案 `Bearer` 不区分大小写，密钥区分；对配置的密钥和请求的 `Authorization` 头中方案之后的部分各求 SHA-256，再常数时间比较，不泄露密钥长度和前缀。
- 页面和接口不做 Origin 校验，也不返回 CORS 头：密钥在请求头中，其他网站的页面无法让浏览器带上它。
- **重新绑定**：只有地址变化，或监听从有内容可提供变为没有（反之亦然）时，`Configure` 才关闭旧监听再绑定新地址。监听在运行且地址不变时，更换密钥或开关其中一部分只替换内存中的设置，监听保持不动：反向代理和 MCP 客户端会复用 keep-alive 连接，关闭中的监听会让下一个请求失败。请求在 `mcp.Server.mu` 内读取密钥，`Configure` 返回后的请求都按新设置处理。用旧 `mcp_key` 进入的 MCP 请求，以及关闭 `/mcp` 时仍在执行的 MCP 请求会被取消；页面和接口的请求执行到结束，所以经对外地址修改 `admin_key` 的 `PATCH /api/config` 也能收到响应。需要重新绑定时（`mcp.Server.drainLocked`），旧监听立即停止接受连接、端口释放，MCP 请求被取消；已读入的页面和接口请求在后台由 `http.Server.Shutdown` 等待回完，最多 5 秒（`drainTimeout`），超时或 `mcp.Server.Close` 时关闭连接。`Configure` 不等待这些请求，因为修改 `public_listen` 的 `PATCH /api/config` 本身就在等 `Configure` 返回。绑定失败时记录错误，每 2 秒重试。
- **关闭**：`server.Server.Shutdown` 依次：在 `server.Server.mu` 内标记停止，然后释放这把锁；取消引擎（`engine.Engine.Cancel`），管理操作立即返回 `engine.ErrStopped`（HTTP 503），排队未执行的操作放弃，正在执行的操作的网络请求被取消，包括等待响应头的自动点火请求（`Cancel` 取消 `Engine.admission`），之后 `engine.admit` 不再准入新的点火请求；关闭对外监听，取消其中的请求并等它们结束，最多 5 秒（`mcp.handlerWait`），不理会取消的请求不再挡住退出；取一次 `patchMu`，等已开始的配置写入完成；最后等后台循环结束，最多 10 秒。先取消引擎再等请求，是因为页面和接口的请求可能在等后台循环。对外的接口请求读取状态时要取 `server.Server.mu`，持锁等待会死锁。`PATCH /api/config` 在 `patchMu` 内检查停止标记，停止后返回 503，不写盘，所以 `Shutdown` 返回后不再写 `config.json`。停止后的实例不再应用配置，也不重新监听。
- **超时**：读请求头 5 秒、读请求 15 秒、写响应 190 秒、空闲连接 30 秒，请求头最多 16 KiB，页面、接口和 `/mcp` 共用。插件宿主的 tool 调用走内部监听，经对外接口调用 `POST /api/tools/{name}` 同样最长 50 秒。页面接口由 `server.readJSON` 读完请求体后重新计算写超时，`/mcp` 仍从读完请求头时算起。

状态接口中的对外监听状态：

- `public`：`listen`（`public_listen`）、`running`（正在监听）、`error`（`admin_key` 与 `mcp_key` 相同的原因，或绑定、运行的错误；没有时为空字符串）、`web`（页面和接口正在提供）、`mcp`（`/mcp` 正在提供）。两部分都没有开启时 `running`、`web`、`mcp` 都为假。
- `mcp`：`enabled`（`mcp_enabled`）、`listen`、`running`（监听正在运行）、`error`、`path`（固定为 `/mcp`）。开启 MCP 时，`error` 依次为 `admin_key` 与 `mcp_key` 相同的原因、`mcp_key` 为空时的 `MCP key is empty`、监听的错误；关闭 MCP 时为空。
- `status.config` 不含 `admin_key` 和 `mcp_key`，以 `admin_key_set`、`mcp_key_set` 表示是否已设置；`GET /api/config` 返回原值供设置页填表。

## 管理页面

### 运行环境

页面由内部监听的 `GET /` 提供，也可以经对外监听访问。在 Magpie 中，插件页面的 iframe 先加载插件包中的页面文件，再跳到内部监听：桌面窗口直接访问 `127.0.0.1:<端口>`，`magpie web` 经 Magpie 页面服务的反向代理访问。Magpie 每次 Restart（安装、更新或设置插件，更新 Bun）都会结束插件宿主及其子进程；打开页面时 Magpie 先启动宿主，最多等 7 秒，服务未就绪时显示 502 页并每 2 秒重试。

iframe 设置了 `sandbox allow-scripts`，页面服务的响应也带同样的 CSP sandbox，所以页面在不透明源中运行（`window.origin` 为 `"null"`，`page.js` 中的 `SANDBOXED`）：没有 `localStorage`，`confirm()` 不弹窗直接返回假，不能使用 Clipboard API，表单不能提交，不能打开新窗口（Magpie 的桥接也没有打开外部链接的方法）。页面按以下方式处理：

- 页面要记住的选择存在 `config.json` 中，经 `PATCH /api/config` 写入，各设备共用：打码（`mask_accounts`）、事件的 5 小时重置开关（`events_show_5h_resets`）、图表的选择和展开的分组（`chart_view`、`chart_expanded`）、MCP 的对外地址（`mcp_public_url`），见“页面功能”的“页面状态”。Magpie 的 `options.set` 每次保存都会重启所有插件的宿主，所以不用它。
- 只有视图和管理密钥存在 `localStorage` 中，每次读写都放在 `try` 中。旧版本把打码、5 小时重置开关、图表的选择和 MCP 对外地址存在 `localStorage` 中；读到第一份有效配置时（`restorePageState`），配置中没有 `mask_accounts` 而旧的 `lamplighter-mask-accounts` 是 `"1"`（这个值在脚本加载时、发出任何请求之前读出，`oldMask`：同一浏览器的另一个标签页可能在本页等待配置期间完成迁移并删除旧键，本页仍按自己读到的配置打码），就在显示页面之前打码，并静默写入 `mask_accounts: true`，写入成功后删除旧键，失败时保留旧键，下次打开再迁移；配置中有 `mask_accounts` 时以配置为准，直接删除旧键。其他旧键不迁移，直接删除。沙箱中读写失败时，这两项只在本次打开期间有效：在 Magpie 中每次打开都显示“额度”视图，Magpie 中的页面经内部监听访问，不需要管理密钥。
- 需要确认的操作（立即点火、替换管理密钥或 MCP 密钥）经 `confirmed` 询问：沙箱外调用 `confirm()`；沙箱中在提示框里显示确认文字，5 秒内再点一次同一个按钮才执行。卡片和点火表的按钮随每次状态重画，确认期限和进行中的请求按操作（`actions`，如 `ignite:<目标>`、`refresh:<pin>`）记录：两次点击之间按钮重画过也算同一个按钮，请求进行中重画的按钮保持禁用。
- 复制文字时，沙箱中不调用 Clipboard API，改用选中文本加 `execCommand("copy")`（`copySelected`，只在点击处理中有效）；失败时提示手动复制，或经对外地址在浏览器中打开页面。截图见下文。
- 管理密钥输入框的按钮为 `type="button"`，点击按钮和在输入框中按回车都提交密钥，不依赖表单的提交事件。
- 指向其他网站的链接（重置记录的来源和原帖、事件的“申诉”、版本号旁的更新图标）由 `outsideLink` 生成：沙箱外在新标签页打开，不复制；沙箱中点击时由 `copyAddress` 复制网址，提示“Magpie 不允许直接跳转”和已复制的内容。复制失败时 `showAddress` 在提示框里显示一行说明和只读输入框中已选中的网址，供手动复制，输入框有焦点时提示框不消失。每处链接各有一条复制成功和一条手动复制的文案。
- 页面标题的 logo、名称和副标题是一个按钮（`#home`，`setupHome`），点击后在沙箱内外都用 `copyAddress` 复制 GitHub 仓库的网址，不打开网页；只有沙箱中的提示带“Magpie 不允许直接跳转”。用键盘触发复制后，焦点回到原来的按钮或链接。

页面在沙箱中请求自己的 `api/…` 也是跨源请求（`Origin: null`）。内部监听把进程启动时生成的令牌写入页面的 `<meta name="lamplighter-page" content="">`，页面读取它（`pageToken`），非空时在每个请求中以 `X-Lamplighter-Page` 发送；内部监听拒绝不带正确令牌的接口请求，只对带正确令牌的 `Origin: null` 请求返回 CORS 头，见“HTTP 接口”的“内部监听”。其他网站读不到页面，也就拿不到令牌。页面的请求只由自己的代码发出（`api`），不按父窗口的消息发请求或返回数据，嵌入页面的网站无法借用令牌。

### 与 Magpie 窗口的通信

页面不加载 Magpie 的 `bridge.js`，自己实现其中的消息协议（Magpie 源码 `internal/gui/pagebridge.js`，窗口一侧为 `internal/gui/assets/pluginpages.js`）。Magpie 按 `ev.source` 识别插件页面的 iframe，与其中加载的是哪个文档无关，所以跳到内部监听之后仍能通信。

Magpie 的桌面窗口和 `magpie web` 总是把插件页面放进 `sandbox allow-scripts` 的 iframe（`pluginpages.js` 中的两处 `f.setAttribute("sandbox", "allow-scripts")`），iframe 中的页面跳转后仍受这个沙箱限制，所以只有沙箱中（`SANDBOXED`）且在 iframe 中的页面才使用这套协议（`inFrame`）。沙箱不能证明父窗口的身份。为防止其他网站嵌入内部页面并接收截图，内部监听通过 `Content-Security-Policy: frame-ancestors 'self' wails://localhost http://wails.localhost` 限制嵌入方。两个桌面窗口来源分别用于 macOS 和 Linux、Windows（Magpie `ff77e341` 的 `internal/gui/pageframed.go`）。`magpie web` 通过同源代理嵌入页面，`internal/gui/pageservice.go` 还会加上 `sandbox allow-scripts; frame-ancestors 'self'`，浏览器同时执行两条策略。

- 页面在沙箱中、且在 iframe 中（`window.parent !== window`）加载时向父窗口发送 `{magpie: 1, id, method: "hello"}`（`magpieHello`），Magpie 答复 `{dark, lang, tokens, context, service, visible}`。答复到达后 `magpie.ready` 为真。
- Magpie 在主题或语言变化时发送 `{magpie: 1, event: "theme", data: {dark, lang, tokens}}`，在读者离开和回到页面时发送 `{magpie: 1, event: "visibility", data: {visible}}`。页面只处理来自 `window.parent`、带 `magpie: 1` 的消息（`magpieMessage`）。
- 离开页面期间跳过每 30 秒一次的状态刷新，回到页面时立即刷新。
- 定时读状态（每 30 秒一次，以及回到页面时）连续失败 2 次（`STATUS_FAILURES_STALE`，401 不计）时，页顶的 `#stale-notice` 提示与插件的连接中断、数据停在状态的 `now` 时刻，并给出“重新加载”按钮；页面不自动重新加载，以免无限重复。保存后等待生效的轮询（`pollApplied`）超时或失败不计入：它的单次超时只有 4 秒，插件回答慢不等于连接中断。任何请求读到状态并采用时（包括“刷新”“立即点火”等操作的回答，`useStatus`），计数清零，提示立即消失。插件进程重启后页面令牌换新，已打开的页面要重新加载才能读到新令牌，在此之前所有请求都失败。读状态失败时页头的相对时间照常更新，连接中断期间不显示下次查询时间。
- 读状态的请求可能同时进行（定时刷新、保存后的轮询、操作和语言上报返回的状态），后发的可能先到。`useStatus` 按状态的 `now` 只采用不早于当前状态的响应；早 5 分钟及以上时视为插件的时钟被调回，照常采用。
- 页面不发送 `error` 方法：Magpie 收到后会用“页面出错”替换整个插件页面。
- hello 答复和 `theme` 事件中的 `tokens`（`bg`、`card`、`fg`、`fg-2`、`muted`、`faint`、`line`、`accent`、`accent-soft`、`accent-fg`、`green`、`red`、`amber`、`font`、`code`，`MAGPIE_TOKENS`）由 `themeTokens` 筛选后，`applyTokens` 设为根元素上的 `--magpie-<键>` 变量。`tokenValue` 只接受不会加载任何资源的值：颜色类的键要求 `CSS.supports("color", 值)` 为真，且不含 `url`、`image`（如 `image-set()`）、`var(`、`env(`、`attr(` 和 `;{}\<>@`；`font` 和 `code` 只接受字体族列表，不能含括号、`;{}\<>@`；超过 300 个字符的值也不接受。不符合的值按缺少这个键处理，之后的主题缺少的键随之删除。配色见下文“页面功能”。`page.css` 中用到这些颜色的纯色背景都写成 `background-color`，不用 `background` 简写。
- 页面单独打开或 Magpie 不答复时，主题和语言跟随浏览器。

### 独立访问和管理密钥

经对外监听打开时，`api` 收到 401 后隐藏 `#app`，显示“需要管理密钥”。输入的密钥保存在 `localStorage` 的 `lamplighter-admin-key` 中，然后重新加载整个页面（`submitKey`），重新加载后的页面读出密钥，以 `Authorization: Bearer <密钥>` 发送。请求没有带密钥时只显示输入框；带了密钥时清除它并显示“管理密钥无效”，不再重新加载。密钥只能含可打印 ASCII 字符（0x20–0x7E，`validKey`），中间可以有空格，首尾空白去掉：浏览器不发送含控制字符或非 ASCII 字符（如中文、emoji）的请求头，请求直接失败，不会收到 401。所以 `submitKey` 不保存这样的密钥，在输入框下提示格式不对；启动时（`begin`）读出的已保存密钥不合格时，不发请求，按密钥无效处理，清除它并显示输入框。请求发出后页面换了密钥（例如本页刚生成了新的管理密钥）时，迟到的 401 不清除新密钥。插件在回应保存新管理密钥的请求（“生成新密钥”，或开启 `web_enabled` 时连带生成的密钥）之前就改用新密钥，所以这个请求进行期间，用旧密钥发出的其他请求收到 401 时不询问密钥、不重新加载（`replacingKey`），否则页面会带着旧密钥重新加载、丢掉新密钥；保存请求本身收到 401 时照常询问。保存成功后，带密钥访问的页面改用新密钥（`patchConfig` 调用 `useKey`）。页面一旦用某把密钥读到了状态和配置（`pagePrepared`，在 `preparePage` 开头设置），就不再在原页面上换密钥：之后再收到 401（例如密钥在别处被替换），不论页面是否已经显示，`askForKey` 都取消进行中的加载、隐藏 `#app` 并重新加载整个页面（`location.reload()`），旧密钥还在进行的请求、打码状态、页面状态和历史缓存随旧页面一起作废。重新加载前不清除保存的密钥，重新加载后的页面用它请求时收到 401，这时它还没读到任何内容，按上面的流程清除密钥并显示“管理密钥无效”；另一个标签页已保存了新密钥时，重新加载后直接使用它。只有还没读到内容的页面才显示输入框，所以 `localStorage` 不可用、无法靠重新加载带上密钥时，`submitKey` 直接在当前页面用输入的密钥加载，不会带进旧密钥的状态；这样的页面在重新加载后不带密钥，只显示输入框。

### 页面功能

设置通过 `PATCH /api/config` 自动保存：开关和勾选框的 `change` 事件触发保存，文本和数字在失焦或按回车时保存，每次只提交改动字段所在的顶层键；三档提醒阈值校验 `notice ≥ low ≥ critical` 后一起提交。`bark_url` 去掉尾部斜线，空的对外监听地址按后端默认值保存，避免已应用判断与后端规整结果不一致。该接口整体替换顶层键，所以 `ignition`、`providers`、`recovery_notify` 等对象以已保存的对象为基础整体提交。保存依次进行，后一次以前一次写入的配置为基础；数字不满足输入框的范围或步长时不保存；同一顶层键中其他不合格的数字框也不随之提交，保留已保存的值和草稿，三档提醒阈值要三个框都合格才提交。清空数字框时恢复已保存的值并清除旧报错。清空一档阈值时，若另外两档还有未保存的改动，页面重新校验并一起保存三档阈值；仍不合格时提示当前原因。页面的请求都使用相对路径（`api/…`），所以页面在自己监听的根路径和 Magpie 页面服务的反向代理后面都能工作。

浏览器会把为本站保存的密码（通常是管理密钥）填进密码输入框。输入框没有焦点时由浏览器填入（匹配 `:autofill` 或 `:-webkit-autofill`）的值来自页面加载时的自动填入，不保存也不提示，输入框恢复为已保存的值。`autocomplete="off"` 对密码框不起作用，`new-password` 会让 Chrome 提示生成强密码，所以都不使用。

“时区”区编辑配置中的 `timezone`（IANA 名称），点火时间、通知和页面中的时间按它计算，不依赖服务器的时区（Magpie 的 Docker 镜像为 UTC）。输入框的 `datalist` 选项取自 `Intl.supportedValuesOf("timeZone")`，浏览器不支持时没有选项，只能手填；名称由插件在保存时校验，无效时 `PATCH /api/config` 返回 400，页面按其他设置的保存失败显示错误。`GET /api/config` 中没有 `timezone` 或为空时，`renderTimezone` 在输入框中预填浏览器的时区（`Intl.DateTimeFormat().resolvedOptions().timeZone`），并显示“尚未保存”和“保存”按钮；页面不自动保存这个值，用户修改输入框或点“保存”后才写入。配置用 `timezone_offset_hours` 设定了时区、插件正在使用它（状态中的时区已设置）时，不预填也不提示。正在编辑、有草稿或保存失败的输入框不预填。状态接口的 `timezone` 为空或为 `Local`（配置没有设置时区，插件使用进程的时区）时，页面中的时间按浏览器的时区显示（`offsetSeconds` 取各时刻浏览器的偏移），“额度”视图顶部的 `#zone-notice` 提示尚未设置时区、点火和通知按服务器的时区（`utc_offset_seconds`）计算，并有按钮跳到“时区”区；“时区”区的说明也写明这一点。设置了时区时按这个时区在各时刻的偏移显示（`offsetSeconds` 用 `Intl.DateTimeFormat` 按时区名算出），所以跨夏令时的时间（如下一个点火时刻的重试）按那时的钟点显示；浏览器不认识这个时区名时按 `utc_offset_seconds`（现在的偏移）显示。显示用的时区（`zoneKey`：时区名和偏移，没有设置时为浏览器的时区）在某次状态中变化时（包括从未设置变为已设置），`renderZoneChange` 用已加载的历史重画图表，不重新请求历史；鼠标在图表上时等移开再重画。截图复制的是页面当前的图表，所以随之更新。时区和自动点火开关以 `GET /api/config` 中保存的值为准，文件中没有这一项时取 `status.config` 中插件实际使用的值，页面不假设默认值。点火开关旁提示开启前先设置时区，并在 Magpie 中关闭预热（见“Magpie 的预热”）。`offsetSeconds` 按时区名缓存 `Intl.DateTimeFormat`，浏览器不认识的时区名也只尝试一次，之后按每份状态中的 `utc_offset_seconds` 换算。

`webhook.headers` 和 `webhook.success_json` 在页面上以文本编辑（每行一个 `名称: 值`、JSON 对象），无法解析时不保存。状态接口只返回 webhook 的地址、请求头和请求体是否已设置，页面从 `GET /api/config` 读取原值填入表单。

保存失败时保留输入草稿；普通设置通过 `settingsDirty`、账号字段通过 `accountDirty` 避免回填覆盖草稿。`captureIntent` 在变更事件发生时保存字段值及各控件的 `settingsEdit` 编辑代次，队列中的 `buildPatch` 按这份意图构造补丁并记录实际提交的控件。配置确认后，`refillSaved` 清理本次实际提交、代次仍匹配且没有独立失败标记的控件草稿，再回填有效值。同一顶层键内其他控件的后续保存不阻止这项清理；后续编辑的草稿、无法解析或未提交的字段仍保留。单选组共享编辑代次并作为整体确认；组内仍有草稿或失败时跳过整组回填，避免设置某个单选框时间接覆盖较新的选择。`claimState` 按项设置 `owner`，后续状态通过绑定该所有权的 `say` 更新。任何 `input` 事件都会推进编辑代次、撤销旧 `owner` 并清除该项的普通进度，未解决的失败仍保留。旧请求继续完成并等待自己的令牌，但不能用迟到的响应更新新输入的结果。

每次保存携带新的 `config_token`（只含页面状态键的保存除外，见“页面状态”），它是可为空的字符串，不是密钥，不参与配置校验和运行时行为。`status.config` 表示最近接收的有效配置；顶层 `config_applied_token` 表示引擎后台循环已经确认并完成运行时应用、且插件已执行完 `mcp.Configure` 的同一份配置。只修改 MCP 或其他非运行时字段也需要后台循环确认；MCP 监听成功、停用或绑定失败并记录 `mcp.error` 均算完成配置执行，监听是否可用仍读取 `mcp.running` 和 `mcp.error`。解析失败的配置不保存，保留上一令牌；程序重启后从 `config.json` 读回同一令牌，无需持久化计数器。插件以实例内接收序号协调两项确认，读取管理状态时持有生命周期锁，避免跨配置拼接状态。页面每次 PATCH 插件配置都用 `crypto.getRandomValues` 生成 8 字节随机数，以 16 位十六进制字符串作为令牌；设置、权重和卡片顺序等写入共用 `patchConfig`。保存后显示“已保存，等待生效”，等待期间轮询状态；轮询在前一次请求结束后间隔 1 秒发起，单次请求通过 `AbortController` 设置 4 秒超时。`config_applied_token` 与本次令牌相等，或等于本页之后一次保存的令牌时，本次保存显示“已生效”；`whenApplied` 为每次等待设置独立的 15 秒截止计时器，状态请求挂起也会按时结束等待、移除等待项并显示“未确认生效”；截止后到达的令牌不改变已结束的等待结果。脱敏占位和 `mcp_key_set` 不用于确认密钥替换。MCP 配置确认后继续结合 `status.mcp.running` 和 `status.mcp.error` 显示服务状态及错误。测试推送先等待未完成的保存，再按相同令牌规则最多等待 15 秒；确认后发送，超时则显示“配置尚未生效，未发送测试”，不调用测试接口。

“设置”视图“账号”区的“名称”输入框把整个 `account_names` 对象（以 pin 为键）通过配置接口保存，留空则删除这个账号的名称，账号重新显示 Magpie 中的名称；然后调用 `refresh` 查询这个账号，使状态立即带上新名称。额度查询失败不影响改名，只是不更新页面，所以 `refresh` 的结果不作为改名的结果显示。每个账号行都有“权重”输入框，同一服务只有一个账号时它用 `visibility: hidden` 隐藏并禁用，只用来占位，使各行的输入框对齐；有多个账号时显示：输入大于 0 的数字后，页面把整个 `account_weights` 对象保存，留空则删除这个账号的权重，并立即按新值重画；`config.Parse` 丢弃不大于 0 或无穷大的权重。名称和权重在离开输入框或按回车时通过保存队列提交。名称、权重及排序分别持有保存结果和提示所有权，在“账号”标题右侧汇总显示；字段保存失败时保留输入草稿。账号行按 pin 复用 DOM，刷新、排序和较早保存的响应保留正在编辑的输入及焦点。保存结果按稳定的账号字段键保留，与当前 DOM 绑定分开；监控关闭再开启导致账号行重建时，`saveEntry` 重新绑定控件并恢复失败标记、草稿和待保存计数。排队中的账号保存通过当前绑定完成更新。

页顶、卡片区标题栏和曲线详情标题栏的眼睛按钮共用一个打码开关，状态存在配置的 `mask_accounts` 中（见“页面状态”）。配置晚于脚本加载到达，所以读到有效配置之前，`#app` 保持隐藏，`renderStatus` 和 `renderChart` 也不画任何内容（`contentReady`）；读到后先把打码应用到根元素，再显示 `#app` 并在同一段同步代码中画出内容：打码时不会先露出账号名再模糊，不打码时也不会先模糊一下。`loadPage` 同一时间只运行一轮，锁（`pageLoad`）保持到这一轮结束：先读状态和配置，每个请求最长 15 秒（`LOAD_TIMEOUT`），其中一个失败时取消另一个；两个都成功后，`preparePage` 在 `#app` 仍隐藏时写入状态和配置、应用打码并恢复图表状态（`restoreChartState`，可能要先读一次历史，见“额度图表”的“记住选择”），完成后 `showPage` 才显示页面，再加载第一张图；之后的历史不占用锁。收到 401 时，`askForKey` 取消进行中的一轮（`cancelLoad`），这一轮结束时不改动页面。配置必须是 JSON 对象：`api` 对内容不是 JSON 的成功响应（例如反向代理返回的登录页）和 `null` 报错，`loadConfig` 拒绝数组，这些都按读取失败处理，不解除门禁。等待期间，与“需要管理密钥”卡片同样样式的 `#load-section` 显示“加载中…”，300 毫秒（`LOAD_CARD_DELAY`）后才出现，配置很快到达时不闪现；失败时显示原因和“重试”按钮。之后每 30 秒、以及在 Magpie 中回到页面时（`visibility` 事件），只要还没有读到有效配置就再试一次。经对外监听打开、还没输入管理密钥时读不到配置，页面也就不显示账号。读到状态和配置之后收到 401 时重新加载整个页面，见“独立访问和管理密钥”。HTML 中的账号标识及“账号”区的输入框使用 `.account-sensitive` 和 CSS `blur`，SVG 图表文字使用模糊滤镜；敏感标识集合同时读取当前账号（含名称 `note` 的第一行，标题只带截短的名称）、事件标签和历史系列的标签和 pin（`auth_index`），事件标签包含改名及删除后仍保留的名称；服务名和额度组的来源标签不算敏感。由服务名或来源标签加账号后缀组成的名称（如 `Claude#rk`、`Claude / GPT#main`）只把后缀（`#rk`）纳入敏感集合，所以打码时服务名照常显示、只模糊后缀，例如有多个额度组的 Claude 账号在数据表和详情标题中的“Claude#rk”。管理历史只返回引擎认识的额度组的系列（见“数据”），系列的服务、`label` 和 `source_label` 取自引擎的额度组；主动查询为只在 `state.json` 中有记录的额度组补出的空组（见“被动数据”）没有来源标签，`source_label` 为空，`label` 只有账号后缀。状态接口和历史接口分别读取，状态中还没有这个账号时，系列的 `label` 与 `source_label` 不同就按上述规则纳入敏感集合。详情截图保留相同的模糊状态。事件标签整体标为敏感，详情中的标签、错误摘要（`params.summary`，没有时为页面提炼的一行，见下文“事件列表”）和错误原文（`params.error`）也整体标为敏感。以下事件的详情整段标为敏感：`error` 事件；事件本身没有 `params`、也没有存储的 `label` 的旧事件（不看由 `group` 推出的标签）；没有 `params` 且为失败或警告样式的旧事件（`ignite_failed`、`ignite_paused`、`notify_failed`、`error`、`model_refused`、`cooldown_stale`、`plan_change`、`exhausted`，以及未知类型中级别为 error 或 warn 的），因为这些原文可能提到已删除或改名的账号，按当前账号名替换遮不住。旧的成功类事件和带 `params` 的事件仍只遮住账号名和错误原文。概览及详情的点火悬停提示沿用相同规则。打码时省略含账号名的 `title` 提示，以及事件行的推送标记和事件详情的悬停提示，无障碍标签使用账号序号；清空名称等确认对话框保留原文。此开关不改变接口数据或 DOM 中的原始文本。`accountSecrets` 缓存打码名单。修改服务、账号、状态事件、历史事件或历史系列时须替换相应数组，不能只改数组元素，否则打码名单可能漏掉新名称。

额度页按插件页面的可用宽度布局。账号卡片按每列至少 296 px、列间距 12 px 排列，不足一列时用满可用宽度。卡片头部显示服务标签（含非默认权重）、邮箱和套餐。每个额度组下面显示读取来源和时间，最后一个组的这行与“刷新”和相机按钮共用卡片底栏。按钮区带有 `.no-snapshot`，导出的图片不含按钮。

“自动点火”显示点火时刻和时区，调度说明收在“点火规则”中。插件页面宽度不超过 940 px 时，表格的每一行按额度组排成列表项，模型、状态和“立即点火”按钮保持可见。三个时间单元格用 `data-label` 显示列名。日期按页面显示时区的日历日判断是否为今天或明天，其他日期显示月日。

卡片、卡片区和曲线详情图的相机按钮调用 `snapshotPng`，克隆目标节点并移除 `.no-snapshot` 操作按钮，将当前样式、主题和模糊状态通过 SVG `foreignObject` 绘制到 canvas（根元素上 Magpie 的 `--magpie-*` 变量随 `style` 属性写到图片的根元素上，图表的颜色在绘制时已解析为具体颜色），按设备像素比生成 PNG，再通过 `ClipboardItem` 写入剪贴板。曲线详情图的截图对象是 `#chart-detail-wrap`，标题行和图表在这个容器里。截图外框的内边距、背景及静态样式统一定义在 `page.css` 的 `.snapshot-frame` 规则中，离屏测量和 SVG 导出使用同一份样式。过程不加载页面外资源，避免 canvas 被跨源内容污染；动画、过渡和悬停样式不参与截图。在 Magpie 中（`magpie.ready`），PNG 交给 Magpie 的 `image.copy`，由 Magpie 写入系统剪贴板，在 `magpie web` 中由浏览器窗口复制。没有 Magpie 时通过 `ClipboardItem` 写入剪贴板，只在沙箱外的安全上下文中、浏览器支持图片剪贴板时启用按钮，复制仍受浏览器权限限制。

顶部的“额度 | 设置”切换两个独立视图，所选视图保存在浏览器的 `localStorage` 中（`lamplighter-view`），沙箱中不保存。“设置”视图依次显示时区、账号、服务、自动点火、通知渠道、提醒规则和高级。“自动点火”区的两个时刻下方列出点火时刻和所用的时区（`renderIgnitionSlots`）：时刻由 `ignitionSlots` 按 `ignite.Schedule.daySlots` 的规则算出，随输入即时更新，不等保存；输入框为空或不是整数时用生效的值，超出 0～23 时像 `config.Parse` 一样夹到范围内；没有设置时区时写服务器时区及其偏移，与“时区”区的说明相同。重置后延迟、失败重试间隔和临时错误上限放在这一区折叠的“高级”中，保存结果仍显示在区块标题旁。

`saveHost` 将普通设置的保存结果定位到 `.settings-section > .card-title`，高级设置定位到各自 `fieldset > legend`，每处只包含一个 `.save-state`。标题中的文字用子元素承载，切换语言时保留状态节点，`saveText` 按当前语言显示本地状态文案，上游错误原文保持不变。每个标题通过 `saveEntries` 按项保存状态、控件和独立所有权；没有失败时按保存发起顺序显示最近一次进度，较早保存的迟到确认不能覆盖较新的进度。失败独立保留到该项重新写入成功，其他项成功和输入事件不能清除；多项失败时显示最近的失败原因与其余数量。失败控件带 `aria-invalid="true"`，边框使用 `--error-color`；单选框和勾选框使用同色外框。标题及 legend 保持固定行高，失败摘要、原因、计数通过 `data-save-part` 分开渲染。桌面端摘要及原因单行省略，失败数量单独保留；宽度不超过 640 px 时隐藏字段摘要与原因，只显示“保存失败”和失败数量，正常进度仍可单行显示。标题文字可以省略，为失败标识及数量保留空间。“额度图表”的两个开关不经 `saveField`，与它们记下的状态在同一个请求中保存（`saveChartSwitch`），在这一栏的 legend 显示“保存中”和“已保存”或失败；开关开启期间页面静默写入的 `chart_view`、`chart_expanded` 保存失败时，作为单独的一项（`saveEntry` 的第三个参数，以状态的键为键）显示在同一个 legend，与开关共用勾选框的失败标记，见“页面状态”。测试推送的结果仍由按钮旁的 `#test-results` 显示；复制操作通过 toast 提示结果。

**页面状态**：`remember_chart_filters`、`remember_chart_expanded`、`chart_view`、`chart_expanded`、`mask_accounts`、`events_show_5h_resets` 和 `mcp_public_url` 只有页面使用，插件不使用。服务端把只含这些键的 `PATCH /api/config` 只写入文件，不应用（见“HTTP 接口”）：应用会唤醒后台循环，多一次无用的唤醒和点火检查（自动点火只在当前时间不早于计划的发送时间时发出，唤醒不会让它提前）；`config_applied_token` 也会前进，测试推送等待的令牌可能被别的设备的偏好保存打乱。页面的 `patchConfig` 用 `PAGE_STATE_KEYS`（与 `config.IsPageState` 相同）判断，这样的补丁不带 `config_token`，以 `PATCH` 成功为保存完成，不等待生效，`showApplied` 收到空令牌时直接显示“已保存”。`writePageState` 按组写入：每个状态键一组，图表的开关和它记下的状态同组。每组同一时间只发一个 `PATCH`，进行期间的改动合并进下一个补丁，同一键后写的值覆盖先写的，所以改动按发生的顺序保存，最后一次的值就是文件中的结果；`false` 和空列表写成 `null`，删除这个键，`config.json` 中只留与默认值不同的键。保存成功后，`patchConfig` 用 `PATCH` 返回的配置更新 `rawConfig` 中这次补丁的键（`keepSaved`，返回值不是配置时用发出的值），所有设置的保存都是这样，所以保存后回填的字段显示保存的值（如去掉首尾空白的对外地址），不等之后的 `GET`；保存期间又改过的字段不回填。保存的结果只取决于 `PATCH`：之后重新读取配置（`rereadConfig`）失败时，这次保存仍算成功，下一次读取再更新 `rawConfig`。不带开关的写入保存失败时，连续失败中的第一次弹出 toast；`chart_view` 和 `chart_expanded` 的失败还保留在“额度图表”legend 中对应开关的那一项，下次保存成功时清除（`pageStateSaved`）。页面只用读到的第一份有效配置恢复这些状态（`restorePageState`、`restoreChartState`），开关的勾选也取自同一份配置，之后的 `loadConfig` 不再覆盖页面上的值，以免正在写入的值被旧的配置改回。读到这份配置之前 `#app` 是隐藏的，用户无法改动这些选择，所以恢复时不需要合并早先的改动。

“设置”视图的“账号”区通过手柄支持一维拖动排序，以账号 pin 列表整体保存 `account_order`；页面在后端排序基础上按最新保存的列表重排，使卡片和图表立即响应顺序变化。拖动使用 Pointer Events，手柄设置 `touch-action: none`；固定定位的不可交互副本跟随指针，副本使用卡片的圆角、边框和背景并保留浮动阴影，原行隐藏内容并显示同样圆角的虚线边框作为占位。命中判断使用各行不含变换的布局中线，其他行以 180 毫秒的 FLIP 动画让位。松手时副本滑至占位行后保存，保存状态显示在“账号”标题旁；按 Esc 或收到 `pointercancel` 时恢复原顺序，不保存。拖动及落定期间推迟账号重绘，系统要求减少动态效果时跳过动画。

“高级”中的“对外访问”设置 `public_listen`、`web_enabled` 和 `admin_key`，状态读取 `status.public`（`listen`、`running`、`error`、`web`、`mcp`，`publicState`）；状态接口没有这个字段时退回读取 `status.mcp` 的 `listen`、`running` 和 `error`。开启 `web_enabled` 时没有管理密钥，页面用 `crypto.getRandomValues` 生成 32 字节随机数，以 `lladm_` 加 base64url 编码与开关一起保存；“生成新密钥”确认后替换它。“MCP”设置 `mcp_enabled` 和 `mcp_key`，监听状态读取 `status.mcp`；开启时没有有效密钥，同样生成 `llmcp_` 开头的密钥一起保存。两种密钥打码显示，可以显示和复制。保存这些字段后，对外监听的错误（`status.public.error`，没有 `status.public` 时为 `status.mcp.error`）显示为保存失败，页顶也显示提示。“对外地址（可选）”是普通设置，存在 `mcp_public_url` 中，与其他文本设置一样在离开输入框或按回车时保存，保存结果显示在“MCP”legend，留空则删除这个键；它属于页面状态，保存后显示“已保存”，不等待生效，也不把对外监听的错误显示为保存失败。地址只接受 http 或 https 地址：没写协议时按 `https://` 处理，形式为 `http(s)://主机[:端口][/路径]`，主机名由 ASCII 字母、数字和 `-` 组成的段以 `.` 连接，不支持方括号中的 IPv6 地址，端口不大于 65535；路径只含可打印 ASCII 字符（0x21–0x7E），不能含 `?`、`#` 或 `\`。页面保存前用 `publicUrl` 检查，服务端用 `config.Config.MCPPublicURLValid` 再查一次。两边不用 URL 解析器，直接用同一条正则表达式（`publicURLForm`、`PUBLIC_URL_FORM`）检查原始字符串，去掉的首尾空白也相同（`strings.TrimSpace` 的字符集），并用同一张用例表 `internal/config/testdata/public_urls.json` 测试；无效时显示保存失败，不发请求。客户端配置中的地址取这个输入框中的值（输入时立即更新），去掉路径末尾的 `/` 和 `/mcp` 后再接上 `/mcp`，只处理路径，所以主机名本身是 `mcp` 时（如 `mcp`、`mcp/`）得到 `https://mcp/mcp`；无效或为空时取对外监听地址。Claude Code 和 mcp-remote 的命令中，地址和请求头参数都按 POSIX shell 单引号规则转义（`shellQuote`，`'` 写成 `'\''`）；通用 JSON 由 `JSON.stringify` 生成。

`status.magpie_warmup` 列出 Lamplighter 会点火、Magpie 也开启了预热的账号 pin（见“Magpie 的预热”），字段缺失时按空数组处理。列表非空时页顶提示这些账号需要在 Magpie 中关闭预热，以免与自动点火重复点火。账号按页面上的名称显示（`warmupAccounts`）：服务名加名称（`note`）或邮箱；状态中没有这个账号时显示 `account_names` 中的名称，再没有时显示 pin。每个名称单独标为敏感（`warmupNotice`），打码时一并模糊。

页面标题旁的 logo 是 `internal/web/logo.png`，即 `assets/logo.png` 缩小到 64 × 64 像素（页面显示 30 px 的 2 倍左右）。它经 `go:embed` 内嵌，`web.Page` 把 `page.html` 中的 `/*LOGO*/` 替换为 data: URI，页面不从网络加载图片，也不需要单独的路由。更换 `assets/logo.png` 时同步重新生成这个文件。Bark 通知的默认图标（`bark_icon`）仍指向仓库中的 `assets/logo.png`。

图表和重置的筛选按钮（`.segmented`）和设置中的三选一开关（`.mode-switch`）共用一套滑块：`page.js` 的 `placeThumb` 测量选中项的位置和尺寸（取不含缩放的小数值），写入滑块的 CSS 变量。各选项宽度不同，所以按测量值定位。用户点选时滑块带回弹滑过去并挤压一下；其他情况直接定位：代码改变选中项时（如首次填入设置、恢复筛选条件）直接调用 `placeThumb`，切换语言、窗口尺寸变化和从隐藏变为可见时由监听控件及其选项尺寸的 `ResizeObserver` 调用。时间范围按钮只在切换额度窗口或语言时重建，点选时原地更新 `aria-pressed`，滑块才能滑动。点击已选中的按钮不改变选择；图表读取失败时，这样的点击会重新读取。系统设置减少动态效果时，`prefers-reduced-motion` 规则关闭这些动画；该规则放在 `page.css` 末尾，以覆盖前面定义的过渡。

页面的界面文案在 `page.js` 的 `I18N` 词典中，中文和英文各一份；`page.html` 中的静态文字用 `data-i18n`（以及 `data-i18n-placeholder`、`data-i18n-title`、`data-i18n-aria-label`）标出词条，其中的中文原文只在脚本应用语言前显示。语言跟随 Magpie（hello 答复和 `theme` 事件中的 `lang`，如 `zh`、`zh-TW`、`en`），单独打开时跟随浏览器语言（`navigator.languages[0]`）并监听 `languagechange`；`zh` 开头的显示中文，其余显示英文（`pageLanguage`）。状态接口的 `language` 与页面语言不同时，页面调用 `POST .../language` 上报，失败时在下一次刷新状态时重试。

Antigravity 的额度卡片和刷新提示用 `agyQuotaHint` 识别 agy-cli 的 `servedIneligible` 错误：`agy usage` 拒绝查询，但 `agy acp` 能识别套餐。页面按当前语言提示查询被拒绝不代表无法聊天，不探测聊天是否可用。匹配只用套餐名之前的文字，因为刷新结果和卡片的错误可能在不同位置截断。同一次刷新中两处相同的拒绝提示只显示一次，其他错误保留。未打码时，悬停在卡片提示上可查看状态接口返回的错误原文。

额度组没有窗口而带 `limit_notices` 时，`groupLimits` 把每个模型转成一行交给 `quotaRow`：名称为模型名，剩余为 0%，时间写“预计恢复 …”，额度条为虚线框（`.bar-limited`），下方注明“来自 Magpie 限额记录，仅限所列模型”，不显示来源标签和读取时间。同一模型有多条时取最晚的恢复时间，各行按恢复时间从早到晚排列。这些行不写回 `status`，图表和合计不会用到。卡片显示记录时，拒绝提示只写“额度查询被拒绝”。记录到期时 `watchLimits` 的定时器重画卡片，不等下一次状态，卡片恢复原来的提示。额度组被隐藏时不显示其中的记录，卡片和错误提示仍保留。

事件文字由页面按事件的 `params` 用当前语言拼出（见下文“数据”）。没有 `params` 的旧事件显示存下的中文原文。事件中的上游错误原文和推送标题不翻译：推送标题本来就是按通知语言生成的。

事件列表的规则：

- **推送标记**：`notify` 和 `notify_failed` 事件按 `params.notify_kind` 挂到触发它的事件行尾，显示“已推送”或“推送失败”，悬停显示推送标题。对应关系（`NOTIFY_TRIGGERS`）：`recovery` 对应 `reset`，`circuit` 对应 `ignite_paused`，`cooldown` 对应 `cooldown_stale`，`plan` 对应 `plan_change`，`credential`、`suspended`、`rate_limited` 对应 `credential_invalid`，`credential_ok` 对应 `credential_restored`，`codex_reset` 对应 `codex_reset`，`agy_reset` 对应 `agy_reset`。推送与触发事件的时间差有范围限制（`NOTIFY_LAG`）：重置信号（`codex_reset`、`agy_reset`）以外的种类为触发事件之后 70 分钟内，因为发送失败的推送会随之后的轮询重试最长 1 小时；重置信号为前后 5 分钟内，因为引擎先发送推送，再记录同名事件。触发事件还须属于同一额度组：两边都有 `group` 时比较 `group`，否则比较标签；重置信号不属于任何账号，要求两边都没有 `group`。有多个候选时挂到时间最近的一条。`recovery` 带 `windows` 时按窗口 ID 匹配，每个窗口挂最近的一条；不带时挂最近的一条及其 60 秒内的同组重置。候选是已并入凭证问题行的 `ignite_paused` 时（见“凭证问题”），推送挂在那一行。`quota`、`reminder` 和找不到触发事件的推送单独成行；单独成行的重置信号推送本身没有标签，标签列显示网站名（`RESET_SITES`）。没有 `notify_kind` 的旧事件按标题推断种类（`notifyKind`）。
- **5 小时重置**：`reset` 事件中 5 小时窗口的默认隐藏（连同挂在上面的推送），开关状态存在配置的 `events_show_5h_resets` 中（见“页面状态”）。窗口种类取 `params.kind`，旧事件按窗口 ID 推断。耗尽事件总是显示。
- **错误**：列表显示错误摘要：优先用 `params.summary`，否则由 `errorSummary` 提炼（JSON 之前的文字，加上 JSON 中的 HTTP 状态码 · reason · message；解析不出时取第一行），超过 160 个字符（`ERROR_CHARS`）截断；完整原文在悬停提示中。手动点火失败（`manual` 为 `1`）只显示摘要，不显示重试时间。`ignite_paused` 没有 `until` 时，`reason` 为 `auth` 或 `suspended` 显示“暂停，等待更新凭证”或“暂停，账号已停用”加摘要，其余只显示摘要。
- **凭证问题**：`credential_invalid` 按 `reason` 显示凭证失效、账号停用、被限流三种徽标。同一额度组前后 60 秒内（`PAUSE_PAIR`）的 `ignite_paused` 并入时间最近的 `credential_invalid` 那一行，不单独显示。`source` 为 `ignite` 或并入了暂停时，详情是摘要后加“· 点火已暂停”，有 `until`（取凭证事件的，没有时取并入的暂停的）时改为“· 点火暂停到 时间”；其余情况下，限流且有 `until` 时加“· 限流到 时间”。悬停提示每项一行，依次为“HTTP 状态码 · code · summary”（缺少的部分省略）、`appeal_url`（有才写）、并入的暂停事件的 `params.error` 原文（有才写）；查询发现、没有并入暂停的 `credential_invalid` 只有前两项。打码时不显示悬停提示。`appeal_url` 是 http 或 https 地址时显示申诉链接，打开方式见上文“运行环境”。
- **日期和列宽**：事件经过筛选和条数限制后，按页面显示时区的日期分组。各行用 CSS subgrid 对齐，时间列只显示时分。插件页面宽度不超过 800 px 时，时间、类型和额度组排在第一行，详情和推送标记排在下面。宽屏下四列并排，额度组一列最多占 220 px，名称和详情都可以换行。
- **额度组名称**：一个账号有多个额度组时（`sharedGroups`，如 Antigravity 的 Gemini 和 Claude / GPT，或报告了 Fable 的 Claude 账号），这些额度组的名称只说明模型，“Claude / GPT”容易被当成 Claude 账号，所以图表各行、合计行、数据表、自动点火表和事件的标签列在前面加上服务名（如“Antigravity · Claude / GPT”）。Antigravity 的额度组没有读数，只出现在自动点火表和事件中。这些标题都由 `groupName` 生成（事件和点火表经 `groupTitle` 按额度组的键查找服务），它同时给出窄屏用的短前缀；标签已经是服务名本身或以“服务名#”开头时不加，所以有多个额度组的 Claude 账号，主额度组显示为“Claude”而不是“Claude · Claude”，另一个显示为“Claude · Fable”。账号卡片中额度组在服务标签下方，不加。后端和 MCP 的标签不变。概览图的名称区域放不下时（`fitName` 用画布按行名的字体测量文字宽度，没有画布时按字数估算；`textMeasure` 每次重画只读一次字体，字号或字重变化时才重设画布的字体），改用服务的短名（`serviceShort`，Antigravity 为 `AG`，如“AG · Claude / GPT”，合计行相同），仍放不下时截断额度组名的末尾，服务的短名始终在前面。额度组名没有长度上限（Antigravity 未知的额度组名照原样保留），所以截断用二分查找截取位置，n 个字符约测量 log2(n) 次；查找假定前缀越长越宽，实际字体中如此。最后再测一次候选的宽度确认放得下，放不下时再缩短。截断位置落在字素之间（`graphemes`，用 `Intl.Segmenter`，浏览器不支持时按码位），带组合音标的字母和 ZWJ 组合的表情不会被切开。事件中只有额度组的事件加服务名（`eventTitle`）：凭证事件（`credential_invalid`、`credential_restored`）和它们的推送（`notify_kind` 为 `credential`、`suspended`、`rate_limited`、`credential_ok`）的标签是账号的标签（如 `Antigravity#名称`），`group` 只用于找到账号，不加。

页面的颜色和字体跟随 Magpie：`page.css` 的基础变量（`--bg`、`--card`、`--fg`、`--fg-2`、`--muted`、`--faint`、`--line`、`--accent`、`--accent-soft`、`--accent-fg`、`--green`、`--red`、`--amber`、`--font`、`--font-mono`）取 `var(--magpie-<键>, 后备值)`，后备值是 Magpie 默认主题的浅色和深色取值，页面单独打开时使用；背景、卡片、文字层级、边框、强调色、按钮和输入框的变量由基础变量派生，成功、失败、警告色由 `green`、`red`、`amber` 派生。派生用到 `color-mix()` 的变量先在 `:root` 和 `:root[data-theme="dark"]` 中写出由 Magpie 默认主题算出的静态颜色，再在 `@supports (color: color-mix(in srgb, red, blue))` 中改为由基础变量混合；不支持 `color-mix()` 的浏览器（如 Safari 16.1）使用静态颜色，这时 Magpie 发来的自定义颜色只影响基础变量本身。小字不直接使用 `green`、`red`、`amber`：Magpie 浅色主题的这几种颜色在浅色底上只有 3.2:1 到 4.3:1，所以徽章、“被动”标签、保存状态、错误文字、详情图的差值等使用 `--success-text`、`--failure-text`、`--amber-text`，浅色主题中分别是 `green` 62%、`red` 72%、`amber` 80% 与正文颜色的混合，深色主题中直接用 `green`、`red`、`amber`；按 Magpie 默认主题计算，两种主题中这些文字在卡片、页面背景及其浅色底上都不低于 4.5:1。语义色本身用于图标、图线和色块。分段控件仿照 Magpie：比卡片深一级的轨道，选中项是浮起的滑块，文字用正文颜色。图表的 SVG 属性经 `cssVar` 读取变量，含 `color-mix()` 的值通过隐藏元素解析为具体颜色并缓存，主题变化时清空缓存。隐藏元素放在颜色为 `PROBE_SENTINEL` 的父元素中：浏览器不接受这个值（赋值后 `style.color` 为空，或计算结果是从父元素继承的颜色）时算作解析失败，改用同名的 `<变量>-static`（如 `--chart-lane-static`），没有时用正文颜色。额度五档和各服务徽章保留自己的语义色（浅色、深色各一套，徽章背景是文字色与卡片色的混合，文字与背景不低于 4.5:1），满额为蓝色，与高的绿色区分。额度条和图表通过 `quotaLevel` 共用满、高、中、低、空五档颜色：原始值接近 100% 为满、接近 0% 为空（`LEVEL_EPSILON` 为 `1e-6`，容纳加权平均的浮点误差）；中间按前两档提醒阈值划分（默认 >50% 为高，>20% 为中，其余为低），满额和耗尽有独立颜色。判断先于显示值取整，因此 99.6% 不使用满额颜色；中、低的分界与通知标题的 🟡、🟠 一致，遥测数字使用等宽字体。主题跟随 Magpie 的 `dark`，单独打开时跟随浏览器的 `prefers-color-scheme` 并监听其变化（`pageTheme`）；深色时根元素带 `data-theme="dark"`。

额度变化图表的数据处理都在页面中完成：

- **时间轴**：1、3 小时和 1、4 天的横轴右端是现在。从 6 小时、8 天起（5 小时额度的 6、12、24、26 小时，7 天额度的 8、15 天、1 个月和 36 天），横轴总长仍等于所选范围，右端是所选行当前窗口的重置时间。合计行取各账号中最早的下一次重置，即行右侧 ↻ 的时间；已经过去的重置时间（窗口还没有重新开启，或之后没有查询到）不算。例如 6 小时显示当前 5 小时窗口和上个窗口的最后 1 小时。`RANGES` 中的 `24h` 既是 5 小时额度的 24 小时，也是 7 天额度的 1 天，只有前者延伸（`extendsAhead`）。历史接口返回到现在为止的范围，页面不画横轴左端之前的部分。切换所选行时整张图平移；时间流逝时横轴不动，窗口重置后右端移到新窗口的重置时间。所选行没有重置时间、重置时间已过（5 小时窗口还没有被新请求开启），或重置时间离现在超过所选范围时，右端是现在。现在之后的部分画成与没有数据处相同的斜纹，不画表示现在的竖线。详情图绘图区的左右两端是实线，与 0% 线相同；刻度离两端不到 4 像素时只标时间，不画刻度虚线，以免与边线并排。概览图和详情图共用这条横轴。刻度间隔先按范围取（如 8 天为 1 天），图表窄到标签会重叠时（每个标签按 5 个字符加间距 `TICK_LABEL_W` 计算），`chartTicks` 从 `TICK_STEPS` 中改用更长的间隔，如窄屏的 8 天图每 2 天一个刻度。刻度按显示时区的本地钟点生成（各时刻用它自己的偏移，`offsetSeconds(t)`）：日刻度在每天的 0 点，跨夏令时切换（那天 23 或 25 小时）不跳日、不重复；小时刻度在整点，切换跳过的钟点没有刻度。例如纽约 2026-03-10 的 4 天图为 03/07、03/08、03/09、03/10。
- **缺数据**：相邻样本间隔超过 3.5 个查询间隔（或接口的分段长度）时视为缺数据（`gapLimit`）。启用被动跳过时，阈值至少为 `passive_skip_max_minutes` 加 1.5 个查询间隔：响应头里没有的窗口（如没在使用的 Fable）在跳过期间只能等下一次主动查询，这段间隔不算缺数据。Magpie 只在账号被使用时更新读数，数值不变的被动读数也不写入历史，所以闲置的账号常有几小时没有样本。
  - **估算线**（`estimateLine`）：`chartRows` 为每个账号生成一条线，由样本和没有近期读数处的估算点组成，所有服务都适用。账号的条带、详情曲线、悬停提示、它所在的合计和详情图右侧的末值都从这条线取值。估算假设同一周期内剩余只会下降，断档中的用量均匀分布。每个样本之后到下一个样本，或最后一个样本之后到现在（历史响应的 `to`）：
    - 中间没有重置、间隔超过缺数据阈值时，从这个样本直线连到下一个样本，估算点不高于前一个值：响应头比主动查询高 1 个百分点的读数不算回升，这时估算点保持前一个值，线从最后一个估算点直线升到这个读数。回升 `RESET_JUMP`（5 个百分点）及以上是时间未知的重置，保持前一个值到下一个样本。最后一个样本之后保持它的值。
    - 中间有重置时（见下文“重置时刻”），不论间隔长短，保持前一个值到第一次重置，从这里到最后一次重置为 100%，再从 100% 直线连到下一个样本；最后一个样本之后保持 100%。下一个样本恰好在重置时刻读到时，它自己开始新周期（见下文“周期起点”），估算保持前一个值到这个样本，即使它比前一个值低。
    - 间隔不超过阈值、中间也没有重置时不估算，曲线照常连接样本。

    用量集中在断档的一端时，真实值可能高于或低于估算值。
  - **重置时刻**（`resetTimes`）：历史的 `resets` 记录预定重置的每次变化（`[样本时刻, 预定重置]`）。一项的重置时刻在它仍是最新一项时到来，即不晚于下一项的样本时刻（最后一项不晚于现在），才算一次重置；恰好等于下一项的时刻也算，例如引擎在重置时刻补写的样本带来下一次重置。重置时间到来前改了（例如推后），旧的时刻不算。长范围分桶后，改动时的样本可能被同一桶中后来的样本替换，`resets` 仍保留这次改动，所以仍按改动后的时间判断。历史接口只在预定重置比前一个样本变化超过 60 秒时记一项（`historyContext`），所以 60 秒以内的改动看不到，估算可能比实际早或晚最多约 60 秒回到 100%；连续多次的小幅变化累计起来也可能超过 60 秒。
  - **提前重置**：`early` 记录[账号实测](#重置排期和历史记录)判定的提前恢复时刻。`estimateLine` 将这些时刻与 `resetTimes` 的到期时刻一起作为周期边界。提前恢复的样本保留实测值，不能用估算的 100% 覆盖。`resets` 仍然只记预定到期时间的变化。
  - **估算点**：估算点是 `[t, 值, 0, 值, 值, 2]`，第 6 项为 `2` 表示该时刻没有读数；只在页面中生成，不写入历史，后端和 MCP 也不使用。补点的时刻：
    - 每次重置的时刻。
    - 间隔超过阈值时，采样间隔（`sampleStep`，查询间隔或接口的分段长度）的整数倍时刻，离两端的样本不到半个采样间隔的不补。断档从历史范围左端之前开始时，这些点从左端前一个采样间隔（`chartRows` 传入的 `from - step`）之后开始；重置时刻的点不受这一限制，可能早于左端，画图时在左端截去。
    - 最后一个样本之后补了以上两种点时，在现在再补一点，作为最后一点。
    - 第一个样本之前、已停用窗口的最后一个样本之后和现在之后不补，这些地方画成斜线纹理（图例“无数据或尚未到来”）。

    估算线在相邻两点之间是直线，规则中的拐点都是点，所以按点画出的线与按时刻取的值一致。
  - **周期起点**：开始新周期的点第 7 项是它的时刻（`isReset`），包括重置时刻的估算点、恰好在重置时刻读到的样本（例如引擎在重置时刻补写的 100%，`renewElapsed`），以及前面没有已知重置、回升 `RESET_JUMP` 及以上的样本。`cycleFloor` 和 `lineParts` 在这些点开始新的周期，所以从 96% 重置这类回升不足 `RESET_JUMP` 的重置，条带和曲线也在重置时刻回到 100%。
  - **取值**（`lineAt`）：在相邻两点之间按直线取值，包括间隔不超过阈值的两个样本之间；下一点开始新周期时（见“周期起点”）保持前一点的值到那一点，线在这里跳变。所以账号的线在两点之间是直线或保持到重置，只在重置处跳变，合计也是（见“多账号合计”）；`lineAt` 的 `before` 参数取某一时刻之前紧挨着的值，画线时用来画出跳变（见“显示”）。样本之后到下一个样本（间隔不超过阈值）、到下一个重置点，或最后一个样本之后的一个阈值内是实测值，在样本时刻和保持处就是这个样本；其他时刻是估算值。一行在某一时刻的值都经 `rowAt` 读取：单账号行是 `lineAt`，合计行是 `pooledAt`。
  - **只用样本的地方**：行的 `points` 是估算线，`floor` 是它的累计最低值；`samples`、`sampleFloor` 只有样本。匀速参考线、延长线的速度（`currentRate`、`cycleRate`，见“延长线”）和数据表的样本数只用样本。5 小时延长线用 `sampleFloor`，只在样本回升 `RESET_JUMP` 及以上时开始新周期，不看已知的重置时刻。若从 96% 重置到 100%，回升不足 5 个百分点，读数降到上一周期的最低值以下之前，5 小时延长线的速度仍按那个最低值计算。7 天延长线直接用 `samples` 的最后一个读数。
  - **显示**：详情图按 `lineParts` 画线：在开始新周期的点，以及值回升 `RESET_JUMP` 及以上处（例如合计中有账号开始有样本）断开，前一段以这一时刻之前紧挨着的值（`rowAt` 的 `before`）结束，后一段从这个点开始；每一处都单独断开，相邻的两次重置不合并。一端是估算值的一段画成透明度 0.7 的实线（`estimatedRuns`、`drawnRuns`），在点之间画直线，不拟合、不平滑；合计的值在一个点上跳变、且旁边一段是估算值时（合计中有账号开始有样本，回升不足 `RESET_JUMP`），先在同一时刻加一个跳变前的点，所以估算段画出竖直的台阶，与悬停的取值一致；除此之外估算段没有台阶，例如一个账号闲置、另一个账号在用时，合计的估算段在相邻两点之间都是直线。两端都是实测值的一段按“平滑”拟合和平滑。画了估算段时图例显示说明（`legend-estimated`，同为透明度 0.7 的实线）。最新一点是估算值时，包括只有部分账号是估算值的合计点，不画延长线（`projection`），曲线末端也不画圆点。概览条带（`drawBand`）不区分实测和估算：估算段与实测段的颜色和透明度相同（用完 `empty` 为 0.95 并带它自带的条纹，其他档为 0.8），同一档的相邻段合成一段，所以条带只显示额度档位；估算值由悬停提示和详情图中透明度 0.7 的估算段标出。没有数据的时段和现在之后仍画斜线纹理。概览图和详情图的悬停提示在估算值后标“（估算）”（`estimated_suffix`），见“悬停”。
- **多账号合计**：同一服务、同一 `source_label` 的多个账号合成一行，取各账号剩余百分比按权重的加权平均值（`pooled`），权重与各账号的额度大小成比例时，这等于总额度的剩余比例。合计行的当前值、曲线和延长线都用加权值；详情图的阴影仍是各账号的最低到最高。选中合计行时，详情图标题行只写账号数（`pooled_note`），阴影的说明放在图例中（`legend-band`，色块与阴影同色同透明度），其他行不显示这一项；标题行在侧栏布局中只占一行，放不下的部分省略，所以不写长句。概览图中合计行的 ▸（展开后为 ▾）在左端 x=4，所有一级行的名字从 x=18 起（`NAME_X`），展开的账号再缩进 16 像素（`NAME_INDENT`），名字可用的宽度（`fitName` 的 `room`）随起点计算。三角所在的左侧 22 像素宽、与行同高的区域（`TOGGLE_W`）点一下即选中该行并切换展开；这个区域盖在整行的点击区域上面，一次点击只触发其中一个。点行的其他位置先选中该行，已选中时再点才切换展开。权重依次取 `account_weights` 中按账号 pin（状态接口中账号的 `name`，与 `auth_index` 相同）设置的值、状态接口中账号的 `default_weight`，都没有时为 1（`accountWeight`）；权重全为 1 时就是简单平均。某个账号没有近期读数时，合计仍计入这个账号，取它的估算线（`lineAt`，见“缺数据”），否则合计会跳到其他账号的平均值，例如另一个账号满额时跳到 100%。合计在各账号估算线的每个点上取点（`pooled`），包括样本、估算点和重置点，值都由 `pooledAt` 给出。所以合计的相邻两点之间，每个账号都是直线或保持到重置（见“缺数据”的“取值”），合计也是，只在重置和有账号开始有样本的点上跳变；详情图按“缺数据”的“显示”画出这些跳变。合计在所有账号的第一个样本之后一直有值，直到现在。合计点的第 6 项为 `0`（各账号都是实测值）、`1`（部分账号是估算值）或 `2`（所有账号都是估算值）。有账号开始新周期时，合计点同样带第 7 项（`isReset`），合计曲线和阴影在这里断开，即使合计只回升 2 个百分点，断开前的一段以重置之前的合计值结束，其他账号在这期间照常下降；两个账号先后重置时断开两次，例如两个 20% 的账号先后重置，合计依次为 20%、60%、100%。合计回升 `RESET_JUMP` 及以上时（例如新账号开始有样本）也断开；阴影的最低或最高值回升 `RESET_JUMP` 及以上时，阴影单独断开。估算值的显示方式见“缺数据”；悬停提示在合计和各账号后分别标“（估算）”，各账号的值与合计按同一时刻计算（见“悬停”）。还没有样本的账号不计入合计曲线，但行的当前值（`last`）按状态接口中的剩余计入它，所以曲线末端是实测值时，右侧的末值（`lineEnd` 这时取 `last`）可能与曲线末端不同。
- **窗口种类与行集合**：标签页和图表行取当前状态中的窗口与所选范围内历史系列的并集，按 `kind` 分到“5 小时额度”和“7 天额度”两个标签页（一个都不知道时两个都显示），默认打开第一个；其他长度的窗口不画进图表。当前窗口没有对应历史系列时，前端补一条空样本行，使用当前剩余和重置时间显示标题，曲线区显示缺数据，不伪造样本。同一额度名下有自己标签的窗口（例如 Claude 的 `7 Day Opus`）单独成行，不与主窗口合并。
- **没有窗口的额度组的标签页**：状态中有没有窗口的额度组（`bareGroups`：读不到的组、Magpie 还没读过的 agy-cli 账号的组；Magpie 不读取额度的账号除外，隐藏的额度组除外）时，5 小时和 7 天两个标签页都提供（`windowKinds`），不看缓存或预取的历史：可读时预取的历史可能是空的（`series=[]`），不能说明这个组没有这个种类。例如账号只报告了 7 天窗口、5 小时窗口读不到且样本都在范围之前时，5 小时标签页仍在，里面有这个账号的行。额度组相对上一次状态有变化时（`noteGroups`：额度组出现或消失，例如服务开启或取消监控、账号新增或删除；或组在可读和读不到之间切换），丢掉全部历史缓存并重新加载当前图表，之后切换的种类重新请求，拿到历史接口为读不到的组给出的系列，已删除账号的系列也不再留在图上。额度组还在、只是不再报告某个窗口时不算变化，这个窗口照常显示为已停用。
- **读不到的账号**：状态中标为读不到（`unread`）的额度组，它的历史系列仍按账号名称显示在所属的行下，不算已停用，即使所选范围内没有样本也列出。曲线停在最后一个样本，之后按“无数据”画；不计入合计（合计行的 `counted` 只含读得到的账号）、合计的匀速参考线和延长线，自己也没有匀速参考线和延长线。同一标签下另有读得到的账号时仍显示合计行，展开后能看到它，名称后标“（读不到）”或“（登录失效）”；没有其他账号时单独成行。同一标签下的账号都读不到、不止一个时，仍合成一行：没有值，按读不到的账号显示（`pooledRow` 的 `unread`），展开后是各账号。合计行名字后的 `×n` 和详情标题的账号数（`pooled_note`）只数读得到的账号（`counted`）；都读不到时不显示 `×n`，详情标题写“n 个账号都读不到额度”（`pooled_unread_note`）。额度卡片中这个额度组显示“读不到”或“登录失效”徽标，原因在账号的错误中。
- **已停用窗口**：引擎仍认识的额度组中，历史系列在当前状态中没有对应窗口（如账号不再报告的窗口、主动查询保留的空额度组的窗口）时，且所选范围内仍有样本，单独显示为“已停用”。该行放在同一额度组的当前行后，不计入合计，不参与剩余最低排序；条带和曲线停在最后一个样本，不画匀速参考线和延长线。最后一个样本移出范围时隐藏；历史接口仍返回这些系列，由前端过滤。引擎已不认识的额度组（不在 `Engine.groups` 中，如账号在 Magpie 中删除或停用、服务取消监控后 `loadCreds` 删去的组）不在管理历史中，不显示，见“数据”。
- **排序**：图表默认跟随卡片顺序，同一额度的合计行使用其第一个当前账号的位置；同一账号内按 `group_order` 排列（Claude、GPT、Gemini、Fable、Claude / GPT，来自 `internal/providers/provider.go` 的 `groupOrder`）。也可按当前剩余从低到高排列。状态接口中账号优先按 `account_order` 中的 pin 排列，未列出的按服务注册顺序、账号后缀排列；不存在的条目忽略，重复条目以第一次为准。同一账号的额度组按额度组注册顺序排列，所以账号卡片上 Gemini 在 Claude / GPT 之前、Claude 在 Fable 之前。
- **记住选择**：`remember_chart_filters` 开启时，页面把所选窗口、排序和每个窗口各自的时间范围存在配置的 `chart_view` 中（`{"window": "5h", "sort": "default", "ranges": {"5h": "6h", "7d": "8d"}}`），打开页面时恢复；5 小时和 7 天的时间范围选项不同，所以分开保存。保存的值不在当前选项中时使用默认值。`remember_chart_expanded` 开启时，展开的合计行按行 id 去掉 `group:` 后的标识存在 `chart_expanded` 中，标识由服务和来源标签组成，如 `["claude|Claude", "antigravity|Claude / GPT"]`，不同服务的同名分组因此可以区分；5 小时和 7 天共用一套。当前图表中没有对应行的标识（例如只在另一个窗口出现的分组）忽略，也不从列表中删除。两个开关读取设置表单中的勾选状态，所以改动在保存前就生效；开关与状态在同一个补丁中保存：开启时写入 `{"remember_chart_filters": true, "chart_view": {…}}`，关闭时两个键都写 `null`，`remember_chart_expanded` 相同；没有展开的分组时也删除 `chart_expanded`。恢复在第一份有效配置到达、设置填好之后，第一次画图之前进行（`restoreChartState`），不会让图表多画一次。保存的窗口（包括图表初始的 5 小时窗口）不在当前账号报告的窗口中时，它仍可能因范围内有历史样本而可选（`windowKinds`），此时先按保存的窗口和范围请求历史（最长 `LOAD_TIMEOUT`），再决定恢复它还是用可选的窗口；请求失败或超时时用可选的窗口。这一步在页面显示之前完成（`preparePage`），等待期间页面不显示，用户无法改动图表的选择。之后的配置回填（`fillSettings`）不改两个开关的勾选，开关和它记下的选择都只取自第一份有效配置。`chartView` 只表示记下的选择；概览图的几何信息是另一个变量 `chartGeom`。写入方式见“页面状态”。
- **隐藏的额度组**：`hidden_groups` 列出隐藏的额度组，标识与 `chart_expanded` 相同，由服务和来源标签组成（如 `claude|Fable`，`config.GroupID`），按服务生效，不区分账号。页面从状态接口的 `config.hidden_groups`（插件已应用的配置）读取（`hiddenGroups`），所以设置应用后卡片和图表立即按新列表显示。通知按每次查询使用的配置判断（见“通知”），保存时正在进行的查询仍按旧配置，所以通知从下一次按新配置开始的查询起生效。`renderAccounts` 跳过这些额度组，账号的额度组全部被隐藏时不画卡片；卡片只显示一个额度组时（按跳过之后的数量计算）不画它的小标题，额度窗口直接接在卡片头部下方；显示多个时，名称与服务名不同的额度组带小标题。`chartRows` 跳过服务和 `source_label` 对上的历史系列和当前窗口，所以合计、详情图、数据表和“最低优先”排序都不包含它们；管理历史只返回引擎认识的额度组（见“数据”），状态中还没有账号的系列同样按服务和来源标签跳过；来源标签为空的系列（主动查询补出的空组，见上文“打码”）对不上任何标识，隐藏不了。`windowKinds` 和 `recentSamples` 也不计入被隐藏的额度组，只有它们报告的窗口种类不出现在标签页中；已知的窗口都属于被隐藏的额度组时一个标签页都不显示，`renderWindowButtons` 保留所选窗口，图表没有行。一个窗口都不知道时才两个都显示。所选行被隐藏时 `drawChart` 改选第一行（与所选行消失时相同）。`chart_expanded` 中被隐藏分组的标识没有对应行，按上一条忽略，不删除。`renderStatus` 每次都重画卡片；`renderHiddenChange` 在列表变化时用已读到的历史重画图表，鼠标在图表上时等移开后再画。“设置”视图的“服务”区在每个服务的监控勾选框下方用 `renderShownGroups` 列出“显示的额度组”：服务定义的 `groups`、当前账号报告的 `source_label` 和已隐藏的标识（`shownGroupChoices`），每个勾选框的 `data-shown-group` 是标识，勾选表示显示。只有一个选项且没有被隐藏时不显示这一排，被隐藏的额度组总有办法重新勾选。Magpie 不读取额度的服务（状态接口 `providers` 中带 `usage_withheld`，`ProviderInfo.UsageWithheld`，即 Antigravity）的账号没有窗口，`renderAccounts` 只对有窗口的额度组应用隐藏，所以 `renderShownGroups` 不为它显示这一排；`hidden_groups` 中这个服务已有的项留在配置中，不起作用，保存时按上述规则保留，不自动删除。这些勾选框随设置表单保存（`inputTop` 返回 `hidden_groups`）：隐藏列表以页面记录的待保存值为准：勾选框的改动记在 `shownEdits` 中（按标识，每次改动一个新对象），勾选框只显示和修改它。`renderShownGroups` 有改动时按改动显示勾选状态，否则按生效的配置；`shownGroupChoices` 也列出有改动的标识，所以回填、额度组暂时没有账号报告、整排勾选框重建，都不会让还没确认的改动消失或被生效的旧配置改回。`captureIntent` 记下当时的 `shownEdits`，`buildPatch` 从 `rawConfig.hidden_groups` 开始，先按 `config.Parse` 的规则规整（`hiddenList`：去掉首尾空白，空白字符集同 `strings.TrimSpace`，去掉空项和重复项），因为勾选框显示的是规整后的生效值，手动写入的带空白或重复的项要按同一个值删除；再应用记下的改动，不读勾选框，页面没有列出的标识保留，结果为空时写 `null` 删除这个键。所以排队中的下一次保存（例如改另一个额度组）也带着前一次还没确认的改动。保存确认生效后，`refillSaved` 删去这次保存带上、之后没有再改的改动，勾选框重新按生效的配置显示；保存失败或未确认生效时改动保留，下一次保存再带上。下一次保存（例如改另一个额度组）带上并应用了之前保存失败的改动时，`settleShown` 把那个额度组的保存状态（`shown:<标识>`）改为已生效，“服务”标题不再显示它的失败，勾选框已离开表单时也是如此；那个额度组之后又改过时保留它自己的状态。`config.Store.Patch` 在补丁包含 `hidden_groups` 时同样规整后写入文件，规整后为空（包括 `[]`）时删除这个键；只改其他键时，文件中原有的值不变。`hidden_groups` 影响通知，不是页面状态，保存后由插件应用，按“已生效”确认。状态更新时，所在服务没有焦点的勾选框按上面的规则重新填写，新出现的额度组随之加入。
- **点火状态的顺序**：自动点火表的状态（`targetStatus`）优先显示 Antigravity 的账号停用标记，其次看额度是否用完挡住点火，再看读不到或登录失效的暂停，然后是熔断，再是等待 Magpie 读到额度（`held: unread`，如 Magpie 没有这个账号的卡），最后才是失败次数，所以已有失败记录的目标收到登录失效卡后显示“暂停（登录失效）”和 Magpie 的原因，缺卡时显示“等待 Magpie 读到额度”，不显示之前的失败次数。
- **读取时间**：`freshness` 在每个额度组下方显示最新读数的来源标签（“主动”或“被动”，取窗口的 `source`，即显示来源，见“被动数据”的“显示来源”）和读取时间。窗口带 `read_at`（读数来自 Magpie）时为“Magpie 读取于 …”，按 Magpie 的读取时间，它可能比 Lamplighter 应用读数的时间早得多；没有 `read_at` 的主动读数为“Lamplighter 查询于 …”，被动读数为“读取于 …”，都按 `observed_at`。最新读数是 `read_at`（没有时取 `observed_at`）最晚的窗口，标签和时间都取自这个窗口。
- **Magpie 只在要求时读取的账号**：状态接口中 agy-cli 账号带 `read_when_asked`，窗口带 `read_at`。账号带 `usage_not_read` 时，卡片显示“Magpie 还没读过这个账号的额度”和说明。卡片的“刷新”按钮带 `refresh_asked` 提示：每次读取都会通过官方 agy 客户端向 Google 发请求，同一账号 10 分钟内只能刷新一次。设置中的账号行没有刷新按钮，账号的额度组全部隐藏、卡片不显示时，页面上没有单独刷新这个账号的入口。有这样的账号时，“立即刷新全部”带 `refresh_all_asked` 提示，说明它不刷新 Antigravity 账号。自动点火表中这些账号的目标带 `read_when_asked`，“立即点火”的确认文字用 `ignite_confirm_unread`：读数可能早于当前的窗口，所以不说会开始新窗口。
- **Magpie 不读取额度的账号**：状态接口中这些账号带 `usage_withheld`，额度组没有窗口。`renderAccounts` 在卡片中显示“Magpie 不读取 Antigravity 的额度”、原因和套餐，不显示刷新按钮；`chartRows` 跳过这些账号和额度组的历史系列，所以它们没有图表行，也不计入合计和“最低优先”排序。历史接口（`historyContext`）同样不返回这些账号的样本，包括 Magpie 停止读取之前记下的和已不在账号列表中的账号的样本（按额度组 key 中 pin 的服务判断，`withheldGroupKey`）；事件照常返回。这些样本在扫描历史文件时就被去掉（`QuerySampled` 和 `QueryWindow` 的 `accept`），不占内存，也不计入 MCP 历史查询 20000 个桶的上限。自动点火表中这些额度组的状态为“正常”，徽章下方的 `cell-note` 文字说明下次点火按上次成功计算（`withheld_due`）。“立即点火”的确认文字用 `ignite_confirm_withheld`：插件看不到这些账号的窗口，这次请求可能落在已经开始的窗口中，所以不说“会开始一个新的 5 小时窗口”。
- **加载**：页面按所选窗口请求历史（`window` 参数），并按窗口和时间范围缓存响应。切换到缓存过的组合时立即画出缓存的数据，同时重新请求，响应到达后重画；没有缓存时图表变灰，等响应到达。只有最近一次加载的响应会画到图上，切换后才到达的旧响应只存入缓存；同一组合已有请求在进行时，加载沿用这个请求，刷新和点火后的加载除外。请求失败且没有所选组合的数据时，图表显示错误信息，不再显示其他组合的旧图。每个历史请求最长 30 秒（`HISTORY_TIMEOUT`），挂住的请求不会让后面的刷新一直跳过。页面打开、第一张图加载成功后，预先请求另一个窗口的时间范围，切换窗口时不用等待。页面每 30 秒读取一次状态；某个窗口的 `observed_at` 晚于图表中该窗口的最后一个样本，并且是没有 `read_at` 的主动读数、或剩余值与最后一个样本不同时（数值不变的被动读数不写入历史；agy-cli 账号的样本按 Magpie 的读取时间写，总早于 `observed_at`，所以带 `read_at` 的读数只看剩余值），重新请求当前图表（`refreshHistory`）。鼠标在图表卡片内时只保存新数据，移开后再重画，以免替换鼠标下的竖线和提示。
- **重置**：曲线在开始新周期的点断开（见“缺数据”的“周期起点”和“显示”），包括已知的重置时刻和没有已知重置、上升 `RESET_JUMP`（5 个百分点）及以上的样本；合计行在任一账号开始新周期处断开，合计上升 `RESET_JUMP` 及以上时也断开。前一段画到重置的时刻，新的一段从重置后的值开始，图上标出每次重置的时间。
- **匀速参考线**：`rowPace` 使用历史接口的 `resets: [[t, x], ...]`，不从剩余额度的跳升反推周期。窗口长度 `L` 固定为 5 小时或 7 天，参考值为 `100 × (x − t) / L`。第 `i` 项只在 `[max(t_i, x_i − L), min(t_{i+1}, x_i)]` 内绘制，最后一项的结束时间为 `x_i`。提前重置时旧线在新记录处截断，保留截断处的参考值，新线按新的预定重置时间计算。窗口还没有开始时额度是满的，下面两种项从 `t_i` 到 `t_{i+1}` 的参考值为 100%，没有下一项时一直到横轴右端，包括现在之后的部分（`paceSegments` 中 `x` 为 0 的段）：
  - **重置时间未知**：`x_i=0`，如 Claude 闲置时。
  - **滑动占位**（`slidingReset`）：Codex 闲置时，每次查询给出“读取时刻加窗口长度”的重置时间，历史中每个查询间隔多一项。按普通项画时，5 小时窗口每项先降约 1.7%（查询间隔 5 分钟时）再跳回 100%，成为密集的锯齿。第 `i` 项同时满足以下条件时算滑动占位：`x_i − t_i` 与 `L` 相差不超过 120 秒（`SLIDE_TOLERANCE`，与引擎判断滑动占位的误差相同，见“时间”的“滑动占位”）；有下一项，且 `t_{i+1}` 早于 `x_i`；`x_{i+1}` 比 `x_i` 晚超过 60 秒（`RESET_DRIFT`），晚的时长与 `t_{i+1} − t_i` 相差不超过 120 秒；`[t_i, t_{i+1})` 内的样本都是 100%。`t_{i+1}` 早于 `x_i` 这一条排除点火开始后一直没有用量的窗口：它的下一项在重置之后才出现。最后一项没有下一项可比，仍画下降线，所以闲置时最后一个查询间隔内有一小段下降，下一次查询记下新的一项后变平；下一项是新的重置、它的参考线往回延长到这一段时，这一段被截掉（见下文“往回延长”）。历史接口的范围超过 2 天时按时间桶降采样（`historyBucket`，10 分钟到 1 小时），每个桶只保留最后一个样本，`resets` 却来自全部原始样本；同一个桶内先用了额度（读数低于 100%）、紧接着出现一项后移量等于经过时间的重置，且桶内最后一个样本是 100% 时，`unusedBetween` 看不到低于 100% 的读数，这一段会被误画成 100%。只有降采样的长范围（7 天额度的 4 天及以上；5 小时额度的范围最长 26 小时，不降采样）、同一个桶内用过额度又紧接着出现后移的重置时才会发生。

  状态接口中的当前 `reset` 与最后一项相差超过 60 秒，或历史没有已知重置时间时，从当前图表时间边界起补一项当前重置记录。当前窗口仍存在但 `reset` 未知时，传入 `0`；历史的最后一项有已知重置时间，或历史中没有任何项时，补一项未知记录，旧参考线在该边界截断，之后为 100%。边界时刻属于未知记录：`paceSegments` 用内部的第四项标记旧段，`paceAt` 对这类段采用右端开区间。当前窗口不存在时传入 `null`，不补写当前状态；这时历史中也没有 `resets` 的窗口没有参考线。此处的时间边界取历史响应的 `to`，与图表几何和采样范围一致。合计行按权重平均各账号的参考值；闲置账号的参考值是 100%，所以合计只在某个账号没有参考值的时段断开：它的第一项之前，以及它的参考线被往回延长截掉的时段（见下文“往回延长”），那里合计只画延长线。
  - **往回延长**：一段参考线的起点晚于本周期起点时（周期中途预定重置变了，或此前重置时间未知、到周期中途才读到），`paceExtensions` 把它往回延长到本周期起点。起点是该段重置时间减去窗口长度、再提前 60 秒（`RESET_DRIFT`）之后最晚的周期边界：
    - 样本回升 `RESET_JUMP`（5 个百分点）及以上处。回升前一个样本之后到这个样本之间有已到期的重置时，边界取这次重置，与估算线回到 100% 的时刻一致；这次重置早于窗口长度时取重置时间减去窗口长度。回升正好在该段的第一个样本、之前的断档中没有已到期的重置时，起点就是这个样本，不延长：回升只说明窗口在断档中重新开始，说明不了从哪一刻开始，所以不按重置时间倒推。
    - 已到期的重置（`resetTimes`，见“缺数据”的“重置时刻”），包括恰好在该段起点到期的，即使样本在这里只回升了一点。例如 15:05 到期、15:05 读到 20:00 的重置、样本从 96% 升到 100% 时，新窗口最早在 15:05 开始，不延长到 15:00。到期前改了的重置（周期中途改期）和滑动占位都没有到期，不算边界。
    - 同一条线此前画过的结束处：预定重置相差不超过 `RESET_DRIFT` 的段算同一条线。例如 15:00 的重置在 12:00 到 13:00 之间未知时，13:00 起的线只延长到 12:00，不在 10:00 到 12:00 再画一遍；前后紧接的两段是同一条线时（重置只差几秒）不延长。

    这些边界都没有时，从重置时间减去窗口长度处的 100% 开始推算，例如 5 小时窗口闲置（重置时间未知或读数 100%）时，16:04 才读到 19:27 重置、剩余 56%，参考线从 14:27 的 100% 开始。100% 的段不延长。延长部分用与匀速参考线同色的点划线（`stroke-dasharray: 8 3 1.5 3`）。

    延长覆盖的时段内，以下两种段被截掉（`trimPace`），不与延长线同时画出：
    - 窗口还没有开始时的 100% 段（`x` 为 0，包括认出的滑动占位）。
    - 一串滑动占位的最后一项。它没有下一项可比，`paceSegments` 照常把它画成下降线；但前一项是滑动占位、它的重置约为读取时刻加窗口长度（误差不超过 `SLIDE_TOLERANCE`）、下一项读到时还没有到期且下一项有重置时间、这期间样本都是 100% 时，它的段带第 5 项标记，被紧接着的下一段的延长线覆盖的部分截掉。例如占位一直到 16:00:04、16:04 读到 19:27 时，16:00:04 到 16:04 只画延长线。前面没有滑动占位的满额记录、期间有用量或已到期的记录、最后一项（包括按状态补的当前记录）都不标记，照常画。

    其他已知重置时间的参考线（如中途改期前的那条）照常保留，与延长线并排画出。截掉的时段内 `rowPace` 的 `at` 没有值，合计行也一样，悬停提示只有“匀速参考（往回延长）”一行。合计行在任一账号有延长时，用延长值代替该账号原来的参考值计算加权平均（`extendedPace`），仍要求每个账号都有值。只有画了延长线时，图例才显示说明，悬停提示多一行“匀速参考（往回延长）”。延长和截掉的段都早于现在，所以页头的匀速和差值不变；MCP 的计算不使用延长值。

    读数不能可靠说明窗口从哪里开始时，保留原有参考线和已到期的边界，不用推测覆盖，所以有以下限制：
    - 推算假设窗口在重置时间减去窗口长度时开始。实际开始得更晚，或重置时间被取整时，推算段偏早，例如 16:04 开始用、重置显示为 21:00 时，多出 16:00 到 16:04 的一段。
    - 断档中到期的重置仍是边界。例如 08:00 读到 13:00 的重置，断档到 14:00 才读到 17:00 时，延长从 13:00 开始，虽然 17:00 对应的起点是 12:00；断档中重置是否被提前看不到。
    - 没有前面的滑动占位作为依据的满额记录，即使下一项很快就来，也照常画成下降线，可能与延长线重叠一段。
  - **数值标注**：详情图标题行依次显示当前剩余、此刻参考值和差值（高于参考值为绿色，低于为红色）、距重置的时间；悬停提示显示该时刻的参考值。横轴右端是现在时，图表右侧标出曲线和参考线的末值及差值。曲线以估算值结束时（例如预定重置已过、还没有新的读数），末值和差值按这个估算值（`lineEnd`），标题行的当前剩余和差值仍按最新读数（行的 `last`）。Magpie 的读数到重置后由引擎补成 100%（`renewElapsed`，记在重置时刻），所以两者通常只在重置后的一个查询间隔内、或账号读取失败时不同。两个数值离差值不足一行（`LABEL_H`）时向上下推开，差值保持在中间。
- **平滑**：同一窗口内额度只会下降，但主动查询和响应头的数值可能差 1 个百分点，取整方式也不同，样本会短暂回升。画线前把每段实测的样本拟合成最接近的非递增序列（`declining`，相邻违例合并取平均），否则每次回升都会在曲线上留下一个小缺口；悬停提示仍显示原始样本。估算段不拟合、不平滑（见“缺数据”的“显示”），所以实测段拟合后的端点与相接的估算段可能错开一点。悬停提示和合计按读数之间的直线取值（`lineAt`），所以在实测段两个读数之间，悬停的值与画出的平滑曲线可能相差不到一次读数的变化；悬停在实测段吸附到读数，显示的是读数本身。曲线使用单调三次插值（Fritsch-Carlson），不会越过拟合后的值。额度按整数百分比上报，所以变化不超过 2 个百分点的台阶按连续下降连线；平台之后是更大的下降时，曲线先保持水平，再在下降处弯折。
- **概览条带的颜色**：条带按每个周期内的累计最低值（`floor`，含估算点）着色，后面的样本不高于此前的最低值，遇到重置（回升 `RESET_JUMP` 及以上，或开始新周期的点，见“缺数据”）重新开始。响应头的数值可能比其他来源高 1 个百分点（如 50 和 51），读数在阈值附近时，按原始样本着色会让条带短暂变色，留下细缝。这里不用平滑曲线的非递增拟合，它会把 50 和 51 平均成 50.5，变色的时间反而更长。详情曲线和悬停提示不受影响，悬停仍显示原始样本。
- **延长线**：横轴右端是重置时间、最新一点是实测值（合计行要求各账号都是实测值）且离现在不超过缺数据阈值时，详情图从当前的点画一条点线（`projection`）。先降到 0% 时停在交点，在时间轴上标出用完的时间，7 天额度还标出日期，被它盖住的刻度标签不显示；先到重置时停在重置处，在图表右侧标出剩余额度；速度不是下降时画水平线。5 小时和 7 天额度用不同的速度，原因见下文“延长线的评估”。
  - 5 小时额度用当前速度（`currentRate`），表示照这个速度用下去的结果。速度只用样本，不用估算值：单账号行取样本的累计最低值（`sampleFloor`，算法与概览条带相同）；合计行在各账号的样本时刻，取各账号此前最后一个样本的累计最低值按权重平均（`pooledSamples`）。从本周期最后一次上升之后开始，再做自底向上的分段线性拟合，用最后一段的斜率（`recentSlope`）。拟合从每两个相邻样本一段开始，相邻两段合成一条最小二乘直线后，所有样本离直线都不超过 2 个百分点（`QUANTUM`）时合并，误差最小的先合并。额度按整数百分比上报，样本是台阶状的，相邻两个样本之间的斜率不是 0 就是很陡，所以不直接求导；回看多长由分段决定，用量变化处会切开。被动样本最多晚一分钟写入，最后一个被动样本超过 2 分钟（`HOLD_AFTER`）没有变化时，才把它的值延续到现在参与拟合，停用之后延长线逐渐变平。主动样本每个查询间隔写入一次，最后一个主动样本要超过 1.5 个采样间隔才延续到现在，否则每个查询间隔的后半段延长线都会变平。agy-cli 账号的读数和 Claude 刷新带回的读数也是主动样本（见“被动数据”的“显示来源”），但只在有新读数时写入，最后一个样本同样要超过 1.5 个采样间隔才延续到现在；`list_quotas` 的速度拟合（`forecastWindowContext` 的 `hold`，取 2 分钟和 1.5 个查询间隔中的较大者）对它们也这样处理。最后一个样本还没有延续到现在时，曲线停在这个样本，延长线和斜纹也从这里开始；如果曲线保持最后的值画到现在，延长线却仍按此前的速度下降，看起来就像向右错开了一段。延续到现在之后，曲线画到现在，延长线从现在开始。突然大量使用后的头几分钟，最后一段只有几个样本，估计的用完时间偏早，之后逐渐后移。
  - 7 天额度用加权日均（页面的 `cycleRate` 和 MCP 的 `weeklyRate`）。周期起点是当前窗口的 `reset` 减去 7 天。设 `D` 为周期已过的天数（含小数），`R` 为最新实测的剩余百分比（0～100），`U = 100 - R`。日均用量为 `U / D`，单位是百分点/天。
    - 日均用量不超过匀速预算 `100 / 7` 时，直接用日均用量。超过时，给匀速预算 `W = R / 100` 天的权重，用 `(U + (100 / 7) × W) / (D + W)` 预测。这样可以减轻周期初集中使用的影响。周期越接近结束或剩余额度越少，匀速预算的影响越小。匀速参考线和差值仍按原始预算计算。
    - 页面取最新样本，MCP 取当前状态快照的读数。页面没有重置时间、重置时间已过、周期还没开始，或本周期没有样本时不画延长线。合计行先按各账号自己的读数和重置时间计算速度，再按账号权重取平均，只计入能算出速度的账号。
    - 两端对同一读数和时刻应当给出相同的速度。`testdata/weekly-forecast.json` 是共用的测试用例，`perHour` 为每小时消耗的百分点数。
  - 延长线的评估：用 2026-10-03 到 10-20 的全部历史逐周期回放，每个时刻只用当时已有的样本预测重置时的剩余额度，再与实际值比较。7 天额度（两个周期）用最后一段斜率的平均误差为 20.0 个百分点，用固定回看 24、48 小时为 13.5、12.3，用未加权的本周期日均为 9.9。这组数据只比较了上述方法，没有评估加权日均。7 天额度通常白天使用、夜间停用，最后一段只反映当晚的集中使用，用完时间估计得过早；固定回看时间同样受使用节奏影响，所以不用。5 小时额度（69 个周期）的各种外推都不比“之后不再使用”准确，之后还会用多少基本无法预测，所以保留当前速度。回放期间没有一次用到 0%，用完时间的准确度没有评估。
- **图表布局**：概览和详情共用 `geometry` 的横轴。图表宽度小于 760 px 时，名称、读数和倒计时排在条带上方，每行可点区域高 44 px。横轴左边留 46 px 给纵轴刻度，右边留 52 px 给曲线末值。宽屏的名称和读数分列在条带两端。图下直接显示额度颜色和斜纹的含义，其余图例放在“图表说明”中。
- **详情图标题行**：图表宽度不小于 760 px、标题行不高于图表时，`placeDetailHead` 把标题行竖排放进图表左侧与概览图对齐留出的空白，右侧留 `SIDE_GAP`（46 px）给纵轴刻度；否则标题行放在图表上方。低额度阈值的纵轴标签最多保留一位小数（`axisPercent`），最长的“99.9%”也放得进这 46 px。
- **触摸**：点按或横拖详情图时，提示和竖线跟随触点，横拖出界时停在时间轴的边缘，松手后保留。后台刷新或旋转屏幕后，只要所选行、窗口和范围不变，且触点对应的时刻仍在时间轴内，就用新数据重新显示该时刻的读数。点按绘图区外部时清除提示。详情图容器的 `touch-action: pan-y pinch-zoom` 把上下滚动和双指缩放留给浏览器。浏览器接管手势时，页面通过 `pointercancel` 清除提示。
- **悬停**：在概览图或详情图上悬停时，竖线吸附到详情图当前行（多账号为合计线）离鼠标最近的读数（`readingsOf`，合计行为各账号的样本时刻），不停在没有读数的估算点和重置点上（`snapTime`）。该行在鼠标所在时刻是实测值时，吸附缺数据阈值以内的读数；是估算值时（合计行要求所有账号都是估算值），只吸附半个采样间隔以内、不超过 4 像素（`SNAP_PX`）、且不超过这段估算四分之一长度（`estimatedSpan`）的读数，以便查看估算值；很短的估算段（例如 3 小时范围中重置后 2 分钟的一段）中间的一半也指得到。没有可吸附的读数时，竖线停在鼠标所在的时间。提示中的时间和各行数值都取竖线的时刻（`rowAt`）：单账号行取估算线在该时刻的值（`lineAt`），吸附到的读数处是读数本身，估算处是该时刻的估算值，与画出的直线一致；合计行按“多账号合计”的方法计算该时刻的值，所以展开的各账号与合计一致。详情图获得焦点后，键盘左右键同样只在读数之间移动。在现在右侧悬停时，竖线跟随鼠标，详情图的提示显示该时刻延长线的值和匀速参考值，概览图不显示提示。

每轮主动查询开始时，`engine.loadCreds` 读取账号列表，重新计算每个账号的后缀（`Cred.Suffix`）：名称（`account_names` 中的名称，否则是 Magpie 的 `label`，`accountNote`）的第一行（`accountName`，最长 `maxNameRunes` 个字符）不为空时为 `#` 加名称，与同一服务另一个账号的后缀相同时（例如名称重复）再加邮箱后缀；没有名称时，同一服务有多个账号才加邮箱后缀（`maskedSuffix`）。这样处理后同一服务仍有相同的后缀时（例如两个没有名称的账号的邮箱用户名末两位相同），按 pin 的顺序（结尾的数字按数值比较，`pinLess`）第一个保留，其余依次再加 `#2`、`#3`（`uniqueSuffixes`），与 MCP 的标识规则一致。额度组的 `Label` 随之更新。服务的监控开关变化时，后台循环立即开始一轮查询（`applyPendingConfig`、`monitorChanged`），按新设置载入或移除这个服务的账号。在这之前，已关闭监控的服务的账号仍在已载入的账号中，引擎按收到的最新配置跳过它们：不应用它们的额度记录（不推进已应用的读取时间，重新开启监控后照常应用）、不换过了重置的窗口、不处理提醒、不做重置前后的查询，也不选它们做后台刷新。告警状态按额度组 key 记录，改名不会重新发送通知。Magpie 的 `label` 在用户没有改名时等于账号的 `user`（Claude 和 Codex 为邮箱加工作区，如 `a@b.com · Team`；Antigravity 为邮箱），所以 `label` 为空、等于邮箱或等于 `user`（去掉首尾空白、不区分大小写）时不算名称，否则页面和 MCP 会显示完整邮箱，打码规则失效。

## MCP

MCP 在对外监听的 `/mcp` 上提供，`mcp_enabled` 为真且 `mcp_key` 非空时开启；监听、重新绑定、关闭和状态字段见“HTTP 接口”的“对外监听”。连接及 HTTPS 代理示例见 [README](../README.md#mcp)。

`server.Server.apply` 先把配置交给引擎（`engine.Configure`），再调用 `mcp.Server.Configure`，最后调用 `engine.MCPConfigured`。所以顶层 `config_applied_token` 表示对外监听也已按这份配置执行；绑定失败并记录错误也算执行完成。监听是否可用读取 `status.public` 和 `status.mcp`；这些布尔值不能确认密钥已经更换，确认更换看 `config_applied_token`。配置无法解析时不调用 `Configure`，对外监听保持原来的设置。

### 协议与鉴权

服务采用无会话状态的 Streamable HTTP，支持 `initialize`、`notifications/initialized`、`ping`、`tools/list`、`tools/call`。请求版本为 `2025-03-26` 或 `2025-06-18` 时原样协商，不支持时建议 `2025-06-18`；后续 `MCP-Protocol-Version` 若存在必须受支持。POST 请求只返回 `application/json`，不建立 SSE：所有 `Accept` 头（不区分大小写）中都没有 `application/json`、`application/*` 或 `*/*` 时返回 406，没有 `Accept` 头时照常回答；通知返回 202 且无正文，GET 返回 405。`2025-03-26` 接受最多 50 项的 JSON-RPC 批次，`2025-06-18` 拒绝批次。批次按顺序执行，从开始处理请求起共用 185 秒（含读请求体），余下 5 秒用于写响应。到期后取消正在等待的调用，后续工具调用返回 `isError` 并提示拆分批次，不再执行。已经交给引擎的刷新仍可能在后台完成。请求体最多 1 MiB，读取和写入有超时限制。每个服务实例最多同时执行 4 次工具调用，批处理内的每次调用也占用同一组名额；名额不足立即返回 JSON-RPC `-32000` 忙碌错误，调用方可稍后重试，不进入等待队列。`list_quotas`、`get_quota_history` 和 `get_quota_events` 的调用超时为 10 秒，`refresh_quotas` 为 180 秒。关闭监听、关闭 `/mcp` 或更换 `mcp_key` 会取消已登记的 MCP 请求，`mcp.Server.Close` 还会等待取消后的处理退出，最多 5 秒（`handlerWait`）；历史扫描和预测计算沿用调用 context，在循环中检查取消。

每次请求验证 `Authorization: Bearer <mcp_key>`（方案不区分大小写），先对双方的密钥求 SHA-256，再常量时间比较，避免泄露密钥长度和前缀。出现 `Origin` 时只接受 http/https 的 `localhost`（不区分大小写）或回环 IP，不解析任意主机名，拒绝其他来源和多个 Origin。代理不能把外部 Origin 改写成本机来源。鉴权及 HTTP 传输错误使用对应状态码；JSON-RPC 解析、请求、参数和方法错误使用标准错误码，工具执行错误使用 `isError` 结果。

### 工具数据

`engine.MCPBackend` 使用管理状态的内存快照，但只输出专用 DTO。`baseAccountLabel` 优先取备注第一行，先替换当前账号列表中所有已知完整邮箱，再将剩余含 `@` 的连续非空白片段整体打码，用户名去掉引号后保留最后两个 Unicode 字符；没有备注名时取 `***` 加邮箱用户名的最后两个 Unicode 字符，用户名不足两个字符时保留全部，不包含域名或用户名长度；没有备注名和邮箱时使用 `account-序号`。`accountLabels` 为重名基础标识生成 `#n` 后缀，预留全部基础标识并避开已生成标识，确保完整标识唯一；`retired account` 为保留标识，同名现有账号也生成后缀。`selectedAccounts` 优先精确匹配完整标识，否则按基础标识、原始备注第一行或完整邮箱匹配；`retired account` 不选择任何现有账号，只用于退役历史筛选；共享名称可选中多个账号，刷新要求唯一匹配。列表、合计中的最早耗尽账号、历史及事件共用这些标识，不返回完整邮箱、凭证文件名、auth index、额度组内部 key、数据目录、配置和通知凭据。上游错误仅映射为查询失败、认证失败或限流（`safeQueryError`：按 `failure.Diagnose` 从错误文字中读出的 HTTP 状态和错误代码判断，如 `HTTP 401`、`status 429`、`invalid_grant`；端口、请求 ID、秒数等其他数字不算），事件不转发原始错误、摘要、申诉链接及任意文本。事件按额度组 key 找到当前账号；凭证事件还带内部的账号 auth index（`Event.Account`，不输出到页面和 MCP），账号还没有额度组时（例如第一次查询就失败）按它找到当前账号的标识。时间对象包含 `iso`（RFC 3339 UTC）和 `relative`。

`CallTool` 在读取数据前检查受 `engine.mu` 保护的状态：引擎未运行、正在停止，或 `lastPoll` 为零且 `pollErrs[""]` 为空时，返回 `ready: false`、`state: "starting"`、`certain: false`、`retry_after_seconds: 30` 及说明。这些结果不附带数据，不设置工具错误，避免启动期间把未加载账号的历史误标为 `retired account`。凭证列表读取失败视为已就绪，以免启动状态无限持续。`refresh_quotas` 仅要求引擎运行；在账号匹配后，运行状态复查和限流占位共用 `engine.mu`，停止先发生的请求不占用限流。未知工具仍返回错误。

- `list_quotas` 仅返回当前窗口，按服务及额度组汇总；Magpie 读不到额度、额度组被保留的账号（见“额度记录”的“Claude 的读取”）仍列在原来的服务和额度组下，`windows` 为空数组，带 `quota_unreadable: true` 和 Magpie 给的原因 `unreadable_reason`，不计入合计，只有这样的账号的额度组 `totals` 为空数组；一个账号的几个额度组同属一个服务和 `source_label` 时（如 Claude 的主额度组和 Opus、Sonnet 额度组），在这个额度组下只列一条：窗口合在一起，`next_ignition` 取最早的，其中有读不到的额度组时带 `quota_unreadable`；Magpie 不读取额度的账号没有窗口，列在 `accounts_without_windows` 中，带 `usage_withheld: true`、说明原因的 `usage_note`（`withheldNote`：剩余额度未知，既不是 0% 也不是 100%，仍会点火）和最早的下次点火时间 `next_ignition`；Magpie 还没读过的 agy-cli 账号同样列在这里，带 `usage_not_read: true`、`usage_note`（`notReadNote`）和 `next_ignition`；读数来自 Magpie 的窗口（agy-cli 和 Claude 账号的窗口，以及 Codex 账号从额度记录应用的窗口）带 `read_at`（Magpie 的读取时间），`updated`、`age_seconds` 和是否过旧按它计算；窗口的 `source` 和 `get_quota_history` 中样本的 `source` 都是显示来源（见“被动数据”的“显示来源”）；每个账号带 `credential_invalid`（已确认的凭证失效，或最近一次查询为认证失败）和 `account_suspended`（已确认的账号停用），取自状态接口账号的 `credential_problem`；每个窗口的合计只计入拥有该窗口的账号，权重依次取 `account_weights`、套餐默认权重、1。给出每个窗口最先预计耗尽的账号。5 小时速度采用当前周期累计最低读数的分段最小二乘拟合，最大偏差 2 个百分点，最多 256 个输入点；7 天速度采用与[页面延长线](#页面功能)相同的加权日均，换算为每小时消耗的百分点数（`consumption_percent_per_hour`），用该速度估算耗尽时间。缺失周期或样本时预测为空；超过 15 分钟或 3 个查询间隔（取较长者）未更新时标记过旧并停止预测。7 天匀速剩余为距重置占整个周期的比例，每日匀速预算为 `100/7`，同时给出实剩、差值和剩余每天可用量。滑动占位观测通过受锁保护的副本提供；不能确认窗口是否开始时返回空值。窗口、下次点火和窗口是否开始在同一次加锁中取（`Status` 带上 `startStatesLocked` 的结果），之后再读历史，所以读历史期间应用的新读数不会让一次返回里出现旧的窗口（如 40%、带重置）配上新的 `started: false`。
- `get_quota_history` 与 `list_quotas` 使用可取消的流式历史查询，扫描时先去掉 Magpie 不读取额度的账号的样本（与管理历史相同，见“页面功能”的“Magpie 不读取额度的账号”），按所选账号、服务和窗口筛选，再按时间桶只保留最后一个样本（`store.History.QuerySampled`）。`window=5h` 或 `7d` 也在分桶前筛选，其他种类的样本不占桶数。`get_quota_history` 只为范围内有样本的窗口返回系列，并带上范围之前 24 小时内最近的一个样本（前驱）。此过程不全量保留原始记录。`get_quota_history` 的桶长度至少为管理历史的分段长度和所选范围的 1/2000（按秒取整，最少 1 秒）中的较大者；聚合中间结果最多 20000 个桶，超限返回工具错误。`list_quotas` 只读取要拟合速度的窗口的样本，分桶前排除晚于各窗口状态快照中 `observed_at` 的样本（历史时间精确到秒）：7 天窗口只用当前读数和重置时间计算速度，不读历史；其余已开始、读数不过旧、不是未开始占位的窗口从它们最早的周期开始时间读起，不读范围前的样本，桶长度按窗口数取，使这些系列合计不超过 18000 个桶（`listSeriesBuckets`）。历史读取失败（调用被取消除外）时照常返回当前额度，只把需要历史的速度和耗尽预测留空，并带 `history_unavailable: true`，`forecast_note` 中说明原因。结果排序和预测计算只处理有界集合。`get_quota_history` 保留消失的窗口，按服务、账号、窗口筛选后每个系列最多 200 点、单次最多 2000 点，采样保留首尾，返回格式不含管理历史的 `resets`。Magpie 读不到额度、额度组被保留的账号仍按它的标识和额度组名称输出；不再有这个额度组的现有账号的历史，额度组为 `retired quota pool`；已删除账号的历史使用匿名的 `retired account` 标识。管理历史不返回引擎不认识的额度组的系列，这些历史只能经 MCP 查询，见“数据”。
- `refresh_quotas` 与 `POST /api/refresh` 一样交给引擎命令队列执行手动刷新（Claude 账号、凭证已过期的 Codex 账号，以及指定唯一单个账号时的 Antigravity agy-cli 账号请 Magpie 刷新额度，同一个 Claude 或 agy-cli 账号与页面共用 10 分钟持久限频，见“额度记录”的“刷新”和“Antigravity 的读取”），全局每 60 秒一次（引擎运行期间已接受的刷新失败也计入，未运行时不占用限流）。命中全局 60 秒冷却或每账号 10 分钟持久冷却时，返回 `ok: false`、`error`（明确说明全局或账号冷却原因）、`cooldown`（`"global"` 或 `"account"`）、`retry_after_seconds` 和 `retry_at`（宿主直接返回限频且引擎无发送记录时不含等待秒数和时间）。刷新失败或 Magpie 未带回新读数时返回 `ok: false` 和 `error`（不设工具错误），保留原有读数、不报新读数，原因的写法见“额度记录”。`/mcp` 上等待上限 180 秒，经 Magpie 的 tool 调用最长 50 秒（内部监听的工具路由 50 秒，npm 入口 54 秒，与 Magpie 时限的关系见“插件外壳”）；引擎接下命令后手动刷新最长 48 秒。只指定一个 Magpie 不读取额度的账号（`UsageWithheld`）时立即返回 `ok: true` 和 `skipped`（账号和原因），不进入命令队列，也不占用限流；刷新全部账号（不传 `account`）时发给引擎的命令是 `refresh_tool`，引擎按 `queryTool` 查询，跳过 Magpie 不读取额度的账号和 agy-cli 账号（agy-cli 账号的原因见 `askedSkipNote`），不请 Magpie 读取 agy-cli 账号；引擎按本轮实际加载的账号列表生成 `skipped`，与刷新完成时间一起放入命令回复。下一轮重新加载的账号或备注不影响这份结果。引擎忙、没有在期限内接下命令时，调用以超时错误结束；连接关闭或超时结束等待，已进入引擎的查询可能继续完成。
- `get_quota_events` 从最近保留的最多 200 条引擎事件中筛选重置、耗尽、点火成功/失败和凭证问题（`credential_invalid`、`credential_restored`），支持 `since` 和最多 100 条的 `limit`。事件带 `reason`（`auth`、`suspended`、`rate_limited`，只输出这三个取值），凭证事件还带 `source`（`ignite`、`query`）；账号还没有额度组时，凭证事件的 `group` 为空。重置和耗尽事件独立于通知渠道记录，窗口消失或首次返回不产生事件。
- `get_notifications` 读取通知收件箱，见下文“通知收件箱”。

Magpie 在转发请求时按自己的规则选择账号。Lamplighter 读不到完整的模型到账号的路由，因此 `model` 查询保守地保留候选额度组并标记 `certain: false`；不根据模型名称猜测唯一账号。

### 通知收件箱

`get_notifications` 让 MCP 客户端拉取通知。通知存在数据目录的 `notifications.json` 中（`store.Inbox`），`/mcp` 和 Magpie 的插件 tool 读同一份，不需要配置 Bark 或 webhook。通知渠道配置 `notification_channels` 的 `mcp.enabled`（默认关闭）决定是否接收，与对外监听的 `mcp_enabled` 无关：只用插件 tool 时不必开启对外监听。服务端不主动推送，客户端定时拉取。

**参数**：`get_notifications({after?, since?, limit?})`，`after` 和 `since` 不能同时使用，`limit` 为 1～100，默认 50。

| 调用 | 返回 |
| --- | --- |
| 没有 `after` 和 `since` | 最近一页 |
| `after: "latest"` | 没有通知，只有当前末尾的游标，供订阅开始时使用 |
| `after: <游标>` | 游标之后的通知，从最旧的开始 |
| `since: <RFC 3339 时间>` | 从这一秒起（含）的通知，从最旧的开始；后面的页用返回的游标和 `after` 读取 |

**响应**：`{enabled, notifications, cursor, has_more, gap}`，各页都按从旧到新排列。

- `cursor` 是这一页最后一条之后的位置，没有通知时也有值。内容不透明，客户端原样保存。
- `has_more` 表示游标之后还有通知，可以立即读下一页。
- `gap` 表示要读的通知有一部分已不在收件箱中，或游标属于已重建的收件箱，这时从现存最旧的一条开始返回。
- `enabled` 为 `false` 表示用户关闭了这个渠道，`notifications` 为空。
- 引擎未运行时返回“工具数据”中的启动状态，没有 `cursor`。收件箱不依赖额度数据，所以不等第一轮查询完成。收件箱文件读不出时返回工具错误。这两种情况下客户端保留原来的游标，稍后重试。

读取不消费通知，服务端不保存客户端的进度，多个客户端各用自己的游标。客户端断线或插件重启后，用保存的游标继续读，并按 `id` 去掉重复的通知。

**通知字段**：每条通知只涉及一个窗口或一个站点信号，没有值的可选字段不输出。

| 字段 | 内容 |
| --- | --- |
| `id`、`time` | 放入收件箱时生成的标识和 UTC 时间（精确到秒），之后不变 |
| `type` | `notice`、`low`、`critical`、`exhausted`、`recovery`、`reminder`、`reset_scheduled`、`reset_completed` |
| `scope` | `account`（单个账号）、`total`（窗口的加权合计或可用账号数）、`global`（重置站点的信号） |
| `provider` | 服务 ID |
| `group`、`window`、`remaining_percent` | 额度组名称、窗口 ID、剩余百分比，只有 `account` 和 `total` 有 |
| `available_accounts`、`total_accounts` | 当前可用账号数、总账号数，仅限 `scope=total`、`window=availability`，此时 `remaining_percent` 为可用账号占比 |
| `account` | 当时的账号标识，与其他工具相同，只有 `account` 有 |
| `reset_at` | 已知的重置时间或预告时间，不代表额度已经可用 |
| `recovery_estimate` | 预计恢复，只有 `exhausted` 有，见“通知”的“耗尽后的预计恢复”。0.11.0 写入的通知没有这一项 |
| `source`、`models`、`confidence` | `codex_reset` 或 `agy_reset`、涉及的模型、可信度（0～100），只有 `global` 有 |

通知由模型读取，所以 `engine.inboxItem` 只接受上述取值和已支持的服务，丢弃其他通知；邮箱打码，文字去掉控制字符并截到 120 个字符，不像模型 ID 的模型名和不属于该范围的字段不保留。`recovery_estimate` 最多保留最早的 20 个阶段和 10 个其他窗口，时间或百分比无效的项丢弃；丢弃了阶段时 `incomplete` 为 `true`（`inboxRecovery`）。推送的标题和正文、站点帖子、错误文字和内部 key 不进入收件箱。新增字段时沿用这一规则，不加入任意文字。

**写入**：`engine.enqueueNotifications` 接收按 MCP 渠道的范围和类型选出的通知，写入文件后才返回。写入失败时这一批都不保留，调用方可以重试。调用方不能持有 `engine.mu`。

- 交来的每条通知都单独放入，不与已有的通知比较。同一窗口几分钟内两次恢复或两次提醒可能内容相同，收件箱无法判断它们是重试还是新通知。推送失败后的重试由调用方负责：已放入收件箱的通知不再交来。
- 站点信号按窗口分成几条交来，而收件箱不保存站点信号的窗口，所以同一次交来的相同站点信号只放入一条。
- 收件箱和 `state.json` 是两个文件，不能同时写入。程序在写入收件箱之后、把投递进度存入 `state.json` 之前崩溃时，重启后可能再放入一次。两条的 `id` 不同，客户端不能按 `id` 去重。

**保留和关闭**：最多保留 1000 条，每条最多 30 天，超出的从最旧的开始删除。`engine.Configure` 应用关闭该渠道的配置时，立即清空收件箱；重新开启后只有新的通知，读完旧通知的游标照常有效，没读完的游标得到 `gap`。文件存在但读不出时保留原文件，引擎照常运行，下次写入或每轮保存状态时再读；无法解析时与 `state.json` 一样改名保留，收件箱重建，旧游标得到 `gap`。

## 服务

`internal/providers` 中每个服务是一个 `providers.Provider`，在 `provider.go` 的 `registry` 中按显示顺序注册：GPT（`codex`）、Claude、Antigravity。服务定义包含：

| 字段 | 内容 |
| --- | --- |
| `ID`、`Aliases`、`Title` | 配置键和额度组 key 使用的服务名；Magpie 中的其他写法；显示名 |
| `Monitor`、`Ignite` | 默认是否监控、点火 |
| `Fetch` | 主动查询，返回额度组；为空表示不主动查询（目前是 Claude 和 Antigravity，`providers.Fetch` 不发请求，直接返回错误） |
| `Kept` | 额度只来自 Magpie：额度记录（`GET /v1/magpie/quotas?kept=1`）和 Magpie 的刷新（`POST /v1/magpie/quotas/refresh`），不读账号的凭证，不向厂商发请求。目前是 Claude（Magpie 只通过 Claude Code 读取 Claude 的额度）和 Antigravity。见“与 Magpie 的接口”的“额度记录” |
| `ReadWhenAsked` | 与 `Kept` 一起使用：Magpie 每次读取都会向厂商发请求，只在页面上单独刷新账号或 `refresh_quotas` 指定唯一单个账号时请 Magpie 读取。目前是 Antigravity，见“额度记录”的“Antigravity 的读取” |
| `Headers` | 解析模型请求的响应头；为空表示不读响应头里的额度，被动跳过对该服务不生效。只有 Codex 有；Claude 的额度只来自 Magpie，响应头不读，见“被动数据” |
| `Ignition` | 点火协议、请求体、候选模型、额度组归属检查、模型提示、可勾选的额度组；为空表示不点火，设置页显示“不支持点火” |
| `Groups` | Magpie 不读取额度或只在要求时读取的服务的额度组，只有 key 和来源标签：没有读数时也要有额度组，点火要用它们作为目标。Antigravity 为 `antigravity:gemini-models`（Gemini）和 `antigravity:claude-and-gpt-models`（Claude / GPT），历史记录、`hidden_groups` 和点火的额度组设置都用这些 key |

`providers.Lookup` 按服务名或别名查找（忽略大小写，`_` 视同 `-`）。凭证列表中的服务名换成 `ID` 存进 `Cred.Provider`，原始写法存进 `Cred.HostProvider`。`loadCreds` 只接收 Magpie 服务 ID 为 `codex`、`claude`、`agy-cli` 的账号（`hostProviders`），其他账号只记 debug 日志：Magpie 自带的 `antigravity` 账号虽然也对应 Antigravity，但已由 agy-cli 插件取代，不监控。配置中用别名写的服务键在解析时换成 `ID`。

**窗口种类**：`quota.Window.Period` 是窗口长度，由各服务从数据中填入：Codex 的 `limit_window_seconds` 和 `Window-Minutes`，Claude 的额度记录窗口名。`quota.Kind` 先看周期（与 5 小时或 7 天相差 5% 以内），没有周期时按 ID 和标签判断。5 小时和 7 天窗口使用固定的 ID 和标签（`five-hour`、`seven-day`），其他长度的窗口带自己的 ID，标签为 `quota.PeriodLabel` 给出的长度，例如 `30d`。点火、图表和通知都按种类处理，所以没有当前 5 小时窗口的账号（例如 ChatGPT Pro）不点火；图表仍可显示所选范围内保留的 5 小时历史窗口。

**新增服务**：在 `internal/providers` 中新建一个文件，实现 `Fetch`（额度只来自 Magpie 时设 `Kept`，并在 `internal/magpie` 的额度记录转换中加上它的窗口），有额度响应头时实现 `Headers`，窗口填上 `Period`；能点火时填写 `Ignition`；把服务加入 `registry`，需要固定位置时把主额度组的名称加入 `groupOrder`；在 `internal/web/page.css` 中加上该服务的标签颜色（`--type-<id>-bg` 等）。同步更新 README 的服务表和本文档的主动查询、被动数据、点火请求和模型选择各节。

## 后台循环

`engine.Engine` 用一个后台循环串行处理查询、点火和通知状态；HTTP 取消、模型流 watchdog 和 Claude 后台刷新中等 Magpie 的请求（见“额度记录”的“后台刷新”）在独立 goroutine 中执行，不修改额度状态：

1. 程序启动后先等 5 秒（`startupDelay`），让同时启动的 Magpie 网关就绪。
2. 读取 `state.json`、通知收件箱和最近的历史事件（`openStores`）。实例锁在进程启动时已由 `main.go` 取得，见“进程和数据目录”。
3. 依次处理排队的被动数据、重置信号、到点的主动查询、Magpie 的额度记录（`pollKept`）、重置前后的查询、到期的点火、历史清理、新版本检查，在需要时开始 Claude 的后台刷新，并保存状态。
4. 计算下一次需要醒来的时间，在这之前等待新的被动数据、管理操作、配置变更，或后台刷新的保存请求和结果。

Magpie 停用插件时会重启插件宿主，Lamplighter 随宿主的进程组一起退出，所以没有“停用”状态。

`ObservePassive` 和 HTTP 接口不直接执行网络请求：前者只把读数放入队列（队列满时丢弃，丢一个被动样本没有影响），目前没有生产调用方，只有测试用它模拟被动读数，生产中的被动读数（Magpie 的额度记录由 `applyUsage`、点火响应头由 `applyGroups`）都直接应用；后者把操作交给后台循环并等待结果（`engine.dispatch`），最多 3 分钟；请求的 context 结束（如客户端断开）或引擎停止时立即返回，已交给后台循环的操作仍会执行完。检查版本和[读取重置记录](#重置排期和历史记录)例外，这两项在 HTTP 请求中访问外部站点，不经过后台循环。

新版本检查读取 GitHub API 的 `releases/latest`（不含草稿和预发布版本），后台循环开始工作后读一次，之后每 6 小时读一次，失败后 30 分钟重试。页面打开时调用 `check-update` 再读一次，距上次尝试读取（无论成败）不到 1 分钟（`releaseRecheckPeriod`）时不读：未登录的 GitHub API 每个地址每小时只能请求 60 次，GitHub 不响应时也不会让每次打开页面都等到超时。这次读取在处理请求的 goroutine 中进行，不经过后台循环，以免排在查询和点火之后；插件停止时请求随之取消。同一时间只有一个读取（`releaseMu`）：已有读取在进行时，页面的请求直接返回，后台循环不等待并在 30 分钟后重试；距上次成功读取不到 1 分钟时，后台循环也不读。请求使用与重置信号相同的出口（环境变量中的代理或直连）。版本号按数字逐段比较；最新版本比当前版本新时，状态接口返回 `latest_version` 和 `release_url`，页面在版本号右边显示更新图标。失败只记 debug 日志，保留上一次的结果。当前版本不是纯数字版本时（开发版本 `dev`、`0.0.0-dev.<commit>` 和预发布版本）不检查；最新 Release 的标签不是纯数字版本时视为没有新版本。

后台循环异常退出时，`supervise` 将 `running` 置为 `false`，结束等待派发的命令，记录日志并在 30 秒后重启。等待期间管理操作直接返回尚未就绪，MCP 返回 `state: "starting"`。重启后使用新的命令通道，读取类工具等待新一轮查询。`state.json` 存在但读不出（`store.ErrStateUnreadable`）时，`openStores` 返回错误，这一次运行在保存任何内容之前结束，同样由 `supervise` 30 秒后重试，不用空状态覆盖原文件；连续相同的错误只记一个 `error` 事件，每次重试都记 error 日志。`state.json` 无法解析（`store.ErrStateCorrupt`）时，原文件已改名为 `state.json.corrupt-<时间>`，引擎用空状态继续运行，记 error 日志和页面能看到的 `error` 事件。重启后从历史中读回的最近 7 天事件替换内存中的事件（`loadRecentEvents`），只有历史中没有的（如打开历史之前记下的）一并保留；合并后按时间排序，保留最新的 200 条，同一条事件不会出现两次。未恢复的 panic 会结束进程，页面和 tool 随之不可用，所以每个 goroutine 都有 `recover`。

### 生命周期

- 启动时读取 `config.json`；`PATCH /api/config` 保存并应用新的配置。无法解析的配置不会写入文件。
- 收到 SIGINT 或 SIGTERM 时取消后台循环，关闭监听，等已开始的配置写入完成后退出，见“进程和数据目录”。
- `instance.lock` 由 `main.go` 在读取任何数据之前取得，进程退出前释放，见“进程和数据目录”。

## 额度获取

### 主动查询

| 服务 | 请求 |
| --- | --- |
| Codex | `GET https://chatgpt.com/backend-api/wham/usage`，带 `Chatgpt-Account-Id` |

请求头常量在 `internal/providers/codex.go` 中，User-Agent 与 Codex CLI 一致。

Claude 没有主动查询（`Fetch` 为空，`Kept` 为真），`queryCredWith` 交给 `queryKept`，见“与 Magpie 的接口”的“额度记录”中的“Claude 的读取”。

Antigravity 没有主动查询（`Fetch` 为空），agy-cli 账号由 `queryKept` 读额度记录，带跟踪的查询还调用 `noteSignIn` 读 agy 登录的指纹（见“凭证问题”），见“额度记录”的“Antigravity 的读取”。对 `Cred.usageWithheld` 为真的账号（Magpie 服务 ID 在 `providers.UsageWithheld` 中，即不加载的 `antigravity`），`queryCredWith` 不读凭证、不查询，也不请 Magpie 刷新；带跟踪的查询（定时查询和手动刷新）只调用 `noteSignIn` 读 agy 登录的指纹（见“凭证问题”），然后返回成功。`pollKept` 跳过这些账号的卡，`applyUsage` 跳过它们的响应头。所以定时查询、重置前后的查询和手动刷新（页面、`POST /api/refresh`、MCP 的 `refresh_quotas`）都不为这些账号发请求，也不产生读取错误、额度样本和额度通知。`loadCreds` 按服务的 `Groups`（见“服务”）为这些账号建立没有窗口的额度组（`GroupView.withheld`），供状态接口、页面和点火使用；有窗口的额度组只由读数建立，所以这些账号不会再显示旧窗口。

token 来自 `host.Credential`。Codex 的 token 由 Magpie 或 Codex CLI 刷新，Lamplighter 不刷新；上游返回 401 时跳过本轮，等它们刷新。401 持续下去时按凭证失效处理；401 的正文说账号已停用时（如 `account_deactivated`）第一次就按账号停用处理，见“凭证问题”。非 2xx 的响应（包括 401）返回 `quota.HTTPError`：错误文字（显示在页面上）只带响应的前 300 个字节，`Body` 保留前 4096 个字节，供 `failure.Diagnose` 读取靠后的 `reason`。状态码为 401 的 `HTTPError` 在 `errors.Is` 中等同 `quota.ErrUnauthorized`。

查询时间对齐到绝对时间边界（`alignedAfter`），默认 300 秒间隔落在每小时的 `:00 / :05 / ... / :55`。不使用“上次时间加间隔”，以免时间点随启动时间漂移。

### 网络出口

`internal/egress` 让 Codex 的额度请求和 Magpie 对同一账号的请求使用同一个出口。`host.Credential.ProxyURL` 由 `internal/magpie` 按 Magpie 的规则（`ProxyOfLogin` 和 `netproxy`）确定：

1. `providers.json` 中该服务的 `accountProxies` 里该账号的代理（键为小写的账号名），否则该服务的 `proxy`。
2. 否则 `settings.json` 的全局代理 `proxy`。Magpie 的 `netproxy.For` 对发往厂商的所有请求都使用它，不看 `NO_PROXY`，所以照原样返回。
3. 都没有时为空，交给环境变量代理。这时 Magpie 自己使用环境变量或系统代理及其例外列表，并把它们作为 `MAGPIE_HTTPS_PROXY`、`MAGPIE_HTTP_PROXY`、`MAGPIE_NO_PROXY` 传给插件宿主（`netproxy.Env`），npm 外壳再映射成 `HTTPS_PROXY`、`HTTP_PROXY`、`NO_PROXY`（见“插件外壳”），所以 `NO_PROXY` 中的例外同样生效。`internal/magpie` 不把 `MAGPIE_*_PROXY` 当作账号的代理。

`direct` 表示直连。`@<id>` 是 Settings 中保存的代理，换成 `settings.json` 的 `proxies` 中该代理的地址和登录信息；这个代理已不存在、是 SSH 服务器或是代理组（`members` 非空）时返回错误，不改用其他出口。Magpie 按成员的健康状况和延迟选用代理组中的一个成员（`netproxy.groupMember`），Lamplighter 无法确定它当前用哪个，所以不取组条目中复制的第一个成员的地址。只写 `host:port` 时按 HTTP 代理处理。`egress` 按以下规则使用 `ProxyURL`：

- 支持 `http`、`https`、`socks5`、`socks5h` 代理；`direct` 或 `none` 表示直连。无法解析的地址返回错误（错误中隐藏用户名和密码），不退回其他出口。每个 `Egress` 最多缓存 32 个 `http.Transport`，超出时移除最久未用的一个并关闭它的空闲连接。代理协议和主机名中的 ASCII 字母不区分大小写；登录信息、路径、查询和 IPv6 区域标识保留大小写。`direct` 和 `none` 共用一个连接池。
- 为空时使用环境变量代理（`HTTPS_PROXY` 等），没有时直连。
- 每个请求的超时为 `request_timeout_seconds`。
- 只跟随同一主机（主机名和端口）的重定向，且不从 HTTPS 跟随到其他协议（`egress.SameHostRedirect`）；其他重定向不跟随，返回这个重定向响应。Go 跨主机重定向时只去掉 `Authorization` 和 Cookie，`Chatgpt-Account-Id` 等请求头会带到另一个主机；从 HTTPS 重定向到 HTTP 时这些请求头和地址会明文发出。

### 套餐

状态接口的账号带 `plan`（套餐名，未识别时为空）和 `default_weight`（多账号合计中的默认权重），由 `providers.PlanOf` 按保存的原始套餐值得出。原始值按 `auth_index` 存在 `state.json` 的 `plans` 中，插件重启后不必等到下一次查询。默认权重是账号额度相对于该服务最便宜付费套餐的倍数。

- Codex：取 `wham/usage` 返回的 `plan_type`，每次主动查询都更新，不另发请求。套餐名与 Codex CLI 的状态页一致（`codex-rs/tui/src/subscription.rs`），默认权重为价格除以 Plus 的 20 美元：`prolite`（Pro $100）和 `self_serve_business_prolite`（Business Premium）为 5，`pro`（Pro $200）为 10，`promax`（Pro $500）为 25，`free` 和 `go` 为 0.1，其余为 1；Business（`team`）、Enterprise 和 Edu 席位的额度与 Plus 相同。未知的 `plan_type` 以原值作为套餐名，权重为 1。
- Claude：取 Magpie 额度卡的 `plan`（Magpie `internal/provider/account.go` 的 `claudePlanShown`），`takeKept` 记录卡上给出的套餐，读取时间不变也记录，不另发请求。更早的正常卡除外，见“Claude 的读取”。套餐和权重：`pro` 为 Pro（1），`max` 为 Max 5x（5），`ultra` 为 Max 20x（20），`team`、`enterprise` 为 Team、Enterprise（1），其他值以原值作为套餐名，权重为 1。0.1.12 及更早的版本在 `plans` 中保存的是 Claude 账号资料中的组织类型和额度档位，以空格连接（如 `claude_max default_claude_max_20x`），`claudePlan` 仍按原规则命名：`claude_pro` 为 Pro，`claude_max` 的档位含 `20x`、`5x` 时为 Max 20x、Max 5x，都不含时为 Max（5），`claude_team`、`claude_enterprise` 为 Team、Enterprise。与卡的套餐名相同时，升级后第一次读到卡不算套餐变化。没有档位的 Max 分不出 5x 和 20x，从它变成卡的 Max 5x 或 Max 20x 时视为同一套餐（`providers.SamePlan`），不记套餐变化，也不重建提醒基线；保存的原始值照样换成卡的值，默认权重按新套餐计算，例如 Max 变成 Max 20x 时从 5 变成 20。
- Antigravity：取 Magpie 账号列表（`GET /v1/magpie/accounts`）中这个账号的 `plan`，由 agy-cli 插件给出，加载账号时存进 `Cred.MagpiePlan`，每次读取账号列表后记录（`noteMagpiePlans`），不另发请求。`Google AI <名称>` 取后面的名称，例如 `Google AI Pro` 为 Pro；`Antigravity Starter Quota`（没有付费套餐）和 `free-tier` 为 Free；`g1-<名称>-tier` 取中间的名称并大写首字母；其余以原值作为套餐名。Magpie 额度卡上的 `plan` 不用：没读过的账号没有卡上的套餐，账号列表每次都给出。Google 没有公布各套餐额度的倍数，权重都是 1。2026-11-26 在 Google AI Pro 账号上实测为 `Google AI Pro`。
- 其他服务没有套餐，默认权重为 1。

**套餐变化**：`engine.notePlan` 在处理额度提醒之前读取套餐。保存的原始值变了，并且新旧套餐名不同时，`engine.planChanged` 记录 `plan_change` 事件，把待发送的通知记在 `plans` 的 `notice` 中，并把这个账号所有窗口的通知基线标为 `rebase`。`notify.Alerts.ProcessGroup` 遇到 `rebase` 的窗口时与第一次看到的窗口一样只记录基线，不推送，但保留已发送的重置前提醒（`reset_notices`）和 `ended_reset`，所以同一次重置不会再提醒一次。新套餐的额度与旧套餐无关：不重新记录基线的话，到期后免费账号的新 7 天额度会被当成恢复，续订后恢复的原有额度会被当成下降。`plan` 类通知（`timeSensitive`）随每次主动查询（Claude 为每次读到卡）发送，失败时重试 1 小时（`planNoticeAge`）；通知送达前套餐又变回原来的，两次变化都不推送。第一次读到套餐（原来没有保存的值）时只保存，不推送。Claude 账号的新读数先记录卡上的套餐（`applyKeptQuota`），再处理额度提醒，所以套餐变化后的窗口按新基线比较。

### 被动数据

被动数据有两个来源：Magpie 的额度记录（`KeptQuotas`，见“与 Magpie 的接口”），以及 Codex 点火响应的响应头。Claude 账号只有额度记录：Claude 的服务定义没有 `Headers`，网关写在 Claude 点火响应上的额度响应头不读（原因见“点火”的“请求”），Fable 等窗口只来自 Magpie 卡片上有的窗口。响应头按下表解析：

| 服务 | 响应头 | 窗口 |
| --- | --- | --- |
| Codex | `X-Codex-Primary-Used-Percent`、`-Reset-At`、`-Reset-After-Seconds`、`-Window-Minutes`，`Secondary` 同理 | 按窗口长度区分，300 分钟为 5 小时，10080 分钟为 7 天，其他长度各自成为一个窗口；没有长度时 Primary 为 5 小时、Secondary 为 7 天 |

Antigravity 的响应头里没有额度，被动数据只有 Magpie 的额度记录。

被动数据只更新响应头里有的窗口，主动查询结果替换整个凭证的额度组及窗口；未返回的额度组保留空组，避免被动响应头重新补回。主动结果缺席的持久化窗口基线标记 `Rebase`，跨重启保留；窗口重新出现后的第一次读数只作为新起点，不触发恢复或重置前提醒。窗口消失本身不发送通知；没有 5 小时窗口时 `collectTargets` 跳过点火，恢复后自动继续。管理历史仍包含过去出现的所有窗口，由页面决定显示哪些窗口。额度组有过主动查询结果后，被动数据只更新那次结果中出现过的窗口，不新增窗口：ChatGPT Pro 账号的额度接口只返回 7 天窗口，页面上却出现过一个没有重置时间、一直是 100% 的 5 小时窗口，它只能来自响应头。最近一次成功主动查询的窗口集合保存在 `state.json` 的 `groups.active_windows` 中：`null` 或字段缺失表示尚未确认，空数组表示已确认整组缺席。被动数据只接受保存集合中的窗口，启动后首次主动查询失败也沿用该集合；只有新的成功主动查询能恢复缺席窗口。旧状态缺少 `active_windows` 时，优先从非空且格式有效的 `plans.windows` 恢复集合；这个签名只在成功主动查询后写入，组未出现在签名中表示该组缺席。空签名无法区分尚未查询和主动返回空集合，不作为迁移依据。无法可靠迁移的已有组在首次主动查询成功前，禁止被动数据新增窗口；当前内存视图中已有的窗口仍可更新，首次成功主动结果只建立新的通知基线。迁移能确认缺席的旧窗口同样标记为首次返回时重建基线，即使旧文件尚未设置 `Rebase`。此限制在加载时标记，不通过通知基线、`Rebase` 或点火观测推断窗口存在与否。状态文件中没有的真正新组允许被动数据先建立窗口。服务新开的窗口要到下一次主动查询才出现。Claude 账号没有主动查询，以上限制不适用：额度记录可以新增窗口（`applyGroupsFrom` 的 `limited`），新读数中没有的窗口被移除，见“额度记录”的“Claude 的读取”。点火响应的 `-Reset-After-Seconds` 从收到响应的时刻起算。

每个窗口记下当前读数的读取时间（`WindowView.ReadAt`）：主动查询为查询开始的时刻，Magpie 的额度记录为它的读取时间（`KeptQuota.ReadAt`），点火确认读到的响应头为成功的那次点火请求发出的时刻。被动数据的读取时间早于窗口当前读数时，`applyGroups` 丢弃这个窗口的读数；一组窗口全部被丢弃时，不写历史样本，也不处理通知。多个请求并发时，先开始、后结束的长请求会在较新的读数之后带回较高的额度；额度下降较快时，两者相差可能达到 `RecoveryJump`，会被当成恢复，同一档提醒会再推送一次。主动查询结果不受这条规则限制。

**显示来源**：以上规则按 `applyGroups` 的 `source` 处理读数，Magpie 的额度记录都作为被动数据处理。状态接口窗口的 `source`、历史样本的 `s` 和 MCP 返回的 `source` 用另一份显示来源（`WindowView.Shown`，由 `shownSource` 在应用读数时确定），它只在额度只来自 Magpie 的账号（Claude 和 agy-cli）上与处理来源不同：

- agy-cli 账号来自 Magpie 的读数都显示为主动：Magpie 只在被要求时读取这些账号，不从转发的请求中记下读数。
- Claude 账号的读数，Magpie 的读取时间（`WindowView.MagpieReadAt`）等于 Lamplighter 上次请 Magpie 刷新带回的新卡的读取时间时，显示为主动。后台刷新、页面的“刷新”和“立即刷新全部”、MCP 的 `refresh_quotas` 都由 `settleRefresh` 应用刷新带回的卡；Magpie 回答刷新没有出错时，它在应用期间用 `keptRefreshing` 标出这个账号和刷新前已应用的读数的读取时间（`settleRefresh` 的 `before`）；`applyKeptQuota` 应用的卡比上次应用的读数新、也比 `before` 新时，在应用之前把卡的读取时间记入 `state.json` 的 `kept_refresh.<pin>.refreshed`。只比较上次应用的读数不够：账号在刷新期间被关闭再开启时，`loadCreds` 清掉了它上次应用的读取时间，刷新后读到的旧卡会再应用一次，它不是刷新带来的。重启后再次应用同一张卡仍显示为主动，之后 Magpie 从 Claude Code 的回复中记下的新读数恢复为被动。刷新没有带来新读数（`staleRefresh`）时不记；点火的确认读取（`queryKept`）和定时读取额度记录（`pollKept`）不是刷新，也不记。Lamplighter 分不出 Magpie 自己运行的 `/usage`（如用户在 Magpie 中刷新），这样的读数显示为被动；刷新期间 Magpie 交回的如果是从回复中记下的读数，也显示为主动。

其他读数的显示来源与处理来源相同：Lamplighter 的主动查询为主动，点火响应头和 Codex 账号的额度记录为被动。凭证过期的 Codex 账号由 Lamplighter 请 Magpie 刷新后带回的卡也显示为被动。

跳过规则（`shouldSkipActive`）：响应头里没有额度的服务（Antigravity）和没有主动查询的服务（Claude）不跳过。其他服务在查询时刻前 `passive_skip_seconds` 秒内有被动数据，且距上次主动查询不足 `passive_skip_max_minutes` 分钟时跳过。只看查询时刻之前的一小段时间，最坏情况下两次数据间隔为查询间隔加 `passive_skip_seconds`。手动刷新不跳过。

## 点火

`ignition.enabled` 默认关闭（`config.Default`）：点火会用用户的账号发送模型请求，由用户自己开启。配置文件中写了 `ignition.enabled` 时按文件的值。

### 全局重置点火

`ignition.agy_reset` 默认关闭。启用条件见[配置](./configuration.md#自动点火)。后台和通知转发共用一次 Agy Reset 查询，启用这项点火时不跟随重定向。`pollResetFeeds` 将可处理的公告交给主循环，主循环在本轮账号和额度读取之后、定时点火之前调用 `igniteAgyResets`。页面查询、通知是否送达、账号实测回升都不触发它。

1. **筛选公告**。`agySignal` 只认 `reset_completed`、`global` 或 `global_and_banked`、置信度至少 0.9。取 `completedAt` 与 `effectiveAt` 中较早的时间；二者都缺失或为 `null` 时，取 `announcedAt` 作为筛选旧拒绝的界线，不作为实测或站方重置时间。这可能把实际重置后、公告前的拒绝也算作旧拒绝。跳过未来、时间无效或超过一小时的记录。`gemini`、`third_party`、`all_models` 分别对应 Gemini、Claude / GPT 和两个组，`named` 只按裸模型 ID 精确匹配。跳过模型范围未知的记录。套餐范围是 `unknown` 或 `all` 时不区分套餐，指定套餐时按账号列表中的套餐匹配。重置后仍读到额度用完，或有公告范围外的窗口用完时不处理。限额记录本身不说明是哪一个窗口。
2. **先记录再请求**。`newAgyResets` 首次成功读取只记当前时间和已见记录。之后只收重置时间界线晚于起点的公告，按 `signalId` 去重，缺失时使用 `notify.RecordKey`。`state.json` 保留最近 100 个标识和起点，独立于通知。公告可能乱序到达，只在丢弃旧标识时把起点移到当前时间，防止重放。一次取回多条公告时，每个账号的每个模型只取匹配的最新一次。保存失败则撤销本次记录，不发请求，下次轮询可重新判断。保存后进程中断，重启不补做。停用时主循环清除起点，下次开启重新记录。
3. **核对单个暂停**。从本地限额记录、已选额度组和 Magpie 列出的 `agy-cli/` 模型取交集，排除图片模型，不按定时点火的候选顺序挑选；如果配置了模型，只用指定模型。先核对登录，遇到凭证问题或无法确认为额度查询被拒的读取错误时跳过。`LiftAgyRest` 只接受本机回环网关。`limit-notices.json` 必须有同账号、同模型的 `plugin:agy-cli` 额度拒绝（`quota`、429），严格早于界线、尚未到期。重新核对账号已启用，向 `GET /v1/magpie/told?agent=plugin:agy-cli&user=…` 查询网关此刻可因额度恢复而重试的模型，要求包含目标且不含代表整号的空字符串。此列表也可能包含余额不足的暂停，因此还要排除 `rests.json` 中该模型或整号仍有效的暂停。重读文件核对拒绝时间和到期时间，才以 `{"key":"agy-cli@<小写账号名>/<模型>"}` 请求 `POST /v1/magpie/unrest`。插件不改写 Magpie 文件。网关不支持按拒绝时间有条件地解除暂停，最后一次检查和解除之间若同一模型出现新暂停，仍可能解除新暂停；网关未能写入文件时，文件也可能过时。
4. **一次点火**。只有 `lifted: true` 才继续。再次核对登录，使用正常点火的请求体和账号锁定，不换模型或账号。解除和点火分别通过 `admit` 和 `mayResetLocked` 检查当前设置，关闭选项时撤销尚未收到响应头的请求。已解除的暂停无法撤回；若响应丢失，不补发。从列出模型起的一分钟内，可以开始处理新模型。之后不再开始新一项，写日志说明，已经开始的照常完成。单次解除最多 15 秒，单次点火最多两分钟。点火成功按普通成功记录，失败不为这次公告安排重试；凭证失效和停用照常阻止后续点火。事件 `ignite`、`ignite_failed` 或凭证问题引起的 `ignite_paused` 带 `agy_reset: "1"` 和模型。点火请求落在定时点火的十分钟内时，关闭这个目标的当前时刻，避免同一时刻重复发送。等待响应头时撤销的请求也可能已经送达，因此同样关闭该时刻。后续时刻仍按普通规则判断，不改额度读数或推断恢复。日志汇总本轮收到的全局重置公告数、匹配的限额记录数和已确认解除的暂停数。

### 时间

除全局重置点火外，自动点火按每天固定的时刻表进行。时刻从 `start_hour` 起每 5 小时一个（`ignite.SlotInterval`），最后一个不晚于 `end_hour`（`ignite.Schedule.daySlots`）；`end_hour` 不晚于 `start_hour` 时，时段延续到第二天的 `end_hour`，第二天 `start_hour` 的时刻算第二天的。默认设置下时刻为 07:00、12:00、17:00、22:00。时刻按插件的时区取本地整点，按钟点计算（`ignite.Schedule.SlotHours`，与页面的 `ignitionSlots` 相同）：钟点为 `start_hour`、`start_hour` 加 5……，不超过 `end_hour`（不晚于 `start_hour` 时加 24），夏令时切换时仍是同样的本地时间。夏令时跳过的钟点（如纽约 3 月第二个星期日的 02:00，或 `Australia/Lord_Howe` 10 月第一个星期日只跳过半小时的 02:00）当天没有这个时刻，不顺延：`time.Date` 把跳过的时间顺延到之后，所以只有本地时间正好是这个钟点的 0 分 0 秒才算时刻；时段的结束也按钟点算（`endHour`），所以跳过的钟点不会把只有一小时的时段扩成一整天。

**每一格都点**：每个时刻向每个可以自动点火的目标发一次点火请求，不判断它的 5 小时窗口这时是否在计时，只跳过额度已用完的窗口（见下文“5 小时额度用完”）。窗口已在计时时，这个请求不改变它的重置时间，代价只是一个很小的请求；窗口没在计时时，它开始一个新窗口。所以各账号的窗口对回整点，错过的时刻不补点，等下一个时刻。这样不需要判断窗口状态：滑动占位、读数中过了的重置（`quota.Window.Elapsed`）、agy-cli 的占位窗口、读数早于上次成功、Magpie 读不出重置时间，这些都不影响还有额度的窗口的点火。

**发送时间**（`ignite.Schedule.Due`）：取“这个时刻”“上次点火成功加 5 小时”“读数中 5 小时窗口的重置时间”三者中最晚的一个，再加 `grace_seconds`。后两项只有晚于这个时刻、且加上 `grace_seconds` 不晚于时刻之后 9 分钟（`sendBy`：10 分钟的容差 `ignite.SlotTolerance` 减去留给模型列表和请求本身的 1 分钟 `ignite.SendMargin`）时才参与；更早的（已过的、旧的）、更晚的（占位的、还远的，或离容差终点太近的）直接不看，不夹到容差终点。例如上次成功在 07:09:59、`grace_seconds` 为 3 时，12:09:59 加 3 秒晚于 12:09，这一项不算，请求在 12:00:03 发出，落在那次成功开的窗口中。所以上一个时刻点出的窗口（重置在这个时刻之后几秒）等它重置后再点，而还有额度时，错误或过时的重置时间最多让请求推迟到 `sendBy`，不会让这个时刻被跳过，计划的时间也不会落在容差终点上，定时器晚醒一点就错过。`grace_seconds` 最大 300（`config.MaxGraceSeconds`），配置中更大的值在读取时改为 300 并写一条日志，所以“时刻加 `grace_seconds`”总在 `sendBy` 之前。冷却、重试和成功后保持期的结束（`HeldUntil`，几项同时有效时取最晚的一个）晚于这个时间时等到它结束，晚于 `sendBy` 时跳过这个时刻，等下一个。跳过的时刻对这个目标关闭：保持期在这个时刻的容差内（`sendBy` 之后、容差终点之前）结束时，`ignite.Schedule.Plan` 和 `RecordFailure` 把这个时刻记在 `state.json` 的 `closed_slot_epoch` 中，`Due` 不再选它。例如 12:04:30 第一次临时错误，12:09:30 重试晚于 12:09，事件写下一个时刻 17:00；12:09:31 主循环被别的事唤醒时，重试已经结束、容差还没结束，这个时刻仍不发送。没有 `closed_slot_epoch` 的旧 `state.json` 在加载时补记（`ignite.Schedule.CloseFailedSlot`，`openStores` 中的 `closeFailedSlots`）：最后一次失败落在当前时刻的容差内、这个时刻之后没有成功、失败的重试（`RetryEnd`）晚于这个时刻的 `sendBy` 时，把这个时刻记为关闭。所以上面的例子在 12:09:31 换用新版本启动时，12:00 这一格同样不发送，等 17:00。没有读数的目标（Magpie 不读取额度的 Antigravity 账号）只看时刻和上次成功。默认设置下，第一次点火在 07:00:03，链上的下一次在上次成功 5 小时后再加 3 秒。

**计划不往前提**：主循环算出一个还没到的发送时间时，把这个时刻和这个时间记在 `state.json` 中这个目标的 `plan_slot_epoch`、`plan_due_epoch`（`ignite.Schedule.Plan`）。同一个时刻里，发送时间取新算出的和记下的两者中较晚的一个，只能维持或推后，不会往前提：例如 12:05 重置、`grace_seconds` 为 60 时计划在 12:06，12:05:10 的读数里这个重置没有了（`renewElapsed` 换上的回满窗口，Magpie 暂存的满额卡，或 Codex 重置后的滑动占位），请求仍等到 12:06，不在 12:05:10 发出。记录在重启后仍有效，换到下一个时刻就不再用。定时点火只在当前时间不早于发送时间时发出，不提前。

**找不到时刻**：`Due` 从当前时间往后找，范围覆盖最长的保持期：到 `HeldUntil` 那天之后再 3 天，所以很长的成功后保持期（`post_success_hold_seconds` 最大 86400 秒，`config.MaxIgnitionWaitSeconds`）也找得到它之后的第一个时刻。失败不会让目标等过下一个时刻（见“失败分类和保护”）。找不到时返回零值，表示未知（合法配置下不会出现）：不再用第二天的 `start_hour` 代替，`next_due` 和 MCP 的 `next_ignition` 为空，失败事件写“重试时间未知”（参数 `retry_unknown`，页面 `ev_retry_unknown`）。

**一个时刻一次**：一个时刻有了成功的点火（`last_success_epoch` 不早于这个时刻，手动点火也算），这个时刻就结束，等下一个时刻。上次成功的时间是成功的那次请求发出的时间（`sentResponse.sentAt`，窗口从这时开始计时），不是流和确认结束的时间，所以“上次点火成功加 5 小时”与那个窗口的重置一致，不会每格往后推几秒到几十秒；没有发送时间时用记录成功时的时间。上次成功存在 `state.json` 中，所以重启后同一个时刻不重复点火。一轮点火中每个目标点完就保存一次 `state.json`（`performDue`），不等整轮结束：后面的目标确认期间进程崩溃或主循环 panic 时，前面目标的成功已经写下，重启后不会在同一个时刻再点它。

**每个目标重新取**：一轮点火开始时列出目标，点每个目标前再按它当前的额度组取一次（`liveTarget`）：确认前一个目标时 `waitWithUsage` 可能已经应用了这个目标的新读数，例如 7 天窗口用完、5 小时重置改到时刻之后、卡变成读不到。按新读数重新判断资格（读不到、凭证、7 天用完）和发送时间；准入（`mayIgniteLocked`）也看各窗口是否用完，包括 5 小时窗口。失败按“失败分类和保护”重试，只在这个时刻的容差内；失败事件写的是实际的重试时间：重试落到下一个时刻时（包括重试被截到下一个时刻），文字为“下一个点火时刻 MM/DD HH:MM 重试”，参数带 `retry_at`，页面显示同样的说法（`ev_retry_slot`）。

自动点火、引擎的唤醒时间（`nextDue`）、状态接口的 `next_due`、页面点火表的“下次点火”和 MCP 的 `next_ignition` 都按 `Schedule.Plan` 计算。主循环通过 `Engine.dueAt` 记录计划，`refreshTargets` 发布调度状态的副本。`Status` 在同一把锁下取得窗口、凭证暂停状态和调度副本，`targetViewsLocked` 按这份窗口重新计算阻塞原因和下次时间，不修改计划。手动点火不按时刻表。

**不点的目标**：自动点火关闭、服务或额度组没有选上点火（`ignitionTarget`）、凭证失效（`credentialBlocked`，agy-cli 账号按 agy 的登录指纹恢复，见“凭证问题”）、熔断、不在某个时刻的容差内（准入）、5 小时以外的窗口用完（见下文），5 小时额度用完且时刻在重置之前（见“5 小时额度用完”），以及 Claude 账号读不到额度（`keptHeldLocked`）：卡标明读取失败、要求重新登录或 Magpie 没有这个账号的卡（`keptTrouble`）时目标带 `held: unread`，`nextDue` 跳过它，准入不放行，状态接口的 `next_due` 为空，页面在点火状态中显示“等待 Magpie 读到额度”；额度组被保留、没有窗口时（见“额度记录”的“Claude 的读取”）显示“暂停（读不到）”或“暂停（登录失效）”。Magpie 给出可用的读数后恢复，在下一个时刻点火，不补点。手动点火不受影响。“读不到”只指 Magpie 明确给出的结果：卡标明读取失败或要求重新登录，或者额度记录读取成功、其中没有这个账号的卡。Magpie 的额度记录接口本身不通（超时、连接失败）时不算读不到，账号沿用上一张正常读数，照常自动点火：点火请求同样经 Magpie 发出，接口不通时点火本身多半失败，按“失败分类和保护”处理。agy-cli 账号读不到时照常点火，与 0.1.16 相同：Magpie 只在要求时读取它，卡上的错误不暂停自动点火，也不当作需要重新登录（`magpie.SignInRequired` 只看 Claude 的卡）。

Magpie 不读取额度的账号（Antigravity）和 agy-cli 账号的额度组可以没有窗口，照样是点火目标。`loadCreds` 清掉这些额度组在 `state.json` 中旧读数留下的滑动占位标记和观测（`rolling_reset`、`reset_observation`）；agy-cli 读数的 5 小时窗口不经过 `ignite.Observe`（`applyGroupsFrom`）。状态接口中 Magpie 不读取额度的账号的目标带 `usage_withheld: true`，`reset` 为空，`rolling` 为假；agy-cli 账号的目标带 `read_when_asked: true`。点火之后 Magpie 不会因点火而读取 agy-cli 账号，下一个时刻按上次成功加 5 小时等待（落在容差内时）。

**agy-cli 未开始的窗口**（只用于显示）：agy 把还没开始的 5 小时窗口显示为满额、重置在读取后 5 小时的窗口。同时满足以下三条时按占位处理（`askedPlaceholder`）：剩余 100；重置时间减 Magpie 的读取时间不少于 5 小时减 10 分钟（`placeholderSlack`，与 Magpie 预热判断空闲窗口的 10 分钟相同）；不是上次点火成功所开的窗口，即重置时间不在上次成功加 5 小时的前后 10 分钟内。按读取时间判断，不按当前时间。没有上次成功的记录时第三条视为成立。

- **虚拟重置**（`askedVirtual`，额度组的 `placeholder`）：占位的重置时间是编出来的，不论 Magpie 在上次成功之前还是之后读到它：卡片和点火表都不显示这个重置时间（状态接口窗口和目标的 `reset` 为空），点火计划也不用它。点火表每次刷新（`refreshTargets`）先按当前的上次成功重新判断占位，再取目标，所以点火成功使窗口不再算占位时，同一份状态里窗口、目标的 `reset` 和 `next_due` 一致：例如 07:03 读到满额、重置 12:08 的窗口，07:04 点火成功后窗口和目标都显示 12:08，下次点火为 12:08:03（`targetLocked` 给占位目标的重置为空，等同于没有已知重置：07:03 读到满额占位、虚拟重置 12:03、`grace_seconds` 为 3 时，下次点火是 12:00:03，不是 12:03:03），重置前提醒也不按它发（`processAlerts` 交给提醒的窗口没有重置时间）。agy-cli 账号的提醒只用能确认是真实窗口的重置：用过的窗口（剩余低于 100）、离读取不到 5 小时减 10 分钟的，或上次成功开的窗口。例如 16:27 读到 21:27 的占位、17:05 点火成功后没有新读数，20:27 不发提前一小时的提醒，那时真正在计时的窗口在 22:05 重置。
- **重置和耗尽事件**（`recordQuotaTransitions`）：占位的重置时间按未知处理。前后两次读数都是占位时（例如间隔超过 5 小时的两次刷新）不记重置；用过的窗口重置后读到占位时照常记重置，但事件不带 `reset`；占位之后窗口开始也不算重置。
- **窗口未开始**（`askedRolling`，额度组的 `unstarted`）：读取时间晚于上次成功的占位：状态接口的目标 `rolling` 为真，页面点火表显示“窗口未开始”，`list_quotas` 的 `started` 为 `false`。读取早于上次成功的占位说明不了那次成功开的窗口，`started` 为空（不知道）。

主循环在应用读数和刷新点火表时算出这两项，存在额度组中（`notePlaceholderLocked`），状态接口和 MCP 在 `engine.mu` 下读它们，不读 `state.json` 的内存副本（`e.state` 只由主循环读写）。agy-cli 账号的 `list_quotas` 判断 5 小时窗口是否已开始也按 10 分钟：重置时间距读取不到 5 小时减 10 分钟时已知开始，否则（不是占位时）`started` 为空；Codex 和 Claude 仍按 2 分钟。

额度组是否为点火目标由 `ignitionTarget` 判断：有 5 小时窗口（Magpie 不读取额度的账号和 agy-cli 账号的额度组可以没有窗口，同样算），服务开启监控（`monitor`）和点火（`ignite`），额度组被选中（`groupIgnitable`）。有额度组勾选项的服务（`providers.Ignition.Groups`，目前只有 Antigravity）按配置中的 `groups` 选择：空数组表示一个都不选，字段省略或为 `null` 时使用 `DefaultGroups`；页面保存时总是写出勾选结果的数组，取消最后一个勾选即保存 `[]`。其他服务的 `groups` 为空时选择全部额度组。自动点火、手动点火、每个自动点火请求的准入和 `magpie_warmup` 共用这条规则。

定时点火在每个请求（包括换下一个候选模型）发出前都重新读取配置：`ignition.enabled` 仍开启，当前仍在某个点火时刻的容差内（`ignite.Schedule.InSlot`：从这个时刻到它之后 10 分钟，也看前一天的时段延续到今天的时刻；夏令时跳过的钟点没有时刻，按真实的本地时分判断，所以 `Australia/Lord_Howe` 从 02:00 跳到 02:30 的那天，02:30 到 02:40 不准入），账号仍在凭证列表中，额度组仍是点火目标（`engine.mayIgniteLocked`）。这项检查与登记在 `engine.mu` 下一次完成（`engine.admit`），登记的请求记在 `Engine.admission`。`engine.Configure` 在同一把锁下换上新配置后调用 `withdrawLocked`：新配置下目标不再满足条件时，取消这个请求的 context（原因为 `errIgnitionWithdrawn`），尚未发出的请求不再发出，正在等待响应头的请求被取消。收到响应头后请求已到达厂商，准入结束：网关不再按这个 context 取消请求，非 2xx 的错误正文照常读完（见“与 Magpie 的接口”）。`OpenModelStream` 带回了上游状态码时，即使撤销与响应头同时发生，也按上游的结果处理（401、403 照常进入凭证问题）；未收到状态码，或撤销恰好赶上 2xx 响应头、读取正文返回 `context.Canceled` 时，按撤销处理，关闭可能已打开的流。锁只保护检查和登记，不在持锁期间等待网络。引擎停止后（`engine.Engine.Cancel`）不再准入，已登记的请求被取消，调用日志的 `end_reason` 为 `canceled`。不满足条件或被撤销时放弃这一轮中尚未发送的请求（`errIgnitionWithdrawn`；只因过了时刻的容差时为包装它的 `errSlotClosed`，“已过这个点火时刻的 10 分钟容差，等下一个点火时刻”，例如换候选模型时已过 12:10），调用日志的 `end_reason` 为 `withdrawn`，只记一条 info 日志，不计失败。一轮点火可能因候选模型和确认持续数分钟，用户在这期间关闭点火或监控、取消额度组时，后续目标和候选模型都不再发送。手动点火（`POST /api/ignite`）不经过准入，不受 `ignition.enabled` 影响，按精确的额度组 key 查找目标。

同一额度组中有 5 小时以外的窗口用完（剩余 ≤ 0.01%）且尚未到重置时间时，定时点火跳过这个额度组，不尝试、不计失败、不推送；引擎在该窗口的重置时间醒来，由下一次查询确认额度是否恢复。页面在点火状态中显示被哪个窗口挡住（`blocked_window`、`blocked_until`）。手动点火不受此限制。

**5 小时额度用完**：5 小时窗口用完（剩余 ≤ 0.01%）时，重置之前的请求都会被拒绝，所以自动点火跳过重置之前的时刻：不发请求、不计失败、不推送。`usedUpReset` 给出用完的窗口的重置时间，`Schedule.Plan` 把“重置加 `grace_seconds`”（`UsedUntil`）当作保持期：不晚于某个时刻之后 9 分钟时，在这个时刻等到它结束再点；更晚时跳过这个时刻。例如 12:00 时额度已用完、13:30 重置，12:00 不点，下一次是 17:00。

- 额度在时刻的容差内提前恢复时，这个时刻照常点。
- 重置在时刻之后 10 分钟内、但加上 `grace_seconds` 晚于 9 分钟时，从重置前 10 分钟起把这个时刻记入 `closed_slot_epoch`：重置后的读数会先于 `grace_seconds` 结束显示额度已恢复，不记下来就会在这个时刻提前发送。
- 重置时间未知，或比现在晚 5 小时 10 分钟以上（5 小时窗口不会这么晚重置）时不跳过，照常发出请求。
- 准入同样检查：选定目标之后才读到额度用完时，不再发送。
- 有时刻因此被跳过时，状态接口的目标带 `blocked_window: "5h"` 和 `blocked_until`，`next_due` 是重置之后的时刻，页面在点火状态中显示“5 小时额度已用完”。
- 读数还没反映出额度用完时，请求照常发出，被拒后按“失败分类和保护”处理。手动点火不受此限制。

**滑动占位**：有些服务在窗口尚未开始时返回“当前时间加 5 小时”的重置时间，并且每次查询都向后移动。`ignite.Observe` 用连续两次观测判断：重置时间距当前约 5 小时（误差 120 秒），且两次观测间的移动量接近经过的时间（误差为经过时间的 2%，在 3 到 10 秒之间）。点火响应头中的读数来自真实请求，请求本身会开始窗口，所以这种观测永远不是滑动占位。Magpie 的额度记录（`kept=1`）可能来自 Magpie 自己的额度查询，不说明窗口已经开始，所以与主动查询一样判断，观测时刻取读数的读取时间（`applyGroupsFrom` 的 `requested` 为假）。读数不改失败状态，见“失败分类和保护”。滑动占位只用于显示（点火表的“窗口未开始”、`list_quotas` 的 `started`）和点火的确认（占位的重置不算新窗口），不影响点火时间：它的重置在 5 小时之后，不在时刻的容差内。7 天窗口也会这样后移。

### 请求

点火通过 `host.Host.OpenModelStream` 经 Magpie 网关发送，`Account` 为账号的 pin，`Protocol` 为下表的入口协议，`Model` 为网关的模型 ID（`<服务>/<模型>`，见“模型选择”）。请求体由各服务的 `Ignition.Body` 给出，经 `providers.Request` 编码。各服务的请求如下：

| 服务 | 入口协议 | 网关路径 | 请求要点 |
| --- | --- | --- | --- |
| Codex | `openai-response` | `POST /v1/responses` | `reasoning.effort: none`，`tools: []`，`stream: true` |
| Claude | `claude` | `POST /v1/messages` | `stream: true` |
| Antigravity | `openai` | `POST /v1/chat/completions` | `temperature: 0`，`reasoning_effort: none`，`stream: true` |

所有点火请求都省略输出 token 上限字段。唯一的提示词由 `providers.TriggerPrompt` 给出：

```text
Reply with only OK. Do not think, do not use tools, do not do anything else.
```

`internal/magpie` 的点火请求（`gateway.go`）经“网关请求”一节所述的客户端发送：

- **锁定账号**：请求头 `X-Magpie-Account: <pin>`。pin 含非 ASCII 字符时按百分号编码发送，Magpie 会解码。锁定后网关只尝试这个账号，不换账号重试；账号不能接受时由网关直接回答，见“失败分类和保护”。
- **错误状态码**：网关返回非 2xx 时，`OpenModelStream` 返回该状态码和响应头，以及 `gatewayError` 给出的 `host.Error`。错误正文在收到响应头后用独立的 10 秒期限读取（`errorBodyWait`），读到一半被截断时状态码照样返回。
- **模型列表**：`Models` 读 `GET /v1/models` 的 `data[].id`，最多读 16 MiB，整次调用 20 秒超时。没有服务前缀的 ID（用户在 Magpie 中开启了只列出模型名）按 `owned_by` 补上前缀；`data` 缺失或某项没有 `id` 时返回包装 `host.ErrFormat` 的错误。

Claude 账号的请求在 Magpie 中由本机的 Claude Code 转发（Magpie 文档 `docs/subsystems/claude-subscription-bridge.md`，源码 `serveClaudeSubscription`）。`X-Magpie-Account` 在选择候选账号时生效（`pinTo` 在转发之前执行），Claude Code 随后在该账号保存的配置目录中运行，所以锁定对这条路径同样有效。Claude Code 向 Anthropic 发送真实的模型请求，按 Anthropic 的规则这会开始 5 小时窗口；请求带有 Claude Code 自己的系统提示词，输入 token 比直接请求多。网关把 Claude Code 报告的额度写回响应头 `anthropic-ratelimit-unified-{5h,7d,7d_oi}-{utilization,reset}`（`limitHeaders`），在请求到达时和回复开始时各写一次。这些值是 Magpie 为这个账号记下的额度，可能是别的请求开始的窗口，网关在等待 Claude Code 启动期间提前发出响应头时还是请求之前的读数，所以 Lamplighter 不读这些响应头，Claude 的点火只由“确认”中读取的额度记录确认。以上来自 Magpie 源码和文档，尚未用真实账号验证。

### 流式执行与取消

`engine.executeStream` 同步打开模型流，取得流 ID 后逐块读取；响应头保留给 `confirm`。网关对三种协议都返回标准 SSE 字节流，`ReadModelStream` 每次返回收到的字节（最多 32 KiB），可能在任意位置切开：

- `openai`（Antigravity）：Chat 的每个 chunk 是一条 `data:` 行，以 `data: [DONE]` 结束。没有 `[DONE]` 时，收到 `finish_reason` 之后的 EOF 视为正常结束，以便读到单独发送的 usage chunk。
- `claude`：Anthropic 的事件（`event:` 和 `data:` 行），以 `message_stop` 结束。
- `openai-response`（Codex）：Responses 的事件，以 `response.completed` 结束。

`stream_parse.go` 对三种协议使用同一个 SSE 解析器：保留跨块的行内容，以空行派发事件，忽略 `event:` 和注释行（网关等待上游时会发送 `: keepalive` 注释，Responses 还会重复发送 `response.in_progress`），不提前派发没有换行的 `data:` 行。允许跨块的行、事件、CRLF 和 UTF-8 字符，单行及单事件缓冲各最多 1 MiB。首次非空文本、可见 reasoning 或工具参数增量触发 `onOutput`，心跳、角色、生命周期和加密 reasoning 不触发。

独立 watchdog 从首次输出的单调时钟时间起计时 2 秒（`ignitionOutputWindow`），到期调用 `CloseModelStream`，取消到网关的 HTTP 请求，阻塞中的 `ReadModelStream` 随之返回错误。读路径和 watchdog 通过互斥锁争取单一终止所有权，只有仍活动的流能被 watchdog 截断；已确定的完成或错误不会被迟到的截止、取消或 watchdog panic 覆盖。截止分支发现取消或停止已就绪时按取消处理。`sync.Once` 保证只关闭一次，调用返回前等待 watchdog 退出；关闭错误或 panic 记为 `close_error`，同时保留已确定的执行错误。主动 2 秒断流记为 `output_timeout`，不触发候选模型 fallback，随后仍走额度窗口确认。Claude 和 Responses 在终止事件之前的 EOF 作为异常处理（`unexpected_eof`）。

每次点火从发出请求到读完正文最长 2 分钟（`ignitionStreamTimeout`）：网关等待较慢的启动（如 Claude Code）时持续发送 keepalive，流可能长时间没有输出，不加限制会挡住后台循环。超时、调用 context 取消和插件停止都会结束请求：还在等待响应头时取消 `OpenModelStream` 的 context，收到响应头后由 `executeStream` 调用 `CloseModelStream`。正常结束、读流出错、主动断流、超时、取消和停止都在 `executeStream` 返回前关闭流，确认阶段不留打开的流。超时记为 `timeout`，返回 `errIgnitionTimeout`，按临时错误重试。插件停止或调用 context 结束时被取消的点火（读取模型列表、等待响应头、读流或确认中）返回 `context.Canceled`，只记一条 info 日志，不计失败、不打开熔断。`host.Host` 没有规定被取消的调用返回什么错误，额度查询的错误也可能只说请求失败，所以模型列表读取失败和每次确认查询返回后，引擎再检查一次是否已停止或 context 已结束。停止前已收到的上游错误（带状态码）照常按该错误处理。

流内错误统一转为 `host.Error`，交给 `ignite.Classify`、`ignite.ModelRejected` 和既有失败保护处理。网关在发出 200 和响应头之后才遇到错误时，只能把它写成流中的错误事件（Magpie `streamError`）：Chat 为 `{"error":{"message","type","code"}}`，Claude 为 `error` 事件，Responses 为 `response.failed`（代码默认为 `server_error`，过载为 `server_is_overloaded`）。上游错误带有类型时，网关原样写进 `type`/`code`（`saidError`）；没有时 Claude 和 Chat 写 `api_error`，Responses 写 `server_error`，都不带状态码。解析时只保留白名单内的 HTTP 状态码和协议 `code`/`type`，message 只在以下固定情况中使用，用完即丢弃：

- **重试后缀**：状态码为 408、429 或 5xx 时，网关在 message 末尾加上 `(429: you can retry your request)`（`saysPassing`），解析器只读取锚定在末尾的这个后缀。
- **重试说法**：message 已含 `saysPassing` 认得的说法（`passingSaid`）时，网关不加后缀。`type`/`code` 只有上述默认值（且至少有一个）时，解析器按 `magpiePassingWords` 读出状态码：独立的 `429`、`rate limit`、`too many requests` 为 429，`overloaded` 为 529；其他说法（如 `timed out`）沿用默认值的 500。没有 `type`/`code` 的错误不是 Magpie 编码器写的，不读 message。
- **Magpie 的限额**：message 以 `cappedError` 的开头（`usage cap reached: every account `、`spend cap reached: every key `、`usage limit reached: every account `，可带 `X-Magpie-Account: ` 前缀）开始时，是 Magpie 按用户设置扣住了账号，不是厂商限流。解析结果的 `Code` 为 `magpie_account_held`，`Message` 为与锁定账号本地回答相同的固定说法，没有状态码时按 429，由 `ignite.PinHeld` 和 `failure.Diagnose` 按“失败分类和保护”处理。厂商自己的 `usage limit reached|<时间>` 不是这个开头，按限流处理。
- **Claude Code 的限流**：Claude Code 的一轮在流开始后失败时，Magpie 的 Claude Code 桥把它的结果写成错误事件：`code` 为 Claude Code 给出的错误类别（限流为 `rate_limit`），Claude Code 没有拿到 HTTP 状态时不带状态码，也不加重试后缀。`rate_limit` 在协议标识白名单中，对应 429。message 含 Claude Code 的固定说法 `usage limit reached|<10 位 Unix 时间>`（`claudeUsageLimit`，与 Magpie 读取重置时间的 `resetsWords` 相同）且没有其他状态码时也按 429。没有重置时间的 `Claude AI usage limit reached` 只在它是整条 message（可带句号）、且 `type`/`code` 只有上述默认值时按 429（`claudeUsageLimitBare`）。Magpie 的限额开头先于这两条判断，所以 Magpie 扣住账号的回答即使带 `rate_limit` 或这条说法，仍按 `magpie_account_held` 处理。

已知协议标识可补足状态码，例如 `rate_limit_exceeded` / `rate_limit_error` / `usage_limit_reached` / `rate_limit` 对应 429、`authentication_error` 对应 401、`model_not_found` 对应 404、`server_is_overloaded` 对应 529；显式状态码优先，上游的具体类型优先于 message 中的说法。宿主字符串错误（`StreamChunk.Error`）只解析 JSON 错误对象或开头的 `HTTP NNN` / `status NNN`，`HTTP NNN: {...}` 时同时解析后面的 JSON。账号停用另按固定白名单保留：`code`、`type`、`status`、`reason` 和 Google `details[].reason` 中的停用代码（`failure.SuspendedCode`，如 `TOS_VIOLATION`、`account_deactivated`）写进 `host.Error.Code`；message 含 `failure.SuspendedPhrase` 中的说法、且状态码为空或 400/401/403、也不是从重试说法读出的时，只在 `Message` 后附上这条固定说法；说法与限流或重试说法同时出现时无法判断是否停用，按普通失败处理；`details[].metadata.appeal_url` 只保留 `https://forms.gle/…` 和 `https://support.google.com/…` 形式的地址，放在 `host.Error.AppealURL`。没有显式状态码的停用按 403 处理，不按 `invalid_request_error` 补成 400，以免被当成模型被拒。未知标识、原始 message 和原始错误载荷均丢弃。流内 400/404 和明确提示模型被禁用的 403 最多换一次候选。`failure.ModelDisabledPhrase` 只保留固定说法 `disabled in this account`；没有明确的状态码或具体错误类型时按 403 处理。401、其他 403 和 429 不换模型。

### 调用日志

每次模型调用结束后写一条 `Lamplighter ignition` JSON 日志，启动失败也记录。JSON 放在 `host.Log` 的 Message 中，同时附带 structured fields：日志输出可能丢弃 fields，不能只依赖 fields。`json.Marshal` 转义换行及控制字符，正文不会伪造额外日志行。日志不写入 UI 事件、历史或状态文件。

记录包含 `provider`、`model`、`auth_index`（账号 pin）、随机 `correlation_id`、`stream_id`、`status_code`、`reply`、`reply_truncated`、`output_received`、`usage`、`usage_source`、`usage_completeness`、`end_reason`、`first_output_wait_ms` 和 `total_ms`。未收到输出时等待时间为 `null`，总耗时仍包含启动等待。`reply` 按收到顺序拼接文本、可见推理和工具参数，最多 4096 个 Unicode 字符，不截断 UTF-8 字符，写入前经 `redact.Text` 处理（见“错误文本的脱敏”）。只保留这些可见字段和白名单内的 usage 计数，不记录完整请求、凭证、原始错误载荷或 opaque 加密推理。

`usage_source` 固定为 `magpie_gateway`。`usage` 保留网关返回的白名单计数和已知细分项，插件不推算缺失值、不估算 token；这些数字可能已经过 Magpie 的协议转换，不能据此断言全部来自真实且完整的上游统计。Claude 的 `message_start` 和 `message_delta` 计数合并。

`usage_completeness` 为 `missing`（没有计数）、`partial` 或 `complete`。只有 Claude/`claude` 和 Codex/`openai-response` 原生协议的点火正常终止，且收到最终输入和输出计数时标为 `complete`；它表示网关协议的最终计数齐全，不保证每个上游细分项均存在。其余有计数的调用均为 `partial`，包括主动断流及 Antigravity/Chat 的自然结束：网关在协议转换中可能为缺失的计数补零，不同转换路径对推理 token 的合并和细分也可能不同，字段齐全或收到 `finish_reason` 不足以验证上游统计完整性，插件不把补出的零解释为确定的零用量。

`end_reason` 为 `completed`（正常完成）、`output_timeout`（主动断流）、`canceled`、`timeout`（超过 `ignitionStreamTimeout`）、`start_error`（请求没有发出或没有响应）、`http_error`（网关返回错误状态码）、`read_error`、`stream_error`（流内错误或无法解析）、`unexpected_eof`、`close_error`、`watchdog_error` 或 `withdrawn`（自动点火的请求未通过准入或被配置变更撤销，见“点火”）。

### 模型选择

模型列表来自网关的 `GET /v1/models`（`host.Host.Models`，`models.Lister` 缓存 10 分钟），是所有服务所有账号模型的合集。Magpie 以 `<服务>/<模型>` 命名模型，服务部分是 Magpie 的服务 ID，例如 `codex/gpt-5.5`、`claude/claude-haiku-4-5`、`agy-cli/gemini-3-flash`。锁定账号的请求只能使用该账号所属服务的模型，因此点火时只取账号的 Magpie 服务（`Cred.HostProvider`）前缀下的模型（`credModels`），去掉前缀后按名称挑选候选（各服务的 `Ignition.Candidates`，由 `providers.Candidates` 去重并处理指定模型），再按完整 ID 发送。没有服务前缀的 ID 原样使用。

- Codex：名称含 `luna` 的模型由新到旧，然后其他 `gpt-` 模型；排除图片模型和 `gpt-oss`。
- Claude：`claude-` 开头的非 thinking Haiku 由新到旧，然后 Sonnet。
- Antigravity Gemini 组：Flash 由新到旧，然后其他非 Pro 模型，Pro 最后；排除图片模型。
- Antigravity Claude / GPT 组：Haiku、Sonnet、Opus（均为非 thinking）、GPT-OSS、其他非 thinking 模型。

“由新到旧”比较模型名中的数字段，新版本无需改代码。每次点火都从最新的候选开始。新模型发布后，旧模型通常还会在列表里保留很久，所以候选顺序不参考上次成功的模型。配置了 `model` 或 `models` 时只用指定模型，且它必须在该服务的列表中；指定模型可以写模型名，也可以写带服务前缀的完整 ID。模型列表暂时读不到时，使用指定模型（模型名补上账号的服务前缀）或上次成功的模型。网关列表可用时只从本服务挑选；不可用时也会检查模型 ID 的服务前缀。Antigravity 的自动候选、指定模型和上次成功的模型都要通过 `antigravityInGroup`：模型名含 `gemini` 的归 Gemini 组，其余含 `claude` 或 `gpt` 的归 Claude / GPT 组，忽略大小写。无法归入目标组时不发请求。`last_model`、事件和日志中的模型都是完整 ID。

候选模型不在锁定账号的套餐中时，Magpie 在本地回答 400 `X-Magpie-Account: <账号>'s plan doesn't list <模型>`；没有任何账号提供它时回答 404 `X-Magpie-Account: no account "<pin>" serves this model`。两者都不请求上游，插件换下一个候选，最多 6 个。全部被拒绝时按高风险错误处理（`ErrNoModel`）。

Magpie 为同一服务的所有账号列出相同的模型，所以列表里的新模型不一定能被每个账号调用。上游以 HTTP 400 或 404 拒绝某个候选时（`ignite.ModelRejected`；`failure.Diagnose` 判为账号停用的错误除外，停用的账号拒绝所有模型），插件在这次点火中换下一个候选，每次点火只换一次；再次被拒说明问题在请求或账号，按高风险错误处理，错误文字带上第一个被拒的模型和状态码；其余候选都被 Magpie 本地拒绝时，带上被拒的完整错误。403 只有在含 `disabled in this account`、又没有账号停用或凭证失效证据时才按模型被拒处理。401、其他 403 和 429 不换模型。

换到的候选成功时，被拒的模型确实与这个额度组的账号有关：`engine.noteRefused` 在内存中记下额度组和模型，并记录 `model_refused` 事件；之后 24 小时（`refusedFor`）内，这个额度组的自动选择跳过该模型（`engine.skipRefused`），到期后再试一次。反复请求账号没有权限的模型可能增加账号风险，而新模型可能分批开放，所以按天重试。记录不写入 `state.json`，插件重启后清空。指定模型不受影响。

模型列表在两种情况下读取：程序启动后（`engine.maybeReadModels`），以及每次点火时。额度查询不读取模型列表；启动后的读取失败时，随之后每轮额度查询重试，直到成功。每次读取后，`engine.noteModels` 不考虑指定模型，按服务算出自动选择的第一个候选（取该服务及其别名对应的 Magpie 服务前缀下的模型），以完整 ID 放在状态接口的 `next_models` 中（每个能点火的服务一项），设置页在点火模型输入框的提示文字后显示它。额度组按服务的 `Ignition.HintGroup` 计算：Antigravity 按 Gemini 组计算，与提示文字“最新的 Flash”一致。`next_models` 只保存在内存中。读取失败时保留上次的结果。`next_models` 按服务计算，不考虑某个额度组跳过的模型。

### 确认

点火请求返回 2xx，且流正常结束或被 2 秒计时主动关闭后，插件确认 5 小时窗口有在请求之后读取的固定未来重置时间。收到正文或 usage 本身不能确认成功。`engine.confirmed` 按以下条件判断：

- 窗口读数的读取时间（`WindowView.ReadAt`）不早于成功的那次点火请求进入 `OpenModelStream` 的时刻（`sentResponse.sentAt`）。读取模型列表和被拒的候选模型可能用去一段时间，这期间的读数不能说明这次请求开始了窗口。应用读数的时刻（`ObservedAt`）不能代替它：Magpie 在点火前记下的读数可能在点火后才被读到，例如 Claude 账号的确认和 Codex 凭证过期时的确认都读额度记录（`queryKept`、`keptFallback`）。
- 重置时间在未来，且不是滑动占位（额度记录中的读数不能单凭来源确认窗口已开始，见“时间”的“滑动占位”）。
- 点火前的窗口已结束或是滑动占位时，`ignitionBase` 记下它的重置时间；读数的重置时间与它相同时仍是旧窗口，不算确认。点火前窗口已在运行时不比较：每一格都点，自动点火和手动点火都可能落在正在计时的窗口中，读到这个窗口仍在、重置时间不变就算成功。

Antigravity 账号没有可以确认的读数（Magpie 不读取 `antigravity` 账号的额度，也不会因点火读取 agy-cli 账号），`igniteTarget` 不调用 `confirm`：网关正常回答（2xx，且流正常结束或被 2 秒计时关闭）即算成功，立即由 `finishIgnition` 记录，`ignite` 事件不带重置时间。网关或上游返回的错误照常按“失败分类和保护”处理，Google 停用账号的 403（`TOS_VIOLATION`）照常进入凭证问题。

确认的途径：

1. 服务有 `Headers`（Codex）且响应头里带额度时，先应用响应头再判断。Claude 没有 `Headers`，不用响应头确认，原因见“请求”。
2. 没有确认时（Antigravity 除外）按 5、10、15、30、15 秒的间隔检查，每次检查前查询该账号一次：Codex 主动查询，Claude 读额度记录（`queryKept`），不请 Magpie 刷新；Claude 账号有读取问题（`keptTrouble`，如卡上标明 Magpie 读取失败）时不算确认（`confirmed`）。Magpie 在 Claude Code 回答时记下新的重置时间，这时回答已经结束，所以 Claude 账号在这些间隔之前先立即读一次额度记录。等待期间继续处理排队的被动数据。网关不把 Codex 的 `x-codex-*` 响应头转发给客户端（Magpie v0.1.4634 实测，响应头只有 `x-magpie-model`、`x-magpie-provider` 等），Antigravity 的响应头里没有额度，Codex 只靠主动查询确认。

全部检查都没有确认时，返回 `ErrNotConfirmed`。确认前插件停止或调用 context 结束时（包括确认查询被打断），返回 `context.Canceled`，不计失败，见“流式执行与取消”。

### Magpie 的预热

Magpie 自带的预热（内置插件“Warm-up and check-in”的设置，由 Magpie 的 `provider.KeepCodexWindowsWarm`、`KeepClaudeWindowsWarm` 执行）也会在窗口重置后或在设定的时间点发送请求开始窗口，与 Lamplighter 的点火同时开启会重复点火。Magpie 的预热只支持 Codex 和 Claude。

`magpie.Host.MagpieWarmup`（`internal/magpie/warmup.go`）读取 Magpie 配置目录的 `settings.json`：

| 字段 | 含义 |
| --- | --- |
| `codexWarmup`、`claudeWarmup` | `""` 或 `off` 关闭，`week` 只在 7 天窗口重置时预热，`all` 同时预热 5 小时窗口 |
| `codexWarmAts`、`claudeWarmAts` | 每天开启 5 小时窗口的时间点列表（如 `06:00`）；列表不存在时读旧版 Magpie 写的单个时间 `codexWarmAt`、`claudeWarmAt`，空列表表示关闭 |
| `codexWarmAtOf` | ChatGPT 账号自己的时间点，以小写的 Magpie 账号名（`host.Account.User`，工作区席位为 `a@b.com · team`）为键，`off` 表示不预热，代替 `codexWarmAts` |

预热设为 `all` 或设置了时间点的账号会被 Magpie 开启 5 小时窗口；只设 `week` 不调度 5 小时窗口，不算冲突。文件不存在时视为没有预热；格式不符（不是 JSON 对象、字段类型不对、预热模式不是上述取值）时返回包装 `host.ErrFormat` 的错误。账号按 Magpie 服务 ID 匹配，`codexWarmAtOf` 按账号的 `User` 匹配（没有时用 `Email`），所以同一邮箱的个人账号和 Team 席位各自对应自己的设置。

状态接口的顶层字段 `magpie_warmup` 列出 Lamplighter 会点火、Magpie 也开启了这类预热的账号 pin，按字符串排序，没有时为空数组（不为 `null`）。Lamplighter 会点火的账号与自动点火的判定相同：`ignition.enabled` 开启，且账号至少有一个额度组是点火目标（`ignitionTarget`，见“点火”）。只有周窗口的账号（如 ChatGPT Pro）不点火，也就不列出。`ignition.enabled` 关闭时不读取设置，直接为空数组；还没有查询到额度组的账号不列出。引擎通过可选接口 `warmupReader` 调用它，不属于 `host.Host`：测试或其他宿主不实现时为空数组。每次读取状态都重新读取设置，用户在 Magpie 中改动后下一次刷新即生效；读取失败时为空数组，只记 debug 日志。页面据此提示关闭 Magpie 的预热。

### 失败分类和保护

手动点火失败只记录一次 `ignite_failed` 事件并向调用方返回错误，不安排重试、不累计失败次数、不打开熔断或发送暂停通知；已有自动点火的重试、熔断、失败和凭证问题状态保持不变。手动点火确认阶段的额度查询（`queryCred` 不带 `track`）同样不建立凭证问题：查询失败不建立凭证问题、不暂停自动点火、不通知。Codex 的主动查询成功也不结束凭证问题，留给之后的轮询；Claude 账号读到 Magpie 的正常新读数时与被跟踪的读取一样应用，`noteKeptReading` 把凭证问题标为已变化（`Changed`），自动点火因此恢复（见“凭证问题”和“Claude 的读取”）。agy-cli 账号的新读数同样应用窗口，但不标记凭证问题已变化，凭证问题只按 agy 的登录指纹恢复（见“凭证问题”的“凭证变化”）。事件的 `params` 为 `manual: "1"`、`error`、`summary`，没有 `retry_seconds`，页面据此不显示重试提示。手动成功仍通过 `ignite.RecordSuccess` 记录并清空失败状态，并结束账号的凭证问题。

Magpie 对带 `X-Magpie-Account` 的请求，在账号不能接受时自己回答，不请求厂商（Magpie 源码 `internal/gateway/fallback.go` 的 `pinTo`）。这些回答的 message 都以 `X-Magpie-Account: ` 开头：

| 状态码 | message | 含义 |
| --- | --- | --- |
| 429 | `<账号> rests until <RFC 3339 时间> (<原因>); no other account is tried in its place` | 账号在 Magpie 中休息：Magpie 在限流、额度用完或被拒之后让账号休息到厂商的重置时间 |
| 429 | `usage cap reached: …`、`spend cap reached: …` 或 `usage limit reached: every account …`（`cappedError`） | 用户在 Magpie 中给账号设置的上限，或账号额度用完且设置为不额外付费 |
| 400 | `<账号>'s plan doesn't list <模型>` | 账号的套餐不含该模型 |
| 404 | `no account "<pin>" serves this model; …` | 没有这个账号，或它不提供该模型 |

前两种由 `ignite.PinHeld` 识别，它只认 `X-Magpie-Account: ` 之后的完整固定说法：休息必须带 RFC 3339 时间，上限必须紧跟在前缀之后。后两种使模型不可用。网关在发出响应头之后才扣住账号时，`cappedError` 写进流中的错误事件，解析时换成同样的固定说法，见“流式执行与取消”。

以下调度和保护规则用于自动点火。`ignite.Classify`：

| 类别 | 条件 | 处理 |
| --- | --- | --- |
| 换模型 | Magpie 本地回答的 400 `plan doesn't list`、404 `serves this model` | 换下一个候选 |
| 上游拒绝模型 | 高风险错误中的 HTTP 400/404 或明确提示模型被禁用的 403（`ignite.ModelRejected`） | 每次点火换一次候选，之后按高风险处理 |
| 凭证失效、账号停用 | `failure.Diagnose` 给出 `auth` 或 `suspended`，或 agy-cli 账号的凭证无法确认身份（`host.ErrIdentity`，不发请求），见下文“凭证问题”。模型列表读取失败、又没有可试的模型时（`errModelList`）是 Lamplighter 与 Magpie 之间的问题，即使是 401 也不算账号的凭证问题或限流，按状态码归入下面两类 | 暂停到凭证变化或手动点火成功 |
| 高风险 | `ErrNotConfirmed`、`ErrNoModel`，HTTP 400/401/403/404/409/422/429；没有状态码的错误中出现 `not found`、`unsupported` 等说法 | 立即暂停到下一个时刻；429 发送限流通知 |
| 临时 | Magpie 本地回答的 429（账号休息或达到上限）、点火超时，其他状态码（如 5xx，不看正文中的说法），其他错误 | 按 `failure_retry_seconds × multiplier^(n-1)` 重试，最晚到下一个时刻；连续失败达到 `max_transient_failures` 次起暂停到下一个时刻 |

账号在 Magpie 中休息、且距休息结束不超过 10 分钟时（`ignite.CooldownWait`，取 message 中最晚的 `rests until` 时间），不计入失败次数，在休息结束后再等 `grace_seconds` 重试；事件带 `cooldown: "1"`。Magpie 在 429 之后让账号休息到厂商的重置时间，额度在重置前用完时，重置后 3 秒的点火会撞上这段休息。连续第二次休息按普通临时错误计数，避免休息不断续期时无限重试。

**失败状态只按时间到期**：重试、暂停（熔断）和临时错误的退避只在两种情况下结束：时间到了，或这个目标点火成功（`ignite.RecordSuccess`，手动点火成功也算）。读数不结束它们：`ignite.Observe` 只判断滑动占位，不论读到同一个重置、新窗口、重置后的第一个占位还是 Magpie 的旧卡。与“每一格都点”一致，除凭证失效和账号停用（按“凭证问题”恢复）外，任何失败最多让目标跳过到下一个时刻：暂停到下一个时刻（`RecordFailure` 取当前时间之后的第一个时刻），重试和 Magpie 休息的等待也截到下一个时刻（事件带 `retry_at`），下一个时刻照常试一次。例如 Codex 窗口 12:09:05 重置、`grace_seconds` 为 3，12:00:03 点火收到 429，暂停到 17:00；12:08:35 读到同一个重置、12:09:35 读到闲置窗口的第一个占位 17:09:35，都不结束暂停，这个时刻不再发送，17:00 再试。旧的 `state.json` 中暂停到第二天 `start_hour` 的熔断或更长的重试，按失败时间（`last_failure_epoch`）之后的第一个时刻结束（`RetryEnd`、`CircuitEnd`）。0.1.17 发布前写入的 `known_reset_epoch` 读取时忽略，保存时不再写出。

连续失败次数（`consecutive_failures`）只在成功时清零，用于退避和暂停：达到 `max_transient_failures` 之后，每次失败都暂停到下一个时刻，不再在时刻内重试。一段连续失败只在第一次暂停时推送通知（`circuit_notified_until_epoch` 记下这次通知，成功后清空，之后的暂停重新计）；同一段中之后的暂停只记 `ignite_paused` 事件，429 的 `credential_invalid` 事件也只记第一次。页面和 MCP 照常显示当前的暂停和下一次尝试时间。通知和事件详情只写 `failure.Diagnose` 提炼的一句话（`summary`）：上游的完整错误是多行 JSON，只保留在事件的 `error` 和状态的 `last_error` 中。HTTP 429（不含 Magpie 本地回答的 429）暂停时发送限流通知代替暂停通知，并记录 `reason` 为 `rate_limited` 的 `credential_invalid` 事件。

### 凭证问题

`failure.Diagnose` 从错误中读出 HTTP 状态码、错误代码（Google `details` 中的 `reason` 优先，其次是 `code`、`type`、`status`）、申诉链接（`metadata.appeal_url`，去掉查询参数后只保留白名单中的地址，见下文）和一句话摘要（上游 message 的第一句，没有 JSON 时为错误文字的第一行，最多 160 个字符），并分成三类。响应在 4096 字节处截断、JSON 解析不了时，仍从中取完整的 `message` 字符串。取不到可读的说明时（JSON 没有 message、结构未知、截断在 message 中间，或只剩状态码），摘要为固定的“HTTP 状态码 · 错误代码”（缺少的部分省略，两者都没有时为 `upstream error`），`SummaryFallback` 为真，绝不回退到完整 JSON。凭证事件的 `summary` 和凭证通知已经单独写出状态码和代码，这时不再重复，`summary` 为空。

| 类别 | 判断依据 |
| --- | --- |
| `suspended` 账号停用 | 错误代码为 `TOS_VIOLATION`、`account_deactivated` 等停用代码；或状态码为 400/401/403，且 message 说账号或组织被停用（“violation of Terms of Service”“account has been disabled”等，见 `suspendedPhrases`）。只有 `disabled in this account` 不足以判断账号停用。单纯的 403 不算：缺少权限（`PERMISSION_DENIED`）和项目未启用 API（`SERVICE_DISABLED`）也返回 403 |
| `auth` 凭证失效 | 状态码 401、`quota.ErrUnauthorized`，或 `invalid_grant`、`authentication_error` 等代码 |
| `rate_limited` 限流 | 状态码 429 或 `RESOURCE_EXHAUSTED`；Magpie 对锁定账号的本地回答（message 含 `X-Magpie-Account:`）除外，它们不是厂商的响应，由 `ignite.CooldownWait` 和 `ignite.Classify` 处理 |

账号的凭证问题记在 `state.json` 的 `credentials`（按 `auth_index`，`store.CredentialState`），代码在 `internal/engine/credential.go`：

- **点火发现**：自动点火在发出请求前读一次凭证指纹。读不到时，这次失败的指纹记为未知，不在失败后补读：请求在途时用户可能已经换了凭证，补读到的是没用过的新凭证。agy-cli 账号的请求由 agy 用它当前登录的 Google 账号发出，pin 不能说明是哪个账号，所以自动和手动点火都先核对身份（`identityChecked`、`ignitionCredential`），每个候选模型的请求发出前再核对一次（`execute`）：读取模型列表最多要 20 秒，候选模型被拒后紧接着发下一个，期间 agy 可能已改登其他账号。核对（`confirmIdentity`）只用 `host.IdentityChecker`，它只读本地文件，不发请求；`Credential` 读得到凭证也不能说明网关会用这个账号自己的登录，所以宿主没有实现 `host.IdentityChecker` 时，agy-cli 账号一律不发请求。只要没有核对成功就不发请求（agy 已改登其他账号、无法确认身份、凭证在系统钥匙串中，以及读不到文件、宿主不支持核对等其他错误），错误包装 `host.ErrIdentity`，按 `auth` 处理，指纹记为未知。还没有发出请求时，错误以“没有发送点火请求：”开头；前面的候选模型已经发出、第 n 个候选模型发出前核对失败时，以“第 n 个候选模型未发送：”开头。之后的原因只用固定的类别（`identityReason`）：身份错误（`host.ErrIdentity`）用宿主给出的原因，如 agy 已改登其他账号（邮箱只留用户名末两位）、无法确认 agy 当前登录的账号、凭证在系统钥匙串中，引擎再遮掉其中的邮箱、引号中的值和类 token 字符串（`redactDetail`）；其他错误写成“无法确认账号身份：”加凭证文件格式不对、找不到凭证文件、读取凭证失败或宿主不支持核对 agy 账号的身份，不带宿主错误的原文，因为其中可能有凭证文件的字段值。宿主错误经 `redactDetail` 处理后记一条 debug 日志，日志在出口再脱敏一次（见“错误文本的脱敏”）。核对成功、请求发出后被拒时，agy-cli 账号记下的指纹是最后一个发出的请求之前核对得到的指纹（`sentResponse.fingerprint`）：第一次核对之后 agy 可能已经重新登录，记下第一次的指纹会让下一轮查询把已被拒的登录当成新凭证。核对失败时，自动点火照下文暂停到凭证变化，不计临时失败、不算限流，原因写在 `ignite_paused` 和 `credential_invalid` 事件的 `summary` 及目标的 `last_error` 中；手动点火只记 `ignite_failed`。Codex 和 Claude 的请求用账号自己的凭证，手动点火不读；Claude 账号没有可读的凭证，自动点火时指纹也为空（`ignitionCredential`）。遇到 `auth` 或 `suspended` 时，`ignite.RecordCredentialFailure` 记下失败但不设重试时间，记录不带 `until`、带 `reason` 的 `ignite_paused` 事件，账号进入问题状态。之后定时点火和下次点火时间的计算跳过这个账号的所有额度组（`credentialBlocked`），状态页不显示下次点火时间，也不再每天重试。手动点火不受影响。
- **查询发现**：Claude 账号的查询只读 Magpie，不会遇到下面的 HTTP 错误；Magpie 的卡说需要重新登录时按查询发现的 `auth` 处理，见“额度记录”的“需要重新登录”。额度查询遇到 `suspended` 时立即进入问题状态。遇到 `auth` 时先计数（`query_fingerprint`、`query_reason`、`query_since`、`query_count`），连续至少 3 次、持续至少 30 分钟（`queryProblemCount`、`queryProblemAge`）才进入：access token 刚过期、Magpie 或 Codex CLI 还没刷新时也可能返回 401，Lamplighter 不自己刷新这些 token，刷新的时间由它们决定，持续这么久的 401 才按凭证失效处理。已知过期的 token（`Expired`）不发给厂商，见“与 Magpie 的接口”的“额度记录”。其他结果清零计数。已处于同一类问题、凭证在这之后变了（`changed`）时，查询再发现同一问题，按上面的规则确认后记下新指纹、重新暂停点火，不再通知（`noteQueryFailure`）。`query_fingerprint` 记录连续失败所用的凭证指纹，与发现问题时的 `fingerprint` 分开。确认期间再次换凭证时也清零计数，所以每个新凭证都要重新满足 3 次和 30 分钟，之前的凭证留下的计数不算。
- **通知**：进入问题状态时记录 `credential_invalid` 事件，并发送一次通知：`auth` 为“🔑 … 凭证失效”，`suspended` 为“⛔ … 账号已停用”（有申诉链接时附上，同时作为 Bark 的跳转链接）。同一账号已处于同一类问题时，点火和查询再发现都只更新指纹，不再记事件或通知；点火发现或以同一原因再次确认过的问题（例如查询发现、换凭证后点火又失败）记为点火确认（`ignited`），只有点火成功才能结束。之后查询发现另一种原因（例如停用后查询又连续 401 满 30 分钟）时，事件和通知按新原因和来源照常发出，点火确认继续保留；只有凭证指纹变化后，新原因的问题才不带点火确认；状态在 `state.json` 中，插件重启后也不重复。发送失败时随之后每轮查询重试，每轮最多发一次：查询发现问题的那一轮已经发过，轮末的 `flushCredentialNotices` 跳过本轮发过或试过的通知（`credNoticeTried`）；1 小时（`credentialNoticeAge`）后放弃；没有推送渠道时不发送，这个问题也就不发恢复通知。
- **凭证变化**：进入问题状态时记下凭证指纹（`host.Credential.Fingerprint`，由 `internal/magpie` 计算：refresh token 的 SHA-256 前 8 字节，没有 refresh token 时用 API key，再没有时用 access token；agy-cli 账号由 `ConfirmIdentity` 从 agy 的登录文件算出，规则相同）。每次主动查询读凭证文件时比较指纹，不同则标记 `changed`，点火按日程恢复；agy-cli 账号没有额度查询，带跟踪的查询（定时查询和手动刷新，`queryCredWith`）只调用 `ConfirmIdentity` 读指纹（`noteSignIn`），核对没有通过时什么都不改。再次失败且原因相同时记下新指纹、重新暂停，不再通知。agy-cli 账号的新额度读数不标记 `changed`，只看 agy 的登录指纹。Claude 账号没有指纹可比：问题为 `auth` 时，Magpie 在问题开始之后有了这个账号的新读数（`noteKeptReading`），说明 Claude Code 又能用它的登录，同样标记 `changed`，点火按日程再试；再次失败且原因相同时重新暂停，不再通知。`suspended` 仍要等点火成功，厂商对停用的账号也可能照常报告用量。进入问题状态时读不到凭证文件，指纹记为空；之后第一次读到非空指纹也标记 `changed`，点火再试一次，失败后记下这次的指纹。这样不会因为没有指纹可比而永远暂停，重启后同样适用，代价是可能多一次点火尝试。Magpie 和代理 CLI 会改写凭证文件：每次刷新 token 都替换 access token，上游返回 TOS_VIOLATION 后还会写入 `tos_appeal_url`，所以不能用修改时间或整个文件判断重新登录。每次刷新都换 refresh token 的服务，只有刷新成功时指纹才变，代价是每次刷新后多一次点火尝试。
- **恢复**：点火成功（含手动点火）结束任何凭证问题；额度查询成功只结束没有点火确认的问题。2026-11-16 Antigravity 账号因 TOS_VIOLATION 点火被拒后，额度查询仍然成功，查询成功不能说明停用已解除。结束时记录 `credential_restored` 事件；问题通知已送达时发送“✅ … 凭证已恢复”。Antigravity 账号解封后，插件不会定期点火试探。停用标记阻止自动点火时，额度卡片、点火表和 `list_quotas` 的 `suspension_note` 提示用户手动点火，成功后清除标记。重新登录 agy 后，页面恢复显示实际点火状态；首次点火成功前，MCP 仍返回 `account_suspended: true`，`suspension_note` 说明该标记不再阻止按日程点火。页面的“立即点火”位于自动点火表，需要先启用点火并选中对应额度组。

状态接口的账号带 `credential_problem`（`auth` 或 `suspended`），问题仍阻止自动点火时还带 `credential_blocked: true`。这两项取自 `state.json` 的内存副本，由 `engine.mu` 保护。凭证事件和它们的通知带同一个额度组 key（存在 `credentials` 的 `group` 中）：点火发现时是点火的额度组，其余是账号按显示顺序的第一个额度组（`accountGroup`），页面据此把推送挂到事件上。账号还没有额度组时两边都为空，页面改按标签匹配。凭证事件另外记下账号的 auth index（`Event.Account`，历史记录的 `a`），只供 MCP 找到账号，见“MCP”。

## 通知

`notify.Alerts.ProcessGroup` 比较每个窗口当前剩余额度和已通知等级：

- `config.Parse` 将阈值限幅到 0–100，依次约束 `low_threshold ≤ notice_threshold`、`critical_threshold ≤ low_threshold`；NaN 使用对应默认值，调整写入标准日志。有效配置始终满足 `notice ≥ low ≥ critical`。
- 等级为 normal、notice（≤50%）、low（≤20%）、critical（≤10%）、exhausted（≤0.01%）。等级变差时推送；critical 和 exhausted 使用 `timeSensitive`。
- 只有真正恢复才算等级变好：重置时间换到了新窗口，或者比上次读数高出 5 个百分点及以上（`RecoveryJump`）。主动查询和响应头的数值可能差 1 个百分点，同一窗口内的小幅回升不改变已通知等级，所以读数在阈值附近来回跳时只提醒一次。等级变好时只静默更新基线，否则下一轮的下降不会再提醒。周期切换（`cycleEnded`，见下文恢复通知一条）时已通知等级先归为 normal，再与当前读数比较：新周期的第一个读数已低于某个阈值时（例如插件停止或读数间隔较长，上一周期已推送过用完），按新周期推送一次；推送失败时下一次检查重试。
- 恢复通知和重置前提醒按窗口类别取 `recovery_notify`、`reset_reminder` 中的模式。`notify.SevenDayClass` 按窗口种类（`quota.Kind`）识别 5 小时和 7 天窗口；其他窗口在距离重置超过 1 天时被看到过（`state.json` 的 `long`）就算 7 天窗口，否则算 5 小时窗口。
- 恢复通知只看周期切换（`cycleEnded`）：两个重置时间都已知时，重置时间必须换到新周期，并且旧重置时间已过或额度回升了 `RecoveryJump`。Codex 未使用的窗口每次查询都返回向后顺延的重置时间，只看重置时间是否变化会把每次查询都当成重置。新读数没有重置时间时，旧重置时间已过或额度回升 `RecoveryJump` 即算切换。
- 用量记录在请求结束时才到达，重置前开始的长请求会在重置后带回上一周期的响应头。同一周期内早于当前读数的被动数据已在 `applyGroups` 丢弃，见“被动数据”。重置时间已过、并且属于已结束周期（`ended_reset`）或早于当前周期的读数直接忽略，否则会把状态拉回上一周期并再次触发恢复。
- **上游回跳**：重置之后，上游有时又返回一两次上一周期的读数（重置时间与 `ended_reset` 属于同一周期，`notify.Bounced`），且重置时间还没过，上一条规则拦不住。2026-11-14 07:00 Gemini 7 天窗口重置后，07:00:12 的读数回到旧周期的 94.76%，07:05 又回到新周期的 100%，旧代码因此推送了两次恢复、记录了两次 `reset` 事件。回跳的读数不更新通知基线，不推送下降、恢复或重置前提醒，`engine.recordQuotaTransitions` 也不据此记录 `reset` 或 `exhausted` 事件，下一次读数仍与回跳前的基线比较；历史样本照常写入。回跳的开始时间和次数记在窗口基线的 `bounce_since`、`bounce_readings` 中，读到非回跳的读数时清零。回跳持续 30 分钟（`bounceAcceptAge`）并且至少 3 次读数（`bounceAcceptReadings`）后，认为上游确实回到了旧周期，静默按回跳的读数重建基线并清空 `ended_reset`，不推送。已观察到的回跳都在 1–2 次读数、10 分钟内结束；读数次数的条件避免插件停止前后相隔很久的两次读数单独决定。2026-10-22 上游曾连续数小时报告新周期后回到旧周期，这种情况按上述规则在 30 分钟后接受。
- 窗口基线的 `lowest` 记录本周期的最低剩余，每次读数都更新，周期切换时清空，切换时的读数算作新周期的第一个读数。回跳和过期的读数不更新（见上两条）；与上一周期最后的读数一样，读数报告的重置时间已过时也不更新（`lowerTo`），否则重置后仍带旧重置时间的新周期读数会算进上一周期。还没有可计入的读数时 `lowest` 写为 `null`。检测到切换时记下待发送的恢复（`pending_recovery`），连同上一周期最后的读数（`previous`）和最低剩余（`lowest`）。上一周期的读数取重置时间之前的最后一次读数（`cycle_reset`、`cycle_remaining`、`cycle_seen`），因为有的服务在重置后一段时间内仍返回旧的重置时间和新周期的数值。读数的时间（`cycle_seen`、`last_seen`，以及 `lowerTo` 判断用的时间）取读到它的时间：Claude 账号的窗口取 Magpie 的读取时间（`notify.Group.ReadAt`），同一张卡每分钟都会再处理一次，按处理的时刻会把几小时前的读数当成重置前刚读到的；其他服务取处理读数的时刻。这个读数距离重置超过 15 分钟时不报告，用完的窗口到重置前都是 0，读数不会过期。上一周期重置前仍是 100% 时不推送：插件停止超过一个窗口后，Codex 未使用窗口顺延的重置时间看起来也已过期。`after_critical` 模式只发送最低剩余不高于 `max(critical_threshold, 0.01)` 的周期，与重置前提醒的 `has_remaining` 用同一个界限，`critical_threshold` 为 0 时只发送用完的周期。这个判断在每次发送时用当时的配置进行：周期中途修改阈值时，整个周期按新阈值判断；推送失败后修改阈值，下一次检查按新阈值决定是否发送。配置中的 `after_exhausted` 按 `after_critical` 读取（`config.recoveryMode`）。0.1.10 及更早的版本写入的窗口基线和待发送的恢复没有 `lowest` 键，只记录了周期是否用完（`exhausted`）：读取时，`exhausted` 为真的记为最低剩余 0%。其他窗口基线以本周期重置之前的最后一次读数作为最低剩余，同一周期内额度很少回升（`WindowState.legacyLowest`）：`last_seen` 早于 `reset` 时用 `remaining`；否则最后一次读数可能是重置后带旧重置时间的新周期读数，改用 `cycle_remaining`，前提是 `cycle_reset` 与 `reset` 属于同一周期（相差不超过 10 秒，与 `notify.SameResetCycle` 相同），不是时为 `null`。其他待发送的恢复以上一周期最后的读数（`previous`）作为最低剩余，没有时为 `null`，在 `after_critical` 模式下不发送。待发送的恢复的 `lowest` 同样在未知时写为 `null`，读取时只有缺少这个键才按旧版本处理。推送失败时下一次检查重试，1 小时后放弃。恢复与额度下降分别推送。
- `engine.probes` 为每个带重置时间的窗口（不论通知设置；不监控的服务的窗口和 agy-cli 账号的占位 5 小时窗口除外）在重置前和重置后 30 秒（`probeOffset`）各查询一次对应账号（Claude 账号读额度记录，见“额度记录”的“Claude 的读取”），每个账号每个时间点只查一次，相差不超过 10 秒的时间点视为同一个；这个时间点之后已有读数时跳过。重置后的查询只在重置后 10 分钟内（`probeLate`）进行，插件刚启动时页面上残留的旧重置时间等下一轮查询。`probes` 只计算，不做标记，主循环用它计算唤醒时间；只有 `runProbes` 在查询时记录。
- 重置前提醒：提前时间按窗口类别取 `reset_reminder_hours`（默认 5 小时类 `[1]`、7 天类 `[24]`）。解析配置时把每个值收进范围（5 小时类 0.5～4.5，7 天类 1～167），去重后从大到小排序，最多保留最大的 3 个；空数组使用默认值。窗口状态的 `reset_notices` 记录已发的提醒，键是提前小时数的文本（如 `"24"`、`"10"`、`"0.5"`），值是提醒时那个周期的重置时间；每个提前时间只有一条，到点提醒时覆盖这个键的值，其他键不动，也不清理。每次处理窗口时，找出已经越过（距重置不超过提前时间）、并且本周期还没有提醒过的提前时间；有这样的提前时间时只推送一条提醒，并把它们全部记为本周期已提醒。插件停止了一段时间，或者新加的提前时间已经过去时，一次会越过多个提前时间，逐个推送会连发几条内容相同的提醒。删掉提前时间不会引起重发。`has_remaining` 模式在每次提醒时判断剩余是否高于 `critical_threshold`。提醒在越过提前时间之后的第一次检查时发出，通常最多晚一个查询间隔；第一次看到窗口的那次检查不发提醒，所以这时会更晚。第一次看到的窗口按下面“第一次看到某个窗口”一条只记录基线，不发重置前提醒；下一次读数已在重置之后时，这个周期不提醒。
- 判断周期是否结束（`cycleEnded`）、是否恢复已通知等级（`renewed`）及某个提前时间是否已提醒过时，重置时间相差不超过 2 分钟即视为同一重置时间（`alertResetTolerance`）。Claude 的额度记录来自 Claude Code 的回复和 Magpie 运行的 `/usage`，`/usage` 显示的重置时间可能舍掉秒（如 19:59:00），与其他来源给出的 19:59:59 相差将近 1 分钟；按 10 秒的容差比较会把同一周期当成新周期，再提醒一次。窗口不会在 2 分钟内重置两次，这个容差不会合并真正的两个周期。
- `state.json` 中旧的 `reset_notice_1h_for`、`reset_notice_1d_for` 在读取时分别迁移为 `reset_notices` 的键 `"1"` 和 `"24"`，与旧版固定的提前时间对应，升级后已发的提醒不会重发。
- 除上述三处判断外，两个重置时间相差不超过 10 秒视为同一周期。
- 第一次看到某个窗口只记录基线，不推送。
- `hidden_groups` 中的额度组（`config.Config.GroupHidden`，按服务和 `SourceLabel` 匹配）由 `applyGroups` 以 `notify.Group.Hidden` 交给 `ProcessGroup`。比较和基线照常进行，额度下降和恢复在发送处（`deliver`）直接算作已送达，与没有渠道接收（`ErrNotConfigured`）相同：已通知等级和 `pending_recovery` 照常推进。重置前提醒不发送，隐藏期间到期的记入 `reset_notices`，重新显示后不补发。重置前提醒按时间到期，隐藏期间没有读数时不会被记下，所以 `engine.Configure` 在收到配置时，按标识记下额度组每次被隐藏和重新显示的时刻（`hidden`、`noteHiddenLocked`，只在内存中，重新显示超过 8 天的记录在下次隐藏时删去），`applyGroups` 处理每个额度组 key 的读数时记下读数时刻（`hiddenRead`），并用 `hiddenStretch` 取出这个 key 上一次读数之后的隐藏记录：最早的隐藏时刻和最后的重新显示时刻（仍隐藏时为空），以 `notify.Group.HiddenSince`、`Shown` 传入。这样在提醒被下一次读数处理之前，多次隐藏只保留最早的隐藏时刻，后来的隐藏不会覆盖它；同一服务的多个账号各按自己的读数计算。`ProcessGroup` 只把在这两个时刻之间到期的提前时间（隐藏中时为最早的隐藏时刻到现在，`hiddenReminders`）记为本周期已提醒，不发送。两次隐藏之间短暂显示、没有读数时，这段时间到期的提醒也不发送：插件不知道显示期间有没有读数，只能把整段当作隐藏，这是已接受的代价。隐藏之前已到期、还没发出的提醒在隐藏期间不发送也不记下，重新显示后的第一次读数还在这个周期的重置时间之前时照常发出；这次读数已到或超过重置时间时，这个周期已经结束，不再发出。时刻在收到配置时记下，不等后台循环应用，因为被动读数用最新收到的配置。插件启动时读到的配置中已隐藏的额度组，隐藏时刻未知，按一直隐藏处理，此前到期、没有发出的提醒不再发送。这些时刻在插件重启后丢失：重新显示之后、隐藏期间到期的提醒记入 `reset_notices` 之前重启，这条提醒可能补发一次。例如 `has_remaining` 模式下，重新显示后的读数不高于 `critical_threshold` 时不处理提醒，也不记入去重；之后重启，重置前读数回到临界值以上时仍会发出。额度下降和恢复按读数判断：隐藏期间的读数推进基线，重新显示后第一次读数才看到的变化照常推送。不推送就没有 `notify` 事件；`reset`、`exhausted` 事件和历史样本照常记录。套餐变化、凭证问题和点火暂停的通知不经过 `ProcessGroup`，不受影响。
- 一条通知涉及多个窗口时，每个窗口各有一项 `notify.Item`，分别判断是否投递完成。没有完成的窗口不更新已通知等级、待发送的恢复和 `reset_notices`，下一次检查重试，见下文“渠道”。

Bark 请求为 `GET {bark_url}/{标题}/{正文}?group&level&icon&url`，标题和正文除 RFC 3986 非保留字符外全部百分号编码，返回 JSON 中 `code` 不为 200 视为失败。`icon` 默认使用仓库中的 `assets/logo.png`（`bark_icon`）。

### 合计

同一服务有多个账号时，`engine.processTotals` 另外对各账号的合计处理提醒。它在主循环每一轮的主动查询、额度记录和重置前后的查询之后、点火之前运行一次；被动读数、手动刷新和后台刷新在等待期间应用，随后的下一轮即处理。合计的基线与各账号的基线互相独立，`ProcessGroup` 不参与。

**范围和权重**：一个合计由服务、额度组的 `SourceLabel` 和窗口 ID 确定，与图表和 `list_quotas` 相同。剩余为各账号剩余百分比的加权平均，权重依次取 `account_weights`、套餐的默认权重和 1（见“管理页面”的“多账号合计”）。例如两个权重相同的账号剩余 0% 和 80% 时，合计为 40%。等级使用与单账号相同的阈值，但只有全部账号都用完时才是 exhausted；权重很小的账号还有额度时，合计可能四舍五入到 0%，通知写作 `<1%`，等级最多为 critical。

**读数齐全才比较**：只有每个账号都有仍然有效的读数时才计算合计（`readingHoldsLocked`、`windowMissingLocked`），否则基线保持原样，读数恢复后再与它比较。缺一个账号就计算，会把其余账号的额度当成合计。以下情况算作不齐全：

- 账号应有这个窗口，但目前没有读数：重启后还没读到、Magpie 读不到账号，或账号从未被读到过。是否应有这个窗口按 `state.json` 中该账号的记录判断，成功的读数确认账号没有这个窗口时不计入。
- 窗口的重置时间已过，还没有新读数；读数属于已结束的周期（`notify.Bounced`）；或窗口的基线标为 `rebase`。
- Codex 读数超过三个查询间隔（至少 15 分钟）；最近一次查询失败时，只接受半个查询间隔内的读数。Claude 和 agy-cli 账号空闲时 Magpie 不重新读取，所以没有时限，但账号有读取问题（`keptTrouble`）时不算有效。

账号长期读不到时，它的合计一直暂停，直到账号恢复，或在 Magpie 中关闭、删除。在 Magpie 中关闭的账号仍在列表中，读到列表后立即移除。

**账号从列表中消失**：重新加载 Magpie 插件时它的账号会短暂消失，与删除无法区分，所以消失后 30 分钟（`totalAbsentGrace`，从 `absent_since` 算起）内仍按暂时缺失处理，合计暂停。这段时间即使只剩一个账号，`singleQuotaWindow` 也返回 `false`：它的额度下降和恢复只以 `account` 范围发送，只选 `total` 的渠道（如默认设置的 MCP）收不到。30 分钟后账号算作移除：还剩多个账号时，因成员变化重新建立基线；只剩一个账号时删除合计的基线，此后它的通知同时代表合计。两种情况都不补发期间的变化。这是有意的取舍：宁可漏发，也不在成员还不确定时把剩余账号的额度当作合计，或在事后按新成员补发旧变化。

**重新建立基线**：第一次计算合计，成员、权重或套餐变化，以及额度组从隐藏变为显示时，只记录基线，不推送，已到期的重置前提醒记为已提醒。两次比较的成员和权重因此总是相同，合计的变化只来自额度。阈值变化时，按新阈值重新判断上次恢复以来已通知的最低合计（`notified_remaining`），作为已通知等级，所以修改阈值本身不触发提醒。`notified_remaining` 不含提醒尚未送达的更低合计；有提醒待发送时，已通知等级只降不升，否则调高阈值会丢掉这条提醒。隐藏期间照常比较，推送直接算作已送达。

**推送**（`notify.Alerts.ProcessTotal`，文字在 `internal/notify/totals.go`）：每个窗口、每种类型各发一条，`Message.Items` 中有一项，`scope` 为 `total`。标题和正文不写账号名，`Items` 不带 `reset_at`，因为合计没有统一的重置时间。

- 额度下降：等级比已通知等级差时推送。正文附上已使用的账号中最早的重置时间，并写明是“下一个账号重置”；耗尽时改为附上预计恢复，没有已知阶段时才保留这一行，因为最早重置的账号可能还受其他窗口限制。
- 恢复：合计比上次恢复以来的最低值（`rise_from`）高出 `RecoveryJump` 及以上才算恢复，并重新计算已通知等级，较小的回升不算。`all` 模式下每次恢复都推送，各账号错开重置时可能推送多次。`after_critical` 模式下，合计曾降到临界值（`lowest`），并且回升到临界值以上、比最低值高出 `RecoveryJump` 及以上时推送一次，此后其他账号重置不再推送。
- 恢复只依据实际读数。Claude 和 agy-cli 的窗口过了重置时间、还没有重新读取时（`quota.Window.Elapsed`），计算等级按 100% 计入，与图表相同；判断恢复仍用重置前的读数，等 Magpie 读到新读数后再推送。因此合计的恢复可能晚于单账号的恢复通知。
- 重置前提醒：按 `reset_reminder` 和 `reset_reminder_hours`，以各账号自己的重置时间判断，写明几个账号中有几个即将重置，并列出它们的时间。剩余四舍五入为 100% 的账号不提醒；`has_remaining` 模式按该账号自己的剩余判断。每个账号的每个提前时间在一个周期内只提醒一次。
- 投递失败时，5 分钟后（`totalRetryGap`）重试，恢复通知 1 小时后放弃。

**投递进度**：合计的基线用 `store.Delivery` 分别记录推送和 MCP 收件箱的进度，重试只投递失败的一边。`processTotals` 处理完各窗口合计和可用账号数、发完同一轮的 Bark 通知后保存 `state.json`，不等这一轮结束，因为随后的点火可能持续几分钟，其间程序崩溃会丢失进度。进度只用于同一条通知：

- 额度下降的进度记在 `undelivered` 中，推送和收件箱各记已完成的提醒所对应的最低合计，等级按当前阈值判断，所以阈值变化后仍然有效。降到更低的等级是新通知；更低等级已完成的一边不再补发较高的等级。合计恢复后清空，只保留恢复后所处等级仍待发送的进度。
- 恢复的进度记在 `pending_recovery` 中。待发送期间再次恢复时，`all` 模式按新通知处理；`after_critical` 模式下只有再次降到临界值后的恢复才是新通知，否则沿用进度。
- 重置前提醒按账号、提前时间和重置时间记录，按重置时间沿用和删除的规则与单账号相同（`reminderDelivery`、`noteReminder`、`dropPassedReminders`，见“渠道”的“送达”）。同时到期的提醒进度不同时分开发送，已完成的一边不会因为另一个账号到期而重复。
- 成员、权重或套餐变化，以及额度组重新显示时，随基线重建清空全部进度。

**只有一个账号**：只有一个账号有这个窗口时不计算合计，并删除已有的基线。`engine.singleQuotaWindow` 判断这种情况，这时单账号的通知同时代表合计。其他账号只是暂时缺少读数，或从未被读到过时，它返回 `false`。

基线存在 `state.json` 的 `totals` 中，键为 `<服务>|<SourceLabel>|<窗口 ID>`，包括各账号的权重、套餐、最近的实际读数、已发的重置前提醒和投递进度。没有 `totals` 的旧文件照常加载，第一次计算时建立基线。

### 可用账号数

`engine.poolsLocked` 从这一轮合计用的读数按服务的额度组原始键分组。Claude 主额度组、Opus 和 Sonnet 的 `SourceLabel` 都是 Claude，不能用显示名归并。单模型组还受主额度组限制，反过来不受影响。主额度组和单模型组同时报告可用性变化时，只有两组成员完全相同、变化前后各账号的限制都完全来自主额度组，才只发主额度组的通知。Antigravity 的两个池分别计算。每个账号只计一次，适用窗口只要有一个剩余不超过 0.01% 就算不可用；没有 5 小时窗口的 Codex 账号只看它实际有的窗口。权重不参与判断。

`state.json` 的 `availability` 保存各组的成员、套餐、适用和用完的窗口、可用数与待投递的通知。首次读到、成员或适用窗口改变、套餐改变、隐藏后重新显示时建立基线。缺读和账号暂时消失沿用合计的等待规则。仅按重置时间推算回满的窗口（`Elapsed`）不能证明账号可用。任一适用窗口实测耗尽，就能确认该账号不可用；没有阻断但有窗口待读时，账号可用性未知。无确认可用账号且存在未知账号时保留基线，不推断全部不可用。只要确认至少一个账号可用，就可以报告恢复，分子只计已确认的账号。账号是否可用只指额度，不保证请求路由或调用成功。

`notify.Pool.Begin` 比较前后两次读数。可用数由正变零时发合计耗尽，由零变正时按恢复可用的账号此前用完的窗口判断：至少一类允许恢复通知才发送。仍有账号可用时，增减不另发通知。与单账号一致，未知类型的窗口曾在重置前超过 24 小时被读到时，按 7 天类选择恢复设置。所有账号始终由同一窗口阻断且该窗口同时报告恢复时，沿用真实窗口的通知和加权百分比。`carrier` 记录代为投递恢复通知的加权合计。若重试时涨幅已不足 5 个百分点，或有账号暂时缺读而无法计算加权合计，但仍有账号确认可用，`FinishPool` 改用 `availability` 补发未送达的部分。原恢复时间、投递进度和同批重试关系不变，是否发送仍按当前恢复设置判断。原窗口不再重试这次恢复，缺读的账号重新读到后也不会重复发送。阻断窗口改变时不重复报耗尽，`cross` 记录跨窗口阻断。跨窗口耗尽后的实际恢复单独报告，其他渠道仍按选择接收加权窗口恢复。加权合计的其他阈值、恢复和重置前提醒仍按各自窗口判断。

没有真实窗口通知涵盖该变化时，`FinishPool` 使用 `scope=total`、`window=availability` 和原有的 `exhausted`、`recovery`。例如甲只用完周额度，乙只用完 5 小时额度，乙最后用完时可用账号为 0/2。乙最先重置，预计可用占比为 50%，甲也重置后为 100%。时间按下文同一账号最晚的限制计算。失败时按合计的间隔和期限重试；重试时原窗口不再全部耗尽但仍无可用账号，改报 `availability`，只重试尚未完成的一边。

### 耗尽后的预计恢复

范围为 `account` 或 `total` 的 `exhausted` 通知带有 `recovery_estimate`（`store.RecoveryEstimate`），Bark 摘要和 webhook 详情使用同一份估算。它只用通知生成时内存中的读数计算，不查询或刷新额度，也不影响恢复通知。计算在 `internal/notify/forecast.go` 中，单账号和合计共用。

```json
{
  "steps": [
    {"at": "2027-01-02T17:00:00+08:00", "remaining_percent": 50},
    {"at": "2027-01-03T09:00:00+08:00", "remaining_percent": 100}
  ],
  "incomplete": false,
  "other_windows": [{"window": "7d", "remaining_percent": 42}]
}
```

| 字段 | 内容 |
| --- | --- |
| `steps` | 预计恢复的各个阶段，按时间升序，同一秒的合并；没有已知时间时为空数组。`at` 带 Lamplighter 时区的偏移（`config.Location`），UTC 写作 `Z` |
| `steps[].remaining_percent` | 从 `at` 起，这个窗口预计可用的累计百分比，假设期间没有新用量、重置后回满。窗口合计按全部账号的权重计算，`availability` 按账号数计算，分母都包括时间未知的账号 |
| `incomplete` | 有账号的恢复时间未知，或阶段过多没有全部列出 |
| `other_windows` | 同一范围、同一额度组中其他窗口当时的剩余百分比，`window` 为 `5h`、`7d` 或长度（如 `30d`）；没有可靠读数时不输出 |

**每个账号的恢复时间**（`recoversAt`）：取这个窗口和同时适用的其他窗口中，已用完的窗口里最晚的重置时间。例如 5 小时窗口 17:00 重置、7 天窗口三天后重置，两者都用完时，5 小时额度三天后才可用。`reset_at` 仍是这个窗口自己的重置时间，两者可能不同。

**同时适用的窗口**（`engine.limitsLocked`）：同一账号、同一额度组的其他窗口。Claude 的 Opus、Sonnet 和 Fable 周额度各自成组，但主额度组的 5 小时和 7 天窗口计入所有模型，所以计算它们时还包括这两个窗口（`providers.LimitingGroup`，只对 Claude 的这三个组返回主额度组）；反过来，它们用完不限制主额度组，彼此也不限制。这与 Magpie 选择账号时的判断一致（Magpie `internal/provider/routing.go` 的 `Limit.applies`）。其他额度组（如 Antigravity 的两个额度池）单独计算，互不影响。

估算不考虑付费的额外用量（usage credits）：账号开启后，可能在预计时间之前就能继续使用。

**时间未知**：以下情况不推算时间，这个账号不计入 `steps`，`incomplete` 为 `true`。

- 用完的窗口没有重置时间，重置时间已过但还没有新读数，或读数已失效。重置时间已过不等于额度已恢复。
- 其他窗口可能已用完：读数已失效（`readingHoldsLocked`）、过了重置时间后还没有重新读取（`quota.Window.Elapsed`），或应有这个窗口却没有读数（`windowMissingLocked`）。没有新用量时，这样的窗口最晚在一个周期后可用，所以已知的恢复时间不早于“现在加一个周期”时，它不影响结果。例如 7 天额度两天后重置时，不需要知道 5 小时窗口的状态。

agy-cli 账号占位窗口的重置时间不是真实的，按没有重置时间处理；占位窗口是满的，不限制恢复。

合计的 `other_windows` 只包括账号完全相同、每个账号的读数都有效的窗口，否则会把另一组账号的额度当作同一范围，或显示出其中一个账号的额度。只有一个账号有用完的窗口、按合计发送时也一样：只列出同样只有这个账号有的窗口（`notify.Group.Single`）。例如 Plus 账号有 5 小时和 7 天窗口，Pro 账号只有 7 天窗口时，Plus 的 5 小时额度用完后，合计范围的通知不带 7 天额度，单账号范围的照常带上。

**Webhook 文字**：每个阶段一行，写明日期、时间、从发送时起的等待时长和累计百分比，同一分钟的阶段合并。最多显示最早的 4 个阶段（`forecastSteps`），其余写明还有几个。合计的文字不写账号。渠道只选中一部分窗口时，预计恢复只显示选中的窗口，时间仍按全部适用的窗口计算。推送失败后重试时，按当时的读数重新计算。

### 渠道

`engine.applyRuntimeConfig` 在配置变化时按 `bark_url` 和 `webhook.url` 建立推送渠道，按 `notification_channels.mcp.enabled` 接入 MCP 通知收件箱，交给 `notify.Fanout`。各渠道接收的范围和类型取自 `notification_channels`（`config.NotificationChannels`），取值和默认值见[通知渠道](./configuration.md#通知渠道)。

**过滤**：额度提醒和重置信号带有 `Message.Items`，每个窗口一项，写明类型、范围和服务。`notify.route` 按渠道的选择逐项判断：

- 类型不在 `types` 中的项不发给这个渠道。范围为 `account` 或 `total` 的项还要在 `scopes` 中；重置信号的范围为 `global`，不看 `scopes`。
- 只有一个账号有某个窗口时（`engine.singleQuotaWindow`），这一项的范围为 `both`，选择 `account` 或 `total` 的渠道都接收。渠道拿到的是它选择的范围，两种都选时为 `account`，所以只收到一次。`both` 只在引擎和 `notify` 内部使用。只选 `total` 的渠道收到的额度下降、耗尽、恢复和重置前提醒，标题和 `{{label}}` 使用合计的名称（如“GPT 合计”），正文只列只有这个账号有的窗口（`Alerts.asTotal`，由 `itemMessage` 统一应用），耗尽通知的 `recovery_estimate` 换成合计的那一份（`Item.totalRecovery`）。重试和只发送一部分窗口时也一样。新增带窗口的通知类型时用 `itemMessage` 生成消息，不单独处理。
- 渠道只选中一部分窗口时，`Message.subset` 用选中的窗口重新生成标题和正文，其他窗口不出现在文字中。一条消息含有多个可能被分开选择的项时必须提供 `subset`，否则只选中一部分的渠道收不到这条消息。
- 凭证、套餐和点火暂停等没有 `Items` 的通知发给全部推送渠道，不进入收件箱。

新增通知类型时，同步修改 `config` 的类型列表、`inboxItem` 接受的取值、设置页和 `get_notifications` 的说明。

**Bark 摘要**：`Fanout` 按渠道筛选后，`CompactBark` 只给 Bark 生成标题和短正文。单账号耗尽、恢复和已耗尽窗口的重置前提醒先留在 `BarkBatch`，并保持未送达。同一账号重复读取时按窗口保留各项投递进度。`PrepareBark` 在处理合计前按当前读数和渠道设置重新筛选。运行时配置更新时只移交待发送项，不沿用旧发送器。Bark 合并同一次耗尽和同一账号同时回升的窗口及对应合计。窗口额度回升但可用账号数仍为零时，只说明额度变化和仍无可用账号。`FlushBark` 只用未匹配的项重算级别和事件内容，再单独投递。点火确认期间收到的读数在本轮等待前再处理一次。

若 Bark 选择了合计耗尽，导致全部账号不可用的窗口可能先触发合计阈值或重置前提醒。`barkDispatch` 让同一事件共用一次 Bark 请求及其结果。`causes` 记录触发耗尽的账号和窗口，重试时用来区分无关提醒。Webhook 和 MCP 不等待合并，按各自范围保留详情。在混合套餐中，即使只有部分账号有这个窗口，只要窗口合计耗尽和全部账号不可用由同一次耗尽触发，Bark 也只推送一次。

`FlushBark` 收齐本轮选中的恢复项后再决定如何合并。例如，一个账号的 5 小时额度从 5% 回到 100%，周额度从零回到 100%。即使只有周额度阻止了账号使用，Bark 仍把两个窗口、对应的加权合计和恢复可用通知合为一条。

`bark_batches` 按失败的 Bark 请求记录仍需推送的单账号项、合计项和重试时间。一个额度组可以有多个批次，每批可以有多个窗口。重试前按当前设置和读数检查各项。单账号重置时间沿用判断换周期时的两分钟容差。可用账号数在零和非零之间变化时，其他窗口的待发项仍按原批次重试。若还没到读取账号的时间，只有同批的合计等它。若 Webhook 已接收单账号项，即使该项还没写进 MCP 收件箱，合计也不再等它。其他通知的退避时间不延迟新发生的可用性恢复；同一秒内反复唤醒也不会把待重试的恢复当成新事件。

同一次恢复可用可能涉及多个窗口。重试时若有账号缺读，Bark 可以先报告已确认可用的账号数。请求成功后，同一额度组、同一批次中属于这次恢复的窗口都记为已推送，未写入 MCP 收件箱的明细仍要补写。若请求失败，这些窗口按同一时间重试。Webhook 只接收了可用性通知时，不代表其他窗口也已送达。

Bark 时间使用配置的时区。单账号仅因过了重置时间显示满额时，提示恢复待确认。阈值通知只有一个窗口时，`engine.barkDepletion` 复用 `list_quotas` 的消耗预测。5 小时窗口至少需要 3 个样本，跨度至少 5 分钟，本地历史查询限时 100 毫秒。所有尚有余额的账号都能估出耗尽时间，并且最晚一个也早于任一账号重置时，才显示合计预计耗尽时间。否则显示已知的下一次重置时间；它只进入 Bark 文案，不给合计填写 `reset_at`。

**送达**：`Fanout` 先写收件箱，再向选中这条通知的推送渠道发送。推送和收件箱是互相独立的两边（`store.Delivery` 的 `pushed` 和 `queued`）：

- 推送这一边，每一项只要有一个推送渠道成功就算完成。重试会让已经收到的渠道重复收到同一条通知，所以其他渠道的失败只各记一条 `notify_failed` 事件，`error` 以渠道名开头，事件不带额度组 key，只带标签。选中这一项的推送渠道都失败时才重试。
- 收件箱这一边，写入文件后算完成，不代替推送，推送成功也不代替写入。
- 只有一边失败时，只重试失败的一边。完成的一边记在 `state.json` 中，正常重启后不重复（保存进度之前崩溃的情况见“通知收件箱”的“写入”）：单账号的额度下降记在窗口基线的 `undelivered` 中，键为等级；重置前提醒记在 `undelivered_reminders` 中，键为提前小时数，值还包括第一次投递时的重置时间；待发送的恢复记在 `pending_recovery.delivery` 中；重置信号记在各站点的 `undelivered` 中，键由排期和通知内容组成，没有排期的记录用记录键。两边都完成后删除。合计的进度见上文“合计”。
- 单账号重置前提醒的进度只用于同一次重置：与当前重置时间相差不超过 2 分钟（`alertResetTolerance`）时沿用，否则按新提醒发给两边。套餐变化、窗口重新出现等重建基线时保留进度，由重置时间决定是否沿用。重试时不更新记下的重置时间，避免每次读数的小幅偏移累计后，把进度带到另一个周期。记下的重置时间过去 2 分钟后，下一次读数时删除进度；隐藏期间到期的提醒记为已提醒，进度同时删除。
- 更低等级已完成的一边，不再补发较高等级的通知。进入新周期时清空额度下降的进度，已恢复的窗口再次下降时按新通知处理。

没有渠道接收的通知算作已处理，不重试，也不记 `notify_failed`；额度提醒照常更新基线，之后再配置渠道或选择类型时不补发旧提醒。`Fanout` 用三个错误区分这些情况，后两个包装第一个：

| 错误 | 含义 | 重置信号的记录 |
| --- | --- | --- |
| `notify.ErrNotConfigured` | 没有配置推送渠道，也没有开启 MCP 通知 | 不标为已见，配置渠道后仍有意义的照常发送 |
| `notify.ErrFiltered` | 没有渠道选择这条通知 | 标为已见 |
| `notify.ErrInboxOnly` | 只存入收件箱，没有推送 | 标为已见，不记“已推送”事件 |

webhook 设置无效时，`Fanout.Invalid` 代替它参与判断：webhook 选中、又没有其他推送渠道接收的项按推送失败处理，改正设置后按上述规则重试。

`notify.NewWebhook` 检查 webhook 设置：地址必须是 http 或 https，方法只能是 `GET`、`POST`、`PUT`，`GET` 不能带请求体，请求头名称必须合法且不区分大小写地不重复，请求头的值去掉首尾空白后不能含换行或控制字符（YAML 块标量末尾的换行会被去掉），占位符必须在 `notify.Placeholders` 中。检查不通过时 webhook 不启用，原因写进状态接口的 `notify_error`，页面显示为提示，测试推送也把它作为失败结果返回；配置的其他部分照常生效。

每条消息按位置转义占位符：地址中用与 Bark 相同的百分号编码，请求体按 `Content-Type` 做 JSON 字符串转义或表单编码，其他类型原样填入，请求头中把换行换成空格。没有写 `Content-Type` 时，把占位符换成一个单词后是合法 JSON 的请求体按 JSON 发送，其余按纯文本发送，所以 `[Lamplighter] {{text}}` 这样的文本不会被当成 JSON；请求体为空时发送内置 JSON（`source` 加上全部占位符，字段顺序固定）。`{{priority}}` 由 Bark 的级别换算：`timeSensitive` 为 `high`，其余为 `normal`；`{{kind}}` 取自 `Message.Kind`。

Bark 和 webhook 只跟随同一主机的重定向，重定向到另一个主机或从 HTTPS 重定向到 HTTP 时推送失败（`egress.SameHostRedirect`）：自定义请求头（如 `X-Api-Key`）和地址中的密钥会带到重定向的目标。webhook 响应最多读 64 KB。非 2xx 视为失败；设置了 `success_json` 时，响应还必须是 JSON 对象（`null` 不算），并且其中每个指定的顶层字段都存在且等于期望值，期望值为 `null` 时字段也必须存在。期望值先经过一次 JSON 编码和解码再比较，所以 YAML 中的整数 `0` 与响应中的 `0.0` 相等。

Bark 错误只显示 HTTP 状态或返回的 `code` 和可识别的固定原因，不引用响应正文。自定义 webhook 请求体为表单、纯文本或其他非 JSON 对象、非 JSON 数组的内容，或未按 JSON 类型发送时，错误和测试结果不展示响应正文，仍按 `success_json` 判断成功与否。其余 webhook 响应在截取前先脱敏：地址、地址中的用户名（至少 3 字节）和密码、至少 8 字节的路径段、查询参数值、请求头值和 JSON 请求体中的字符串和数字，以及相应的 URL 编码和 JSON 转义形式，按 `Webhook.secrets` 替换为 `[redacted]`，再交给 `redact.Text`。请求失败时去掉 `*url.Error` 中的地址和可能回显密钥的响应片段。

通知文字在 `internal/notify/text.go` 中，中文和英文各一列，按 `state.json` 的 `language` 选择。语言由管理页面上报：推送时没有打开的页面，所以使用最近一次上报的语言，没有上报过时使用中文。窗口名在通知中始终写作 `5h`、`7d`。日期时间都由 `notify.FormatTime` 按配置的时区和通知语言写成“月/日 星期 时:分”，如 `11/23 周一 03:00`、`11/23 Mon 03:00`，与页面一致。重置信号的跳转链接按语言指向中文版或英文版的历史页面。

重置信号来自 Did Codex Reset 和 Agy Reset（`notify.ResetSource`）。两个网站使用同一套程序，接口和记录格式相同，Agy Reset 的 `scope` 另有 `modelScope` 和 `modelIds`，标明重置的模型。它们的开关、查询时间和去重状态各自独立（`engine.resetFeeds`），同时到点时并行读取，再依次处理记录（`pollResetFeeds`），主循环最多等一个请求超时。以下转发规则对两者都适用。[全局重置点火](#全局重置点火)另有独立的筛选和去重规则。

每 `poll_seconds` 秒（最少 300 秒，对齐时间边界）读取最新 10 条记录。非 `manual:` 记录按 ID 去重，`manual:` 记录的 ID 可能变化，按内容去重；最多保留 100 个已见记录。第一次运行把现有记录标为已见，只在 `notify_current_pending` 开启时推送当前待生效的排期。

只推送仍有意义的记录，其余只标为已见：排期必须是 `scheduleState = pending` 且窗口尚未结束；完成记录的时间（`completedAt`、`effectiveAt`、`announcedAt` 中最晚的一个）不能早于 48 小时前。已兑现的排期会离开 `kind=all` 列表，失去关联后又会以 `elapsed` 回到列表，旧记录因此可能在任意时间出现。每条 X 帖子是一条记录，主帖和回复会给同一次排期各建一条。重置种类、窗口起点、范围（`scope.plans`、`scope.windows`）和模型相同的排期视为同一次排期。只用起点比较，因为同一次排期的记录有的只有 `effectiveAt`，有的带完整的 `scheduleWindow`。与网站首页一致，同一次查询中只推送其中 `announcedAt` 最晚、且本身可推送的一条，时间相同时按记录键取一条，其余只标为已见。回复可能晚一两次查询才进入最新 10 条，所以推送过的排期连同帖子的 `announcedAt` 和通知内容（`eventContent`，只含时间和置信度，按 UTC 和英文生成，时间不带星期；0.1.23 之前写入的内容末尾有 `Plans:` 一行，比较时去掉）记在 `sent_events` 中，最多 100 个。之后出现的同一排期帖子，只有 `announcedAt` 更晚且内容有变化时，才以“排期更新”为标题再推送；其余只标为已见。

排期时间取 `scheduleWindow`，没有时取 `effectiveAt`，按插件时区显示：起止相同时显示时刻，`scheduleConstraint = deadline` 时显示“终点 前”，其余（日期级排期）显示“起点～终点”。日期级窗口覆盖来源时区的一整天，起点通常早于公布时间，只显示起点会被误读为已经过去的时刻。

## 重置排期和历史记录

额度页的“重置”卡片分别读取两个站点的公开记录和本地额度历史，不从通知事件推断重置。它与后台转发共用站点地址、排期窗口和范围的解析规则，查询、缓存和去重独立。页面查询不写入 `state.json`，不触发推送、额度刷新或点火。事件列表仍记录转发结果。

- **读取**：额度视图可见时，页面按来源分别请求第一页。`engine.ResetPage` 在各站点内串行读取，按页在内存中缓存 5 分钟，多个设备共享。请求使用插件的 User-Agent，不附带账号信息。请求取消或插件停止时中止读取。两个站点各自限制同一出口 IP 在连续 1 小时内查询 60 次，插件每个实例的页面查询为每站每小时最多 36 次，给转发和其他客户端留出余量。读取失败后至少等 30 秒，站点要求更久时按 `Retry-After` 等待。页面标出失败的来源，保留已显示的记录。
- **分页**：上游把未过期的排期放在最前面，已兑现的排期只返回完成记录。页面置顶待重置排期，历史按时间倒序显示 5 条，每次“显示更多”增加 10 条。每个来源读到足够的历史条数或没有下一页为止。页面轮询状态时按缓存剩余时间检查第一页；首页数据变化可能引起后续页移动。服务端会清除该来源的后续页缓存；页面按已展开的条数重读，读够后再整体替换该来源的多页记录。站点不提供跨页快照，历史以站点仍公开的记录为准。
- **合并**：在同一站点内，按 `signalId` 去重并保留较高的 `signalVersion`，没有 `signalId` 时使用 `RecordKey`。再按转发使用的 `eventKey` 合并同一排期，保留最新公告。`total` 是上游记录条数，不是合并后的重置次数。
- **时间和来源**：`pending` 排期按窗口开始时间排序，标出预计时间、范围或期限，窗口结束仍未确认时显示“已过期未确认”。只有完成记录或明确的 `fulfilled` 才算完成。预告和完成公告分别使用各自帖子的 `announcedAt`。重置时间取 `completedAt`，完成记录也可以用 `effectiveAt`，缺失时显示“—”。预告的生效时间和公告发布时间都不能替代实际重置时间。重置范围由 `notify.resetScope` 返回中英两种文字，时间由页面按显示时区换算。原帖按纯文本展示，链接由插件根据站点、时间和帖子编号生成，不使用上游提供的网址。
- **预告关联**：`kind=all` 只返回已兑现排期的完成记录。完成记录有 `relatedRecordIds` 时，按需分页查询 `kind=reset_scheduled`，只采用同站点中记录 ID 在关联列表内、状态为 `fulfilled` 且 `completionRecordId` 指回该完成记录的预告。排期索引缓存 30 分钟，首页任一记录的编号、版本、状态或关联列表变化时重建。补查共用站点的每小时请求限额，累计已有 24 次请求时不再补查。每次补查最多用 4 秒，失败时保留主查询结果。补查用完这段时间不影响翻页，站点返回限流时仍要等待。
- **账号实测**：额度页独立读取 `GET /api/reset-observations`，间隔 5 分钟。额度组变化时与图表共用 `historyGen`，丢弃过期响应并立即重读。服务端按 `history_retention_days` 最多读取最近 40 天的 Codex 和 Antigravity 原始样本，按额度组和窗口逐一排序，结果缓存 1 分钟。只看 5 小时和 7 天窗口。必须在已知的原重置时间前超过 60 秒读到回升。下次重置时间推后超过 60 秒时，回升至少 5 个百分点或回到 100% 就算提前恢复。Antigravity 也会在保留原重置时间的情况下恢复，此时要求重置时间相差不超过 60 秒，且回升至少 5 个百分点、达到 95% 以上。缺少读数、读数过晚或窗口一直满额时可能测不到。实测时间表示首次读到变化的时间，精度受采样间隔限制。
- **实测与公开记录对照**：页面忽略已删除、已隐藏和不读取额度的账号或组。只对照同一服务已完成的重置，跳过重置卡。按当前套餐、模型组和窗口排除不相符的范围，在相差不超过 1 小时的记录中选时间最近的一条，优先比较重置时间，缺失时比较公告时间。账号套餐变更后，旧记录可能无法匹配。未匹配的实测按服务和距首条不超过 30 分钟分组，标注“仅账号实测”。公开记录尚未读到或加载失败时只标注“账号实测”。同一额度组同类窗口的两次提前恢复不能合到一行。主表显示最早实测时间，详情列出各账号和窗口，随页面打码。时间接近不代表因果关系。

## 错误文本的脱敏

错误文字可能带上账号邮箱（如网关刷新请求的 `user` 参数、Magpie 给出的原因）、凭证字段或 URL 参数，来源包括上游和网关的错误正文、凭证文件的读取错误和 Magpie 的额度卡。这些文字在离开进程或写入磁盘的出口统一经 `internal/redact` 的 `redact.Text` 处理，不按来源逐条处理。

规则（`redact.Text`）：

- 带协议的网址（`scheme://…`）保留协议、主机和路径，去掉用户信息、查询参数和片段。
- 邮箱（`@` 之后的域名带点）只留用户名的最后两个字符，如 `***rk`，引号去掉，不显示域名和用户名长度（`redact.Email`，MCP 的账号标识和 `shortReason` 用同一写法）。`claude-sonnet-4@20250514` 这类 `@` 后没有点的模型名不算邮箱。
- `Bearer`、`Basic` 之后的凭证，`eyJ` 开头的 JWT，名为 `access_token`、`refresh_token`、`id_token`、`client_secret`、`api_key`（`api-key`、`apikey`）、`private_key`、`password`、`secret`、`token` 的字段的值，以及 32 个字符以上的连续 base64url 或十六进制字符，换成 `…`。字段的值带引号时（包括 JSON 正文被引在字符串中时转义的 `\"`，以及其中的反斜杠转义）整个字符串换成 `…`，引号保留；双引号字段名之后不带引号的值（如数字）换成带同样引号的 `"…"`，`null`、`true`、`false` 不变；值是对象或数组时不处理这个字段，交给其中各字段的规则。截断的带引号值尽量遮到下一个未转义的双引号或行尾。
- `jsonTexts` 对完整的 JSON 对象、数组和字符串按字符串边界脱敏。嵌入其他文字的对象和数组最多尝试识别 32 次。字符串末尾的 `invalid token:` 不会把下一项当作凭证值；脱敏后仍能解析。其余文字和无法解析的片段按普通文本处理，畸形片段重复脱敏时结果可能变化。

出口：

| 出口 | 位置 |
| --- | --- |
| 日志 | `magpie.Host.Log`（debug 日志也一样）；引擎的 `logf`；点火调用日志的 `reply`；`main.go` 的 `setupLog` 让标准库 `log` 的输出经过 `redact.Writer`，`net/http` 的错误日志也在其中 |
| 事件和历史 | `engine.addAccountEvent` 在保存、写入历史和记日志之前处理 `message`、`detail` 和 `params` 的每个值。`label` 不处理：页面按它把事件对应到账号 |
| `state.json` | 点火目标的 `last_error` 和 `circuit_reason`（`ignite.errorText`），凭证问题的 `summary`（`credentialSummary`）、`code`（`credentialCode`，另截到 80 个字符）和 `appeal_url` |
| 状态接口 | `engine.Status` 返回前调用 `redactStatus`，处理 `config_error`、`models_error`、`list_error`、`notify_error`、账号的 `error`、点火目标的 `last_error` 和 `circuit_reason`、事件；这些错误在内存中保留原文。`status.public.error` 和 `status.mcp.error` 由 `mcp.Server` 的 `Public`、`State` 处理 |
| 历史接口和读回的事件 | `HistoryRange` 和启动时的 `loadRecentEvents` 处理读到的事件，覆盖脱敏之前写入的记录 |
| HTTP 接口的错误 | `server.writeError`；`/api/refresh`、`/api/ignite` 等操作的 `error`（`action`）；`POST /api/tools/{name}` 的 `error`（`writeToolError`）；`/api/test-notify` 每个渠道的 `error` 和 `response` |
| MCP | `refresh_quotas` 的 `error`；工具执行错误（`isError` 结果的文字）和参数错误 |
| 推送 | 暂停通知和凭证通知中的一句话摘要，以及凭证通知的错误代码、申诉链接和 Bark 跳转链接（`notify.CircuitMessage`、`notify.CredentialMessage`）。错误代码和申诉链接来自上游的错误，按同样的规则处理；申诉链接处理后还要在白名单中（`host.AllowedAppealURL`：`https://forms.gle/…` 或 `https://support.google.com/…`，没有查询参数和片段），否则不显示也不作为跳转链接。`failure.Diagnose` 从错误中取申诉链接、流式错误保留申诉链接时都按同一白名单过滤 |

`redact.Text` 处理出口的文字，不改写原始错误，所以 `errors.Is`、`errors.As`、`failure.Diagnose` 和 `ignite.Classify` 读到的仍是原文。来源处已有的打码保留：`shortReason`、webhook 响应中的 `[redacted]`、MCP 的账号标识。上述规则认不出、又可能是任意文字的值不写进错误，例如额度卡中 Lamplighter 不认得的窗口名。

新增把错误文字写入日志、磁盘、接口、MCP 或推送的地方时，调用 `redact.Text`，并在该包的 `redact_test.go`（引擎为 `redact_exit_test.go`）中用带邮箱、token 和 URL 参数的错误测试这个出口。

## 数据

数据目录的位置见“进程和数据目录”。

| 文件 | 内容 |
| --- | --- |
| `state.json` | `groups`：每个窗口的通知基线（包括只完成一边的投递进度 `undelivered`、`undelivered_reminders` 和 `pending_recovery.delivery`，见“通知”的“渠道”）和最近一次成功主动查询确认的窗口集合；`totals`：各窗口合计的基线；`availability`：可用账号数的基线和待投递通知（见“通知”的“可用账号数”）；`scheduler`：每个额度组的点火状态，包括上次成功、失败和熔断、滑动占位的观测、这个时刻计划的发送时间（`plan_slot_epoch`、`plan_due_epoch`）和对这个目标关闭的时刻（`closed_slot_epoch`，见“点火”的“时间”）；旧文件没有后三项时照常加载（没有 `closed_slot_epoch` 时按上次失败补记当前时刻，见“点火”的“时间”），0.1.17 发布前写入的 `known_reset_epoch` 读取时忽略。账号不在 Magpie 的账号列表中（删除、在 Magpie 中关闭或服务不监控）时清掉这三项（`clearUnloadedPlans`），其余状态的保留期见下文。清除计划时只按最近一次成功读到的账号列表判断，账号在列表中、只是没有读数（如重启后第一次查询失败）时保留，列表为空时全部清掉，还没读到列表时不清；`codex_reset_updates`、`agy_reset_updates`：两个网站各自的已见记录、已发送的排期和只完成一边的投递进度（`undelivered`）；`agy_reset_ignition`：全局重置点火的时间界线和已见标识；`language`：通知语言；`plans`：各账号的原始套餐值、上次主动查询的窗口和待发送的套餐变化通知，0.1.12 及更早版本写入的 `checked`、`recheck_until` 读取时忽略；`credentials`：各账号的凭证问题、指纹和通知状态（见“凭证问题”）；`kept_refresh`：各 Claude 账号请 Magpie 刷新的记录，用于刷新间隔和退避（见“额度记录”的“Claude 的读取”）。写入临时文件、落盘（`Sync`）后改名替换（`store.StateFile.Save`）。读取时（`store.StateFile.Load`）文件不存在给出空状态；读取出错（不是文件不存在）时不给出状态，错误包装 `store.ErrStateUnreadable`，调用方不能写回；无法解析时先把原文件改名为 `state.json.corrupt-<YYYYMMDD-HHMMSS>`，再给出空状态，错误包装 `store.ErrStateCorrupt` 并写明改名后的路径，改名失败时按读取出错处理，原文件不动 |
| `notifications.json` | MCP 客户端拉取的通知，见“MCP”的“通知收件箱”。写入方式与 `state.json` 相同，MCP 通知渠道从未开启时不创建 |
| `history/YYYY-MM-DD.jsonl` | 按 UTC 日期分文件的额度样本和事件 |
| `instance.lock` | 实例锁 |
| `api-token` | 持有实例锁的进程的接口令牌，每次启动时替换，见“HTTP 接口”的“内部监听” |

**账号状态的保留期**：`loadCreds` 成功取得 Magpie 的订阅账号列表后，`retireAbsent` 按原始列表核对已有状态的 pin。第一次缺席的时间记在 `state.json` 的 `absent_since`，再次出现即撤销。满 40 天后仍然缺席才清理该账号的通知基线、点火状态、套餐、凭证问题和刷新记录。账号或服务关闭、Lamplighter 取消监控但账号仍在列表中时不计为缺席。历史文件按 `history_retention_days` 单独清理。

历史记录每行一个 JSON：样本为 `{"k":"s","t":秒,"g":额度组,"w":窗口,"r":剩余,"x":重置,"s":"active|passive"}`（`s` 是显示来源，见“被动数据”的“显示来源”），事件为 `{"k":"e","t":秒,"g":额度组,"e":类型,"v":级别,"m":文本,"l":标签,"d":详情,"p":参数,"a":账号}`，`a` 是账号的 auth index，只有凭证事件有。`m` 和 `d` 是写给日志的中文；`p` 是页面拼出事件文字所需的值：`ignite` 和 `ignite_manual` 为 `model` 和可选的 `reset`（窗口的重置时间；Magpie 不读取额度的账号没有读数，不带 `reset`），自动点火的 `ignite_failed` 为 `retry_seconds`、`error`、`summary` 和可选的 `cooldown`、`retry_at`（重试落到下一个时刻）、`retry_unknown`（找不到重试的时刻），手动点火的 `ignite_failed` 为 `manual`（`1`）、`error`、`summary`，`ignite_paused` 为 `until`、`error`、`summary` 和可选的 `reason`（`reason` 为 `auth` 或 `suspended` 时没有 `until`），`credential_invalid` 为 `reason`、`status`、`code`、`summary`、`appeal_url`、`source`（`ignite` 或 `query`），限流时还有 `until`，`credential_restored` 为 `source`，`model_refused` 为 `model`、`fallback`、`hours`，`notify` 为 `title`、`notify_kind`，`notify_failed` 为 `title`、`error`、`notify_kind`（`quota`、`recovery`、`reminder`、`cooldown`、`plan`、`circuit`、`credential`、`suspended`、`rate_limited`、`credential_ok`、`codex_reset`、`agy_reset`），恢复通知还有 `windows`（以逗号连接的窗口 ID），`plan_change` 为 `from`、`to`（套餐名），`codex_reset` 和 `agy_reset` 为 `count`；`reset` 和 `exhausted` 为 `window`、`remaining`、`kind`（`5h`、`7d` 或空）、`label`（窗口短名）及可选的 `reset`；时间为 RFC 3339 UTC。主动样本每次都写；被动样本只在数值或重置时间变化时写，同一窗口每分钟最多一次，期间的新值暂存在 `pendingSamp`，满一分钟后写入。写入成功后才算这个窗口写过的样本：写入失败时记 warn 日志，样本放回 `pendingSamp`，由下一次写入重试（`writeSamples`）。暂存和重试的样本写入时保留读数的时间，早于历史保留截止日（`historyCutoff`）的直接丢弃（`flushSamples`）。agy-cli 账号的样本按 Magpie 的读取时间写（见“Antigravity agy-cli”的“历史”）。追加写入时，文件末尾不是完整的一行（之前的写入中途失败或被打断）就先补一个换行，使新记录自成一行，扫描只跳过那一行残行；写入失败留下的残行不回滚，由下一次写入前补的换行隔开（`Append`）。扫描（`Scan`）跳过不能解析的行和超过 1 MiB 的行（`maxHistoryLine`，如崩溃后留下的一大段零字节），继续读后面的记录；`QueryWindow` 只读 `k` 为 `s` 或 `e`、`t` 大于 0 的记录。历史接口（页面和 MCP 共用的 `historyContext`）读出记录后，agy-cli 账号的同一窗口中，时间（秒）、剩余和重置时间都与后一个样本相同的样本去掉，保留后写的那个和它的来源（`store.MergeRepeatedSamples`，`askedGroup`）：这样的样本只会是重启后再次写下的同一读数。合并不比较来源：历史文件中可能有同一读数先以 `passive`、后以 `active` 写下的样本，合并后显示为主动。Claude、Codex 的样本和事件不经过合并；没有要合并的样本时不复制记录。历史接口对超过 2 天的范围分段。管理页面除每段末值外，还保留提前重置前后相邻的两个样本，防止重置标记移到段尾。对于无法通过 Codex 前后两次重置时间判断的读数，原窗口未到期或到期时间未知且回升至少 5 个百分点时，也保留这两个样本。MCP 的分段仍只取末值。分段长度为：超过 2 天按 10 分钟，超过 4 天按 15 分钟，超过 8 天按 30 分钟，超过 15 天按 1 小时，使这些范围的每个系列不超过约 800 个分段（图表约 1000 像素宽）。2 天及以内不分段。分段长度在响应的 `bucket_seconds` 中。每个系列还带有 `resets: [[t, x], ...]`，两个值均为 Unix 秒，表示从样本时间 `t` 起预定重置时间为 `x`。此数组在点降采样之前按原始样本生成，按 `t` 升序；相邻原始样本的非零 `x` 相差超过 60 秒才记为变化，已知与未知之间的切换始终记录，未知使用 `x=0`。范围前生效项使用范围开始前时间最大的样本的 `[t, x]`，其 `t` 可以早于样本的一天前导范围，不要求是该 `x` 首次出现的时间；整个系列从未有重置时间时返回空数组。`points` 仍为 `[t, remaining, passive]`，分段规则独立于重置事件。每个系列带有 `label`（含账号后缀，例如 `ChatGPT#rk`）和 `source_label`（不含后缀），页面按服务和 `source_label` 合并同一额度的多个账号。

管理历史查询通过 `store.History.QueryWindow` 单遍扫描保留记录，扫描时先去掉 Magpie 不读取额度的账号的样本（`accept`，见“页面功能”的“Magpie 不读取额度的账号”），以及引擎不认识的额度组（不在 `Engine.groups` 中）的样本，这些样本不占内存。每个系列在范围外只保留时间最大的一个前驱样本，以及是否出现过非零重置时间的标记；同一时间的前驱取最后补写值，乱序补写不会覆盖较新的前驱。范围内记录收集后按时间稳定排序，再计算重置变化、点降采样和事件。前驱在一天前导范围内时也作为 `points` 的起始点，更早的前驱只提供重置状态；范围内没有样本时也返回只含这一个前驱的系列，供页面估算。没有一天内的前驱时，只有读不到的额度组保留空系列。内存为 `O(系列数 + 范围内记录数)`，不对范围外记录排序，不创建磁盘临时文件，不依赖临时目录。窗口种类在扫描时筛选。扫描、跳过超过 1 MiB 的行和处理范围内记录时都检查 context 是否取消。

引擎不认识的额度组没有服务、账号和名称，页面只能用内部的额度组 key 称呼它，`hidden_groups` 也隐藏不了它，所以管理历史不返回它的系列，事件照常返回。账号在 Magpie 中删除或停用、服务取消监控后，`loadCreds` 删去它的额度组；只从 Magpie 读取额度的账号的卡说 Magpie 还没读过它、或给出的读数中没有某个额度组时，`pruneKeptWindows` 删去没有窗口的额度组（读不到时保留的组和 agy-cli 账号声明的组除外）。历史文件不删这些样本，账号以原来的 pin 回来、额度组重新出现后，它的系列照常返回。MCP 的历史查询（`mcpHistoryRange`）照常返回它们，`get_quota_history` 把它们标为 `retired account` 或 `retired quota pool`，见“工具数据”。插件刚启动、第一轮查询之前 `Engine.groups` 是空的，这时管理历史没有系列；第一轮查询应用读数后，状态中的窗口带上晚于这次历史的 `observed_at`，页面下一次读状态时（每 30 秒，`historyBehind`）重新读取历史。读不到的额度组没有窗口，不带 `observed_at`：页面在第一份状态中记下没有窗口的额度组（`bareGroups`），之后的状态中额度组有变化时（包括新出现这种额度组），`noteGroups` 丢掉历史缓存并重新读取当前图表（见“页面功能”的“没有窗口的额度组的标签页”），所以它们同样在下一次读状态时补全。

额度组 key 为 `<服务>:<auth_index>:<分组>`，例如 `codex:3:codex:main`、`claude:3:claude:seven-day-fable`、`antigravity:4:antigravity:gemini-models`。它同时是点火目标 ID。

## 设计约束

- 点火只经 Magpie 网关发送，并用 `X-Magpie-Account` 锁定到具体账号；不要直接向服务发送模型请求。
- 额度请求的出口必须与 Magpie 对同一账号的请求一致；出口无法确定时跳过请求，不能退回直连。
- 不在日志、事件、状态接口或磁盘中输出 access token、`bark_url`、`webhook` 的地址、请求头和请求体，以及 `admin_key`、`mcp_key`。错误文字在出口统一脱敏，见“错误文本的脱敏”。
- Magpie 的接口和文件格式以 Magpie 最新源码为准；格式与预期不符时返回 `host.ErrFormat`，不猜测字段。
- 修改 `state.json` 结构时保持向后兼容：新字段使用缺省值，旧字段缺失时继续运行。
