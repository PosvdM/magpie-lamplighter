<p align="center"><img src="./assets/logo.png" alt="" width="128"></p>

# Lamplighter

[中文](./README.md)

> When he lights his street lamp, it is as if he brought one more star to life, or one flower. — *The Little Prince*

Lamplighter is a plugin for [Magpie](https://github.com/yetone/magpie), published on npm as `magpie-lamplighter` and shown in Magpie as **Lamplighter**. It monitors the quota of the ChatGPT (Codex) and Claude subscription accounts in Magpie, sends alerts through [Bark](https://github.com/Finb/Bark) or a generic webhook, and at fixed ignition times of the day it sends every account one minimal request through Magpie, so that the 5-hour quota windows roll on back to back (a request into a running window leaves it as it is); Antigravity accounts show the quota readings Magpie already has, and can be ignited. Coding agents can read the quota and the notifications over MCP.

The technical documents are in Chinese: [configuration](./docs/configuration.md), [architecture](./docs/architecture.md), [harness plugins](./docs/harness-plugins.md) and [development](./docs/development.md).

![Management page: quota per account and ignition plans](./docs/images/overview.png)

![Quota chart: the 5-hour quota over a 12-hour range, with Claude's two accounts expanded](./docs/images/chart.png)

![Quota chart: the 7-day quota over an 8-day range, with the total line of Claude's two accounts](./docs/images/chart-accounts.png)

## Features

- **Quota monitoring**: queries the quota of Codex accounts on a schedule, reads the quota Magpie records for each account, and shows it in quota cards and charts. The quota of Claude accounts comes only from Magpie; see [Known limitations](#known-limitations).
- **Resets**: compare advance notices, announcements and reset times from [Did Codex Reset](https://didcodexreset.com/) and [Agy Reset](https://agyreset.com/) with the first signs of early recovery in up to 40 days of local quota history. Nearby events may be unrelated. A single account’s recovery does not confirm a global reset.
- **Notifications**: pushed through Bark or a webhook, or read by an agent over MCP; each channel has its own selection of scopes and types. Alerts when the remaining quota of an account, or the total of several accounts, falls to 50%, 20%, 10% and when it runs out; optional recovery notices, pre-reset reminders and forwarding of third-party reset signals. See [Notifications](#notifications).
- **Ignition** (off by default): sends every account a minimal request at fixed times of the day, so that 5-hour windows roll on back to back.
- **MCP**: coding agents can read the quota, history and events, and refresh the quota.

| Service | Source in Magpie | Monitored | Ignition |
| --- | --- | --- | --- |
| ChatGPT / Codex | Magpie's Codex accounts | 5-hour, 7-day | Supported |
| Claude | Magpie's Claude accounts | 5-hour, 7-day, plus separately counted quotas such as Fable | Supported, 5-hour window only |
| Antigravity | Accounts of the agy-cli plugin (`@magpie-community/opencode-agy-cli-auth`) | 5 hours and 7 days of the Gemini and Claude & GPT pools, only as Magpie last read them; refreshed only by hand, one account at a time | Off by default; once on, Gemini only by default |

Magpie's built-in Antigravity accounts (service `antigravity`) and API keys are not monitored; to ignite Antigravity accounts, add them through the agy-cli plugin. Accounts without a 5-hour window (such as ChatGPT Pro) are monitored for their other windows and are not ignited.

## Requirements

- Magpie v0.1.4634 or later. Earlier versions may lack the endpoint Lamplighter reads the account list from; v0.1.4479, for example, shows no accounts.
- The desktop app, `magpie web` and Docker deployments all work. The plugin carries its programs for Linux, macOS and Windows on amd64 and arm64, so nothing is downloaded at install time.
- To ignite Antigravity accounts, install the agy-cli plugin in Magpie and add the accounts there.
- For push notifications, an iPhone with Bark, or a service that receives webhooks. Notifications that an agent reads over MCP need neither.

## Installation

On Magpie's **Plugins** page, open **Discover**, enter `magpie-lamplighter` in the **Have one in mind?** field and click **Install**. Or on the command line:

```sh
magpie plugin add magpie-lamplighter
```

In a Docker deployment, run the command in the container, for example in a container named `magpie`:

```sh
docker exec magpie magpie plugin add magpie-lamplighter
```

When Magpie cannot read the community plugin list, this command fails; `magpie plugin add npm:magpie-lamplighter` installs the npm package by its name directly.

After installation, a **Lamplighter** page appears in the **Plugins** group of the sidebar; opening it starts the plugin. Devices that can reach `magpie web` can open the page in Magpie directly; to reach Lamplighter without going through Magpie, turn on the public listener; see [Public access](#public-access).

A new installation does not ignite. Before turning ignition on:

1. Set the time zone under **Time zone** in the Settings view and click **Save**. The ignition hours and the times on the page and in notifications follow it; without one, ignition and notifications follow the time zone of the system the program runs on, which is UTC in Magpie's Docker image.
2. Turn off Magpie's own warm-up; see [Conflict with Magpie's warm-up](#conflict-with-magpies-warm-up).
3. Tick **Enable ignition** under **Ignition** in the Settings view.

### Plugin options

The plugin has one option, `port`: the port of the internal listener, `8317` by default, through which Magpie's plugin page and tools reach Lamplighter. The default ports, 8317 and the public listener's 8318, are those of CPA and of the CPA edition of Lamplighter; when they run on the same machine, change `port` or `public_listen` (the public listen address). They do not conflict when Magpie runs in Docker, in a network namespace apart from CPA's. To change `port`, open **Installed** on Magpie's **Plugins** page, click **Options** on Lamplighter's row and enter `{"port": 8320}`, or run:

```sh
magpie plugin options magpie-lamplighter '{"port": 8320}'
```

### Updates

When a new version is out, an update icon appears to the right of the version number in the page header. Update it on Magpie's **Plugins** page, or run `magpie plugin update`.

### Data directory

The plugin's configuration (`config.json`), state, quota history and the internal listener's API token (`api-token`) are kept in:

| Environment | Directory |
| --- | --- |
| Magpie's Docker image | `/config/state/lamplighter`, in the `/config` volume, kept across Magpie upgrades and container rebuilds |
| Linux, macOS | `$XDG_STATE_HOME/lamplighter`, or `~/.local/state/lamplighter` when `XDG_STATE_HOME` is not set |
| Windows | `%LOCALAPPDATA%\lamplighter` |

The full rules are in [进程和数据目录](./docs/architecture.md#进程和数据目录) (Chinese).

### Users of the CPA edition

Lamplighter started as a plugin for [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) (CPA), in [PosvdM/cpa-plugin-lamplighter](https://github.com/PosvdM/cpa-plugin-lamplighter). After moving to Magpie, install this plugin. It does not read the CPA edition's configuration or history, so the settings have to be entered again; when both run on the same machine, their ports may conflict; see [Plugin options](#plugin-options).

## Configuration

Settings are changed in the Settings view of the page and take effect on saving. The location of the configuration file, how to edit it by hand and the full list of keys are in the [configuration document](./docs/configuration.md) (Chinese).

## Ignition

A 5-hour quota window starts counting from the first request after a reset; if nobody uses the account after the reset, the window does not start. Ignition is off by default. Once on, Lamplighter follows the time zone set in the Settings view and ignites at fixed times, by default `07:00`, `12:00`, `17:00` and `22:00` each day, sending each account to ignite one ignition request whether its 5-hour window is running or not: a request into a running window does not change its reset and costs only a very small request, and one after the reset starts a new window. The request goes out 3 seconds after the time, or 3 seconds after the window's reset when it resets within about 9 minutes after the time (such as the window the previous time started). While the 5-hour quota is used up, the times before its reset are skipped, without a request or a notification. One success ends the time, also across a restart. A time not ignited within those 10 minutes (for example while Lamplighter is not running or Magpie cannot read a Claude account) is not made up for. The first and the last time can be changed, and the Settings view lists the ignition times they give; an hour that daylight saving time skips has no ignition that day; see [自动点火](./docs/configuration.md#自动点火) (Chinese).

Requests go through the Magpie gateway, pinned to the account, so the gateway does not switch to another account; Claude requests are forwarded by Claude Code inside Magpie and carry Claude Code's system prompt, so they use more input tokens than a direct request. Scheduled ignition retries after a transient error; after repeated failures, or on errors such as rate limits or an unavailable model, it pauses until the next ignition time; failures in a row send one notification, at the first pause, and the count starts over after a success. Retries and pauses end only when their time is up or an ignition succeeds, never because of a quota reading. For an invalid credential or a suspended account it pauses until you sign in again in Magpie or **Ignite now** succeeds. A failed **Ignite now** only shows the error. The rules are in [点火](./docs/architecture.md#点火) (Chinese).

If you enable both Antigravity pools (Gemini and Claude / GPT), leave the shared model blank or [set a model per pool](./docs/configuration.md#服务) (Chinese). Lamplighter skips requests for models outside the target pool. Once a suspension is lifted, a successful **Ignite now** clears the suspension flag. Refreshing the quota alone does not.

**Ignite Antigravity on global reset** (off by default): when quota returns early, Magpie may still pause a model until the original reset time. With this option on, Lamplighter checks new announcements from the third-party site Agy Reset. For each matching model in a selected pool that Magpie still pauses for a pre-reset quota refusal, it lifts the pause and tries one ignition. If you specify an ignition model, only that model qualifies. This may use quota outside the schedule. A successful reply confirms availability, not the remaining quota. See [自动点火](./docs/configuration.md#自动点火) (Chinese).

### Conflict with Magpie's warm-up

Magpie's own warm-up (the built-in plugin **Warm-up and check-in**) also sends requests after a window resets or at set times, starting the 5-hour windows of Codex and Claude. Running it together with Lamplighter's ignition ignites twice. When Lamplighter's ignition is on and Magpie also warms up the 5-hour window of the same accounts, the top of the page lists those accounts; turn their warm-up off in Magpie. Warm-up only at 7-day resets does not conflict.

## Notifications

Set up notifications under **Notification channels** in the Settings view. There are three channels, which can be used together:

- **Bark**: enter the push URL.
- **Webhook**: see [Webhook](#webhook).
- **MCP**: check **Enable MCP notifications**, off by default. Lamplighter keeps the notifications for an agent to read, without Bark or a webhook; see [Reading notifications](#reading-notifications).

Under **Channel scopes and types**, each channel selects:

- **Scope**: **Per account** notifies about the quota of each account, **Total** about the weighted average for each window and the number of accounts with usable quota in a pool.
- **Types**: the three quota levels, exhausted, recovery and reset reminders, and the reset schedules and completed resets of third-party sites.

By default, Bark and the webhook take every type per account. MCP takes only the critical, exhausted and recovery notifications of totals, and completed resets of the sites. The thresholds and the settings for recovery notices, reset reminders and site forwarding apply to every channel; a channel only selects from what they allow.

### Expected recovery

Bark alerts name the exhausted window and give an estimated recovery time. Webhook and MCP notifications also give the percentage expected at each stage. With two accounts of equal weight that reset one after the other, the total first recovers to 50%, then to 100%. When the 5-hour and the 7-day quota are both used up, the later reset counts.

This is an estimate from the known reset times, without new use in the meantime and without paid extra usage; it does not mean that the quota is back. When the recovery of an account is not known, the notification says so and lists only the known part.

### Notifications of totals

- With 0% and 80% left in two accounts of equal weight, the total is 40% and not exhausted. The total is reported as exhausted only once every account is used up. Weights default to the plan's and can be changed with [`account_weights`](./docs/configuration.md#配置项) (Chinese).
- Different windows can block different accounts. For example, one Claude account may have no weekly quota left and the other no 5-hour quota. Even if both totals are positive, you get an exhaustion alert when the last account runs out. With recovery notices enabled, a new reading showing quota in every applicable window of at least one account is enough to report a recovery. Passing a reset time alone does not count as confirmed availability.
- With both **Per account** and **Total** selected, Bark combines the last account running out and the pool becoming unavailable in the same pass into one alert. It names the account and gives the estimated recovery schedule. **Total** alone omits account names.
- When Bark sends “All accounts unavailable”, it skips separate threshold alerts for the drop that triggered it in the same pass. If one account’s 5-hour and weekly quotas recover together, Bark combines their per-account and total recovery alerts. If only the 5-hour quota rises and the weekly limit still blocks that account, with no other account available, Bark says “No accounts available yet”.
- The accounts reset at different times, so a total has no reset time of its own. Its recovery follows the quota actually read, which may be later than the reset of an account.
- The quota of a single account counts as both: a channel gets it with either scope selected, and only once with both. With only **Total** selected, the notification uses a name such as `GPT total` and does not name the account.
- A weighted window total needs a valid reading of every account. While an account cannot be read, notifications of the totals of its windows are paused, and they go on once it can be read. If it stays unreadable, they stay paused until the account is back, or is turned off or removed in Magpie. Per-account notifications of the other accounts and the signals of the sites go on.
- An account turned off in Magpie leaves the totals at once. When an account disappears from Magpie's list, for example because it was removed, Magpie may only be reloading, so notifications of the totals of its windows are paused for 30 minutes first. During that time, even if only one account is left, its notifications go only to channels with **Per account** selected, which MCP does not have by default. After the 30 minutes, the comparison starts anew with the accounts that are left, and changes from the meantime are not sent later.

### Other notifications

Reset schedules and completed resets come from Did Codex Reset and Agy Reset. They need [forwarding](./docs/configuration.md#重置信号转发) (Chinese) to be on and ignore the scope. They do not mean that your own account has reset or has quota available; rely on `list_quotas` or the page for that.

Credential problems, plan changes and ignition pauses always go to the configured Bark and webhook, and never to MCP.

The keys and the types are described in the [configuration document](./docs/configuration.md#通知渠道) (Chinese).

## Public access

The public listener lets other devices reach Lamplighter in a browser or over MCP; it is off by default. Under **Advanced** in the Settings view, tick **Serve the page and API on the public listener** under **Public access** for the page, and **Enable the MCP endpoint** under **MCP** for `/mcp`. The listen address is `127.0.0.1:8318` by default.

- Admin key: for the page and API. Enter it when opening the page through the public address; it is kept in that browser.
- MCP key: for `/mcp` only; see [MCP](#mcp).

The two keys do not stand in for each other; when either part is turned on without a key, the page generates one.

Listening on the public internet directly is not recommended. Keep the public listener on loopback, let a reverse proxy on the same host terminate TLS, and add a firewall or allow-list as needed. The proxy must pass the `Authorization` and `MCP-Protocol-Version` headers.

In a Docker deployment the public listener is inside the container. Set the public listen address to `0.0.0.0:8318`, publish the port when creating the container (for example `-p 127.0.0.1:8318:8318`), and forward to it from a reverse proxy on the host.

Nginx example (replace the domain and certificate paths):

```nginx
server {
    listen 443 ssl;
    server_name quotas.example.com;
    ssl_certificate /etc/letsencrypt/live/quotas.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/quotas.example.com/privkey.pem;
    location / {
        proxy_pass http://127.0.0.1:8318;
        proxy_set_header Authorization $http_authorization;
        proxy_set_header MCP-Protocol-Version $http_mcp_protocol_version;
        proxy_read_timeout 190s;
    }
}
```

Caddy example (the domain resolves to the proxy, and Caddy obtains the HTTPS certificate):

```caddyfile
quotas.example.com {
    reverse_proxy 127.0.0.1:8318 {
        transport http {
            response_header_timeout 190s
        }
    }
}
```

The configuration keys are in [对外监听](./docs/configuration.md#对外监听) and the authentication details in the [architecture document](./docs/architecture.md#对外监听) (both Chinese).

## MCP

MCP lets coding agents read the quota and the notifications. There are two ways in:

| Way | Address | Authentication | Tool names |
| --- | --- | --- | --- |
| Magpie's plugin tools | `/mcp/magpie/tools/magpie-lamplighter` on the Magpie gateway | Same as the Magpie gateway | No prefix, such as `list_quotas` |
| Public listener | `/mcp` on the public listener, `http://127.0.0.1:8318/mcp` by default | MCP key | No prefix |

**Magpie's plugin tools**: they work once the plugin is on, with nothing to set in Lamplighter. Magpie also adds a server named `magpie-lamplighter` to the MCP servers in its **Library**, which agents get directly while the MCP router is on. On Magpie's **Plugins** page, Lamplighter's row can copy the MCP address, which is `http://127.0.0.1:3425/mcp/magpie/tools/magpie-lamplighter` with the gateway on its default `127.0.0.1:3425`. Magpie's combined endpoint `/mcp/magpie/tools` also serves these tools, with names prefixed by `magpie-lamplighter_`, such as `magpie-lamplighter_list_quotas`. From other machines or from outside a Docker container, requests need a Magpie gateway key.

**/mcp on the public listener**: turn it on as in [Public access](#public-access); the **MCP** section gives client configurations. In the examples below, `<key>` is the MCP key; for remote connections, use the reverse proxy's HTTPS address instead.

Claude Code:

```sh
claude mcp add --transport http lamplighter http://127.0.0.1:8318/mcp --header "Authorization: Bearer <key>"
```

Generic client configuration (check your client's documentation for the exact fields):

```json
{"mcpServers":{"lamplighter":{"type":"http","url":"http://127.0.0.1:8318/mcp","headers":{"Authorization":"Bearer <key>"}}}}
```

Codex CLI (with the key in the environment variable `LAMPLIGHTER_MCP_KEY`): `codex mcp add lamplighter --url http://127.0.0.1:8318/mcp --bearer-token-env-var LAMPLIGHTER_MCP_KEY`

Clients that support only stdio: `npx mcp-remote http://127.0.0.1:8318/mcp --header "Authorization: Bearer <key>"`

Tools:

| Tool | Purpose |
| --- | --- |
| `list_quotas(provider?, account?, model?)` | Each account's current quota windows, totals, reset and projected run-out times, credential state and next ignition time |
| `get_quota_history(provider?, account?, window?, range?)` | Quota history, including windows that have disappeared |
| `refresh_quotas(account?)` | Refresh the quota of all accounts or of one; see [Refreshing the quota](#refreshing-the-quota) |
| `get_quota_events(since?, limit?)` | Recent resets, exhaustion, ignition results and credential problems |
| `get_notifications(after?, since?, limit?)` | Read quota alerts, recoveries and reset site signals; see [Reading notifications](#reading-notifications) |

In the account identifiers the tools return, emails keep only the last two characters of the user name (such as `***rk`); full emails are never returned. Field meanings are in [工具数据](./docs/architecture.md#工具数据) (Chinese).

### Reading notifications

Enable MCP notifications first; see [Notifications](#notifications). Reading them through Magpie's plugin tool does not need the public listener. Lamplighter does not wake an agent: the client calls `get_notifications` at intervals.

1. Call `get_notifications({"after": "latest"})` once. It returns no notifications, only the `cursor` of the current position.
2. Then call `get_notifications({"after": "<cursor>"})` at intervals. It returns the notifications after that position, oldest first. Save the returned `cursor` for the next call. While `has_more` is `true`, read the next page at once.
3. Leave out notifications whose `id` was seen before.

Without `after`, the newest page is returned; `since` reads from a time on and cannot be combined with `after`. Reading removes nothing, and clients do not affect each other. At most 1000 notifications are kept, for 30 days; turning MCP notifications off deletes them. `gap: true` means that some notifications are no longer kept; use `list_quotas` for the current quota. All fields are in [通知收件箱](./docs/architecture.md#通知收件箱) (Chinese).

In [Pi Roam](#pi-roam-and-other-harnesses), a plugin can read the notifications at intervals for you and deliver them to the main sessions that are working. Other clients have to call `get_notifications` at intervals themselves.

### Refreshing the quota

`refresh_quotas` refreshes at most once every 60 seconds overall. A call within a limit refreshes nothing and returns the reason, usually with the seconds to wait.

- **Codex**: queries the quota directly.
- **Claude**: has Magpie read the account again, at most once every 10 minutes per account.
- **Antigravity**: has Magpie read the account again only when `account` names that one account, at most once every 10 minutes per account. Refreshing all accounts and scheduled queries never read Antigravity accounts.

The 10-minute limits are shared with **Refresh** on the page. Magpie reads the Antigravity quota through the official agy client, and one read can send several requests to Google. Frequent reads may put the account at risk: do not let an agent refresh an Antigravity account on a schedule or again and again, only when it really needs a current reading.

### Pi Roam and other harnesses

For Pi Roam there is a separate plugin, [pi-roam-lamplighter](https://github.com/PosvdM/pi-roam-lamplighter) (Chinese). It provides the five tools above as native Pi Roam tools. From version 0.2.0 on, automatic receiving can be turned on for each connection (off by default): it delivers new notifications to the main sessions that are working, without a subscription in each session and without waking idle ones. The tools and the notifications use the same address and MCP key, with no MCP server to configure in Pi Roam. The plugin connects only to Lamplighter's own `/mcp`, not to Magpie's plugin tools, so [turn on the MCP endpoint](#public-access) first.

To write a plugin for another harness, see [Harness 插件接入](./docs/harness-plugins.md) (Chinese), with example code for calling the tools and receiving notifications.

## Webhook

Besides Bark, a webhook can send notifications to Feishu, ntfy, DingTalk, Telegram and other services, or to your own program. Under **Notification channels** in the Settings view, enter the `url` from the table below in **Webhook URL**, the `body` in **Body** and the `success_json` in **Success condition (optional)**. The keys, the JSON sent without a body and the escaping of placeholders are in the [configuration document](./docs/configuration.md#webhook) (Chinese).

For form or plain-text request bodies, Lamplighter hides the response body to avoid exposing keys echoed by the server. It still checks `success_json` if configured.

The URL, headers and body may contain placeholders:

| Placeholder | Content |
| --- | --- |
| `{{title}}` | Notification title |
| `{{body}}` | Notification body |
| `{{text}}` | Title and body separated by a newline |
| `{{url}}` | Link: the history page for Did Codex Reset and Agy Reset notices, the https appeal link for suspension notices, empty otherwise |
| `{{priority}}` | `high` when the quota falls to the third threshold or runs out, the plan changes, ignition pauses, the credential is invalid, the account is suspended or rate-limited; `normal` otherwise |
| `{{kind}}` | Notification type: `quota` quota drop, `recovery` quota recovered, `reminder` reset reminder, `plan` plan changed, `circuit` ignition paused, `credential` credential invalid, `suspended` account suspended, `rate_limited` rate limited, `credential_ok` credential restored, `codex_reset` Did Codex Reset, `agy_reset` Agy Reset, `test` test notification |
| `{{label}}` | Quota group, such as `GPT#rk` or `GPT#main`, or `GPT total` for a total; empty for notifications not tied to a quota group |
| `{{time}}` | Send time in RFC 3339, in the plugin's time zone |

Formats for common services follow. They are based on each service's documentation and have not all been tested.

| Service | `url` | `body` | `success_json` |
| --- | --- | --- | --- |
| ntfy | `https://ntfy.sh/` | `{"topic":"<topic>","title":"{{title}}","message":"{{body}}"}` | Not needed |
| Feishu | `https://open.feishu.cn/open-apis/bot/v2/hook/<token>` | `{"msg_type":"text","content":{"text":"{{text}}"}}` | `{"code":0}` |
| DingTalk | `https://oapi.dingtalk.com/robot/send?access_token=<token>` | `{"msgtype":"text","text":{"content":"{{text}}"}}` | `{"errcode":0}` |
| WeCom | `https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=<key>` | `{"msgtype":"text","text":{"content":"{{text}}"}}` | `{"errcode":0}` |
| Discord | `https://discord.com/api/webhooks/<id>/<token>` | `{"content":"{{text}}"}` | Not needed |
| Slack | `https://hooks.slack.com/services/<path>` | `{"text":"{{text}}"}` | Not needed |
| Telegram | `https://api.telegram.org/bot<token>/sendMessage` | `{"chat_id":"<chat_id>","text":"{{text}}"}` | Not needed |

- Feishu, DingTalk and WeCom return HTTP 200 even when sending fails, with the error code in the response, so set a success condition; otherwise failed notifications count as sent.
- The plugin does not support the signature verification of Feishu and DingTalk bots. Use a custom keyword or an IP allow-list in the bot's security settings instead; with a keyword, put it in the body, for example `"text":"Lamplighter {{text}}"`.

## Known limitations

- Lamplighter runs with Magpie's plugin host. After a plugin is installed or updated or its options change, and after the plugin host is replaced for using too much memory, Lamplighter starts again only at the next plugin call; until then it does not query, ignite or notify. Opening Lamplighter's page, calling its tools, or a request served by a plugin such as agy-cli starts it, so open the page once after these. Running in the background needs support from Magpie, which has been requested upstream ([yetone/magpie#7114](https://github.com/yetone/magpie/issues/7114)).
- The quota and plan of Claude accounts come only from the readings Magpie keeps: Magpie notes the quota from Claude Code's replies and also reads it with Claude Code's `/usage`, and Lamplighter reads Magpie's readings every 60 seconds. Quota used outside Magpie (on the Claude website, or by Claude Code on another machine) shows only after Magpie reads the account again. When the reading has not changed for 6 hours, Lamplighter asks Magpie to refresh it once; while refreshes bring no new reading, the next one waits 30 minutes, doubling up to 6 hours, and an account whose last read by Magpie failed is refreshed at most once every 6 hours. You can also click the account's "Refresh" on the page or call `refresh_quotas`, at most once every 10 minutes per account. These gaps are kept in `state.json` and survive a restart of the plugin; saving an account's note only updates the page for a Claude account and asks Magpie for no refresh. On a refresh request Magpie may run `/usage`, or defer the read, or fail to read the account; an account added by a setup-token, for one, cannot be read with `/usage`.
- A window whose reset time has passed while the reading has not changed shows as full. When Magpie's last read of the account failed, the account shows why, the quota on that card is neither shown nor counted in the totals, the windows already shown are not treated as full, and the account is not ignited automatically; **Ignite now** still works. When the card has only the error and no quota, the account's windows are removed from the page; the account stays in its quota group, marked **Unreadable** and left out of the totals, and is not ignited automatically until Magpie reads its quota again. When Magpie says the account has to be signed in again, it is marked **Signed out**, any older quota on the card is removed from the page too, and it counts as an invalid credential, with a notification; it recovers once it is signed in again in Magpie and Magpie reads its quota. When the reading of an unused 5-hour window has no reset time while the reset last read has not come yet, it only means that Magpie could not read the reset, so the reading is not shown: the page keeps the window it showed (or none, when the window had been removed) and treats it as full only at that reset. Windows Magpie no longer reports (such as a separately counted weekly quota) are removed from the page.
- The Antigravity quota comes only from the readings Magpie keeps. Magpie reads an account only when that account is refreshed (in Magpie, with "Refresh" on the account's card on Lamplighter's page, or with `refresh_quotas` naming the account), and may read agy's signed-in account on its own. Each read sends requests, possibly several, to Google through the official agy client, so scheduled queries, "Refresh all" and `refresh_quotas` without an account do not read Antigravity accounts, and refreshing one again and again is not recommended. An account can be refreshed once every 10 minutes; the gap is kept in `state.json` and survives a restart of the plugin. The card shows when Magpie read the quota, which may be long ago. An account Magpie has not read yet has no quota, and its card says so; its remaining quota is unknown. When Magpie fails to read the account, the card still shows the last reading, with the reason. When agy refuses the quota check and there is no reading, the card shows the models Magpie has recorded as out of quota, with their estimated recovery. These records cover the listed models only and do not count in charts, alerts or scheduled ignition. When quota returns early, Magpie may keep a record until the pause is lifted or the model answers again.
- Antigravity accounts are ignited at every ignition time as well, except while the reading shows the 5-hour quota used up and not yet reset, or another window used up. When Magpie reads a full window that resets about 5 hours after the reading, and the last successful ignition did not start it, the window has not started: the page shows **Window not started** without its reset, and no reset reminder is sent for it. When Magpie fails to read the account, scheduled ignition continues, unlike that of a Claude account. Global-reset ignition requires a valid reading, an account not yet read, or an explicit refusal of the quota check.
- Before each Antigravity ignition, Lamplighter checks that agy is signed in to this account; when the check fails, it does not ignite, and the events say why. For the first account agy signed in to by itself, the credential is in the system keychain on macOS and Windows, which Lamplighter does not read, so the check cannot pass; on Linux it fails too when agy has signed in to another account or no email was recorded for the account. Add the account again in Magpie with the agy-cli plugin's "Add another Google account" to ignite it; when agy has merely signed in to another account, sign agy back in to this one.
- When Magpie's `MAGPIE_ADDR` is a LAN address, the gateway requires a gateway key and Lamplighter cannot reach it.

## Security and risk

- Magpie's plugin page marks this plugin with a “Program file” warning, because the package contains compiled programs for each platform and Magpie's local check cannot read what is in them. The programs are built from source by this repository's GitHub Actions; the [provenance](https://www.npmjs.com/package/magpie-lamplighter#provenance) on npm lists the commit and the build.
- The plugin reads the Codex account sign-ins, proxy settings, warm-up settings, limit notices and pauses in Magpie's configuration directory. The Codex tokens are used only in memory, to query quotas, and never written to logs or disk. The plugin reads no token or credential file of Claude accounts. agy's sign-in files of an Antigravity account serve only to confirm the account and compute a fingerprint; their tokens serve no request and are never written to logs or disk. The files read are listed in [凭证](./docs/architecture.md#凭证), [网络出口](./docs/architecture.md#网络出口), [Magpie 的预热](./docs/architecture.md#magpie-的预热) and [额度记录](./docs/architecture.md#额度记录) (Chinese).
- The Codex quota is queried directly from OpenAI's quota endpoint, without going through the Magpie gateway, over the same proxy Magpie uses for that account; when the proxy cannot be resolved, the query is skipped instead of going direct.
- The Claude quota and plan are read only through the Magpie gateway; the plugin sends nothing to Anthropic. Magpie may run Claude Code to read a Claude account again, so an idle Claude account runs Claude Code at most about every 6 hours.
- The plugin only reads the Codex tokens and never refreshes them: refreshing replaces the refresh token, so a refresh by the plugin would sign Magpie out. When a token has expired, the plugin asks Magpie to read the account's quota again, at most once every 30 minutes per account in automatic queries.
- The plugin sends nothing to Google. The Antigravity quota is read only through the Magpie gateway; the plugin asks Magpie to read an Antigravity account only when that one account is refreshed on the page or with `refresh_quotas`, and each read by Magpie sends requests to Google through the official agy client.
- External addresses the plugin connects to: `chatgpt.com` (Codex quota), `api.github.com` (update check), `didcodexreset.com` and `agyreset.com` (when you open the quota page, forward the site’s notifications, or check Agy Reset for global-reset ignition), the configured Bark and webhook addresses, and the configured proxy servers. Ignition requests and the reads of the Claude quota go only to the Magpie gateway. Requests to the Magpie gateway do not follow redirects. When global-reset ignition is active, background checks of Agy Reset also reject redirects, including checks shared with notification forwarding. Other external requests follow redirects.
- Before an error text is written to the log, the state, the events and the history, or shown on the page, in the API, over MCP and in notifications, emails keep only the last two characters of the user name (such as `***rk`), URLs lose their query and user info, and token-like strings become an ellipsis. The rules are in [错误文本的脱敏](./docs/architecture.md#错误文本的脱敏) (Chinese).
- `bark_url`, `webhook`, `admin_key` and `mcp_key` are stored in plain text in `config.json` (mode 600), readable by anyone who can read the data directory, reach the internal listener or holds the admin key.
- The internal listener serves Magpie only, binds only to loopback and accepts only requests whose Host is a loopback address. Its API takes a token, generated anew each time the program starts and kept in `api-token` in the data directory (mode 600). Other web pages in a browser cannot get the token and cannot call the API. The internal listener's page needs no token and carries it, so programs on the same machine (in the same container for Docker) can still get the token from the page or from `api-token` and reach the API.
- Each service has its own restrictions on third-party tools using subscription accounts. Using accounts through Magpie, sending scheduled ignition requests and querying quota may all put an account at risk; judge for yourself.

## Development

The plugin's structure, data flow and design constraints are in the [architecture document](./docs/architecture.md); building, testing and releasing are in the [development document](./docs/development.md). Both are in Chinese.

## License

[AGPL-3.0-or-later](./LICENSE). If you distribute a modified version, or provide a modified version to others over a network, you must publish its source code under the same license.
