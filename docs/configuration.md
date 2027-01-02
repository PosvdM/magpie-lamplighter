# 配置

本文列出 Lamplighter 的全部配置项。插件选项 `port`（内部监听的端口）在 Magpie 中设置，不在 `config.json` 中，见 README 的[插件选项](../README.md#插件选项)。

## 配置文件

配置保存在[数据目录](../README.md#数据目录)的 `config.json` 中，通常在管理页面的“设置”视图中修改，保存后立即生效，不需要重启。插件只在启动时读取这个文件，之后以页面保存的内容覆盖它。如需手动编辑，先在 Magpie 的“插件”页面停用 Lamplighter，编辑后再启用，然后打开一次页面。文件的读取和校验规则见[进程和数据目录](./architecture.md#进程和数据目录)。

`ignition`、`providers` 等对象按顶层键整体保存，在页面中修改时以已保存的对象为基础。

## 配置项

| 配置项 | 默认值 | 说明 |
| --- | --- | --- |
| `bark_url` | 空 | Bark 推送地址，写到 device key 为止；为空时不通过 Bark 推送 |
| `bark_group` | `Magpie` | Bark 通知分组 |
| `bark_icon` | Lamplighter 图标 | 通知图标 |
| `webhook` | 空 | 通用 webhook，见下文 [webhook](#webhook) |
| `notification_channels` | 见[通知渠道](#通知渠道) | 各通知渠道接收的范围和类型，以及 MCP 通知的开关 |
| `notice_threshold` | `50` | 第一档提醒阈值（剩余百分比） |
| `low_threshold` | `20` | 第二档提醒阈值 |
| `critical_threshold` | `10` | 第三档提醒阈值 |
| `recovery_notify` | 5 小时 `after_critical`，7 天 `all` | 额度恢复时通知，见[恢复通知和重置前提醒](#恢复通知和重置前提醒) |
| `reset_reminder` | 5 小时 `off`，7 天 `has_remaining` | 重置前提醒，见同上 |
| `reset_reminder_hours` | 5 小时 `[1]`，7 天 `[24]` | 重置前提醒提前多少小时，见同上 |
| `timezone` | 空 | 显示时间和点火时段使用的时区，IANA 名称，如 `Asia/Shanghai`；为空时点火和通知使用程序所在系统的时区（Magpie 的 Docker 镜像为 UTC），页面按浏览器的时区显示时间。要跟随系统的时区时留空，`Local` 视为无效的名称。保存时校验，无效的名称不保存；手动写入无效的名称时，插件启动时记一条警告，按留空处理 |
| `timezone_offset_hours` | 空 | 固定的 UTC 偏移，例如 `8`，`-14`～`14`，超出范围或不是有限的数时忽略；只在 `timezone` 为空时使用 |
| `poll_interval_seconds` | `300` | 定时查询的间隔，最小 60。Codex 账号每轮主动查询；Claude 账号每轮读取 Magpie 的读数，读数超过 6 小时没有更新时请 Magpie 重新读取，见[额度记录](./architecture.md#额度记录)的“Claude 的读取” |
| `request_timeout_seconds` | `20` | 额度查询、通知等 HTTP 请求的超时，5～120；不限制点火 |
| `passive_skip_seconds` | `60` | 整点前多少秒内有 Magpie 的新读数时跳过 Codex 账号的主动查询；`0` 表示不跳过 |
| `passive_skip_max_minutes` | `30` | 同一账号最多连续跳过多少分钟 |
| `history_retention_days` | `40` | 额度历史保留天数 |
| `remember_chart_filters` | `false` | 记住“额度变化”上次选择的额度窗口、时间范围和排序，存在 `chart_view` 中，各设备共用 |
| `remember_chart_expanded` | `false` | 记住“额度变化”中展开的多账号分组，存在 `chart_expanded` 中，各设备共用 |
| `chart_view`、`chart_expanded` | 空 | 页面自动写入：开启上面两项时所选的窗口、排序和各窗口的时间范围，以及展开的分组标识（服务和名称，如 `claude\|Claude`）；关闭时删除，对应开关关闭期间也不保存 |
| `mask_accounts` | `false` | 页面自动写入：打码开关的状态 |
| `events_show_5h_resets` | `false` | 页面自动写入：事件列表的“显示 5 小时重置” |
| `hidden_groups` | 空 | 隐藏的额度组，元素为“服务标识\|额度组名”，如 `["claude\|Fable"]`；在“服务”区的“显示的额度组”中设置，对这个服务的所有账号生效。隐藏的额度组不在账号卡片和图表中显示，也不推送额度通知（额度下降、耗尽、恢复和重置前提醒），插件照常查询和记录它的额度。插件读取时去掉各项首尾的空白、空项和重复项；保存这一项时（包括在页面上勾选）按同样的规则写入文件，为空时删除这个键。只修改其他设置时，文件中手动写入的这一项保持原样。详细规则见[页面功能](./architecture.md#页面功能)和[通知](./architecture.md#通知) |
| `account_names` | 空 | 账号名称，键为账号在 Magpie 中的标识（如 `codex/<id>`） |
| `account_weights` | 空 | 多账号合计中各账号的权重，键同上，值为大于 0 的数字；未设置的账号使用套餐的默认权重，见[套餐](./architecture.md#套餐) |
| `account_order` | 空 | 账号顺序，按账号标识排列；未列出的账号按默认顺序排在后面 |
| `public_listen`、`web_enabled`、`admin_key`、`mcp_enabled`、`mcp_key` | | 见[对外监听](#对外监听) |
| `mcp_public_url` | 空 | MCP 的对外地址，例如反向代理的 HTTPS 地址，页面的客户端配置用它；只接受 http 或 https 地址，没写协议时按 `https://` 处理，形式为 `主机[:端口][/路径]`；主机名只能含 ASCII 字母、数字、`.` 和 `-`，不支持方括号中的 IPv6 地址；整个地址只能含可打印 ASCII 字符，不能含空格、`?`、`#`、`\` 或用户名；为空时用对外监听地址 |
| `config_token` | 空 | 页面保存设置时生成的确认令牌，不需要手动设置；只保存页面状态（上面页面自动写入的各项、两个“记住”开关和 `mcp_public_url`）时不更新，插件也不重新应用配置 |

提醒阈值按 `100 ≥ notice_threshold ≥ low_threshold ≥ critical_threshold ≥ 0` 规整，后两档不能高于前一档。

`bark_url` 和 `webhook.url` 都为空时不推送，也不在事件中记录推送失败；MCP 通知可以单独开启。之后再填上地址，此前的额度提醒不会补发。

## 通知渠道

`notification_channels` 下的 `bark`、`webhook`、`mcp` 分别设置各渠道接收的通知：

| 配置项 | 默认值 | 说明 |
| --- | --- | --- |
| `scopes` | `bark`、`webhook` 为 `["account"]`，`mcp` 为 `["total"]` | 额度通知的范围：`account` 为单个账号，`total` 包括各窗口的加权合计和[可用账号数](./architecture.md#可用账号数) |
| `types` | `bark`、`webhook` 为全部类型，`mcp` 为 `["critical", "exhausted", "recovery", "reset_completed"]` | 接收的类型，见下表 |
| `enabled` | `false` | 仅 `mcp`：是否保存通知，供 MCP 工具 `get_notifications` 读取。与 `mcp_enabled` 无关，后者控制对外监听的 `/mcp` |

| 类型 | 通知 |
| --- | --- |
| `notice`、`low`、`critical` | 剩余额度降到第一、二、三档阈值 |
| `exhausted` | 额度用完，附[预计恢复](./architecture.md#耗尽后的预计恢复)的时间 |
| `recovery` | 额度恢复 |
| `reminder` | 重置前提醒 |
| `reset_scheduled`、`reset_completed` | 重置站点的排期（包括排期更新）和完成记录，不受 `scopes` 限制 |

缺少的渠道或字段使用默认值；空数组表示不接收，例如 `"scopes": []` 关闭这个渠道的额度通知。含有未知的范围或类型时不保存；手动写入时，插件启动时记一条警告，忽略未知的值，改正之前页面不能保存设置。

- 这里的选择不代替其他设置：`bark` 和 `webhook` 仍需填写各自的地址，提醒阈值、恢复通知、重置前提醒、隐藏的额度组和重置信号转发的开关照常生效。
- 一次查询有多个窗口降到不同档位时，各渠道只收到所选类型的窗口。
- 一次降过多档时，只按最后到达的档位通知。例如从 60% 直接用完时，类型为 `exhausted`，没有选择它的渠道收不到通知。
- 同一额度组的可用账号从有到无时发 `exhausted`，从无到有时按解除限制的窗口类别和 `recovery_notify` 发 `recovery`。跨窗口耗尽后，即使某个窗口同时触发加权合计恢复，Webhook 和 MCP 的合计通知也会单独报告账号恢复可用。各渠道只接收所选范围和类型。
- Bark 按渠道设置筛选后再合并。选择合计耗尽时，Bark 发送“全部账号不可用”后，不再单独推送同一轮由这次耗尽触发的窗口合计阈值和对应的重置前提醒。未选耗尽时，所选的阈值和重置前提醒照常发送。同时选择两个范围时，同一次耗尽或同一账号多个窗口一起恢复触发的单账号和合计通知合为一条。
- 只有一个账号有某个窗口时，它的额度同时算作单个账号和合计：选择任意一种都会收到，两种都选也只收到一次。
- 没有渠道选择的通知不保留，之后再选择也不补发。
- 凭证、套餐变化和点火暂停等其他通知总是发给已配置的 Bark 和 webhook，不发给 MCP。

MCP 与推送互不影响，一边失败时只重试失败的一边。只存入 MCP 的通知不记为“已推送”。

例如，Bark 只接收合计的告急和用完，同时开启 MCP 通知：

```json
{
  "notification_channels": {
    "bark": {"scopes": ["total"], "types": ["critical", "exhausted"]},
    "mcp": {"enabled": true}
  }
}
```

## 恢复通知和重置前提醒

恢复通知和重置前提醒按窗口分别设置，`five_hour` 对应 5 小时窗口，`seven_day` 对应 7 天窗口，例如 `"reset_reminder_hours": {"five_hour": [1], "seven_day": [24, 10]}`：

| 配置项 | 取值 | 说明 |
| --- | --- | --- |
| `recovery_notify` | `off`、`all`、`after_critical` | `all`：窗口每次重置都通知；`after_critical`：一个周期内剩余降到 `critical_threshold` 及以下后，在下一次重置时通知一次，`critical_threshold` 为 0 时只在用完后通知。阈值按发送（或推送失败后重试）时的设置判断。0.1.10 及更早版本的取值 `after_exhausted` 按 `after_critical` 读取，不需要修改配置 |
| `reset_reminder` | `off`、`all`、`has_remaining` | `all`：每个提前时间都提醒；`has_remaining`：只在提醒时剩余高于 `critical_threshold` 才提醒 |
| `reset_reminder_hours` | 小时数的数组，可为小数 | 在重置前多少小时提醒。5 小时窗口取 0.5～4.5，7 天窗口取 1～167，超出范围的值按最近的边界处理；重复的值合并，每个窗口最多 3 个，多于 3 个时取最大的 3 个；空数组恢复默认值 |

重置前提醒每个重置周期每个提前时间最多发一次。例如 7 天窗口设为 `[24, 10]` 时，通常在重置前 24 小时和 10 小时各提醒一次。提醒在越过提前时间之后的第一次查询时发出，所以通常最多晚一个查询间隔。一次查询越过多个提前时间时只发一条，例如插件停止了一段时间，或者新加的提前时间已经过了。第一次读到某个窗口时不提醒；下一次读数已在重置之后时，这个周期不提醒。在“设置”视图的“提醒规则”中，“提前（小时）”一行按窗口填写，多个值用逗号分隔，如 `24, 10`。

恢复通知的第一行是上一周期重置前最后一次读到的剩余额度，通常来自重置前 30 秒的主动查询；没有重置前 15 分钟内的读数时省略这一行。上一周期从没用过（重置前仍是 100%）时不通知。其他边界情况见[通知](./architecture.md#通知)。

## 自动点火

点火相关设置在 `ignition` 下：

| 配置项 | 默认值 | 说明 |
| --- | --- | --- |
| `enabled` | `false` | 是否自动点火 |
| `agy_reset` | `false` | Antigravity 全局重置后，解除符合条件的模型暂停并立即点火一次 |
| `start_hour` | `7` | 每天第一次点火的时刻（时）；之后每 5 小时一次 |
| `end_hour` | `22` | 最后一次点火不晚于这个时刻（时）；不晚于 `start_hour` 时指第二天 |
| `grace_seconds` | `3` | 点火请求在时刻之后延迟多少秒发出；窗口的重置加这个延迟不晚于时刻之后 9 分钟时，在重置之后延迟这么多秒。最大 `300`，更大的值按 `300` 处理 |
| `failure_retry_seconds` | `300` | 临时错误后第一次重试的等待时间，`60`～`86400` |
| `failure_backoff_multiplier` | `3` | 每次重试等待时间的倍数 |
| `max_transient_failures` | `3` | 连续失败达到这个次数后暂停到下一个时刻；之后每次失败都暂停到下一个时刻，直到成功 |
| `post_success_hold_seconds` | `60` | 点火成功后至少等待多久才可能再次点火，`15`～`86400` |

默认设置下每天在 07:00、12:00、17:00、22:00 向每个点火目标发一次请求，不管 5 小时窗口是否在计时：窗口已在计时时，请求不改变它的重置时间。一个时刻成功一次就结束；错过的时刻不补点，等下一个时刻。点火时刻按 `timezone` 的本地钟点计算：从 `start_hour` 起每 5 小时一个，不超过 `end_hour`；夏令时跳过的钟点（如 `America/New_York` 3 月第二个星期日的 2 点，`Australia/Lord_Howe` 10 月第一个星期日只跳过半小时的 2 点）当天没有这个时刻，不顺延，也不改变当天其他时刻和时段的结束。定时点火的请求只在时刻之后 10 分钟内发出，计划的发送时间不晚于时刻之后 9 分钟（留 1 分钟给模型列表和请求本身）：重置加 `grace_seconds` 晚于这个时间时不等这个重置，在时刻加 `grace_seconds` 发出，但 5 小时额度已用完时跳过这个时刻，不发请求也不推送；一轮点火拖过这 10 分钟（例如换候选模型）时，剩下的请求不再发出，等下一个时刻。点火失败后的重试和暂停只按时间到期，或在这个目标点火成功（包括“立即点火”）后结束，读到的额度不结束它们；除凭证失效和账号停用外，任何失败最多让目标跳过到下一个时刻，下一个时刻照常再试一次。重试晚于时刻之后 9 分钟时这个时刻对这个目标关闭，重试时间过了也不再发送。连续失败只在第一次暂停时推送通知，成功后重新计。设置页的“自动点火”区按填写的值列出点火时刻。配置文件中的 `end_grace_minutes` 不起作用，读取时忽略。点火时间、模型选择和失败保护的规则见[点火](./architecture.md#点火)。

**Antigravity 全局重置后立即点火**：同时开启 `ignition.enabled`、`ignition.agy_reset`、Antigravity 的监控和点火，并选中相应额度组。插件按 `agy_reset_updates.poll_seconds` 查询 Agy Reset，无需启用转发或配置通知渠道。首次成功读取只记录起点，不补发请求。查询间隔达到或超过一小时可能错过公告。启用这项点火时，Agy Reset 的后台查询不跟随重定向。如果站点返回重定向，本次查询既不触发点火，也不转发通知。

只处理一小时内、置信度至少 90% 的全局重置完成公告。对公告范围内仍因旧额度限制而暂停的模型，插件请本机 Magpie 解除暂停，再向同一账号的同一模型点火一次。指定了点火模型时只处理指定模型。此项不等点火时刻，可能开启新窗口或消耗额度；失败不为该公告重试，不主动查询 Antigravity 额度。

Magpie 不支持核对或解除暂停时跳过。上次读取额度出错且无法确认为额度查询被拒时，插件也会跳过该账号，直到 Magpie 重新读到额度或确认查询被拒。从列出模型开始，一分钟后不再处理新模型，已开始的请求按各自的超时设置结束。详见[全局重置点火](./architecture.md#全局重置点火)。

## 服务

各服务的设置在 `providers` 下，键名为 `codex`、`claude`、`antigravity`：

| 配置项 | 说明 |
| --- | --- |
| `monitor` | 是否监控，默认开启；关闭后这个服务也不点火。开关变化后插件立即开始一轮查询，按新设置载入或移除这个服务的账号 |
| `ignite` | 是否自动点火；`codex` 和 `claude` 默认开启，`antigravity` 默认关闭 |
| `model` | 指定点火模型，留空时自动选择；必须出现在 Magpie 中该服务的模型列表中，可以写模型名或带服务前缀的完整 ID，例如 `agy-cli/gemini-3-flash` |
| `groups` | 仅 Antigravity：允许点火的额度组，默认 `["Gemini"]`；空数组 `[]` 表示一个都不点，省略时使用默认值 |
| `models` | 仅 Antigravity：按额度组指定模型，例如 `{"Gemini": "gemini-3-flash"}`，优先于 `model` |

Antigravity 的 `model` 作用于所有未在 `models` 中单独指定模型的额度组。模型必须属于目标额度组，即使 Magpie 暂时无法列出模型也一样。若同时启用 Gemini 和 Claude / GPT 两组，建议留空 `model`，按需在 `models` 中分组指定。

## 重置信号转发

`codex_reset_updates` 控制 [Did Codex Reset](https://didcodexreset.com/zh.html)（Codex）的转发，`agy_reset_updates` 控制 [Agy Reset](https://agyreset.com/zh)（Antigravity）的转发。开关只控制后台转发，不控制[全局重置点火](#自动点火)。打开额度页时，即使两个开关都关闭，插件也会向两个站点查询[重置排期和历史记录](./architecture.md#重置排期和历史记录)。两者互不影响，配置项相同：

| 配置项 | 默认值 | 说明 |
| --- | --- | --- |
| `enabled` | `false` | 是否转发 |
| `poll_seconds` | `300` | 查询间隔，最小 300 |
| `notify_current_pending` | `true` | 第一次开启时推送当前尚未生效的排期 |

只转发尚未到期的排期和 48 小时内的完成记录，并且只发给选择了 `reset_scheduled` 或 `reset_completed` 的[通知渠道](#通知渠道)；同一次排期有多条帖子时，只在时间或置信度变化时作为排期更新再推送，套餐范围或模型不同的帖子视为另一次排期。转发只发送通知，不影响额度查询和点火。两个网站都是第三方监测站，信号不代表 OpenAI 或 Google 官方确认，也不代表自己的账号已经重置。

## 对外监听

对外监听在“设置”视图的“高级”中设置，用法见 README 的[对外访问](../README.md#对外访问)：

| 配置项 | 默认值 | 说明 |
| --- | --- | --- |
| `public_listen` | `127.0.0.1:8318` | 对外监听地址 |
| `web_enabled` | `false` | 在对外监听上提供页面和接口，需要 `admin_key` |
| `admin_key` | 空 | 管理密钥；开启 `web_enabled` 时没有密钥，页面会生成一个 |
| `mcp_enabled` | `false` | 在对外监听上提供 `/mcp`，需要 `mcp_key` |
| `mcp_key` | 空 | MCP 专用密钥；开启 `mcp_enabled` 时没有密钥，页面会生成一个 |

页面和 MCP 都关闭时不监听。两把密钥不能相同，保存相同的密钥时页面报错；手动编辑 `config.json` 写入相同的密钥时，对外监听不提供页面、接口和 `/mcp`，页面顶部显示原因。

## webhook

`webhook` 是一个对象，在“设置”视图的“通知渠道”中设置。占位符和常见服务的写法见 README 的 [Webhook](../README.md#webhook)。

| 配置项 | 默认值 | 说明 |
| --- | --- | --- |
| `url` | 空 | 请求地址；为空时不启用 |
| `method` | `POST` | `GET`、`POST` 或 `PUT` |
| `headers` | 空 | 请求头，例如 `Authorization: Bearer <token>` |
| `body` | 空 | 请求体；为空时发送内置的 JSON 消息。`GET` 请求不能设置 |
| `success_json` | 空 | 成功条件：JSON 响应中这些顶层字段必须等于给定的值，例如 `{"code": 0}`；为空时只要求 HTTP 状态码为 2xx |

占位符按所在位置自动转义：地址中做 URL 编码；JSON 请求体中做 JSON 字符串转义，所以要写在引号里；表单请求体中做表单编码；请求头中把换行换成空格。没有设置 `Content-Type` 请求头时，请求体是 JSON（占位符写在引号里）就按 JSON 发送，否则按纯文本发送。

自定义请求体只有在内容为 JSON 对象或数组且按 JSON 类型发送时，测试结果和错误信息才显示脱敏后的响应片段。表单和纯文本可能包含服务端原样返回的密钥，因此不显示响应正文。`success_json` 仍然生效。

不写 `body` 时发送的 JSON：

```json
{"source":"lamplighter","kind":"quota","title":"🔴 GPT#rk · 5h 8% | 03h","body":"5h：8% | 03h | 10/10 周六 19:00\n7d：60% | 04d | 10/14 周三 09:00","text":"…","url":"","priority":"high","label":"GPT#rk","time":"2026-10-10T16:00:00+08:00"}
```

Bark 和 webhook 都配置时，两边都选择的通知分别发送；只要有一边发送成功就算送达，不再重试，失败的一边在事件中记为“推送失败”。只有一边选择的通知，由这一边单独重试。各渠道接收的通知见[通知渠道](#通知渠道)。

## 示例

```json
{
  "timezone": "Asia/Shanghai",
  "bark_url": "https://api.day.app/你的device_key",
  "ignition": {"enabled": true, "start_hour": 7, "end_hour": 22},
  "providers": {
    "antigravity": {"ignite": true, "groups": ["Gemini"]}
  },
  "codex_reset_updates": {"enabled": true},
  "agy_reset_updates": {"enabled": true}
}
```
