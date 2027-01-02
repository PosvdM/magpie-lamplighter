# Harness 插件接入

本文写给第三方 Harness（运行 Agent 的程序）的插件作者，说明如何把 Lamplighter 的五个工具做成 Harness 的原生工具，以及如何把额度通知送进会话。Harness 已支持 MCP、只需要查询额度时，直接[配置 MCP 服务器](../README.md#mcp)即可，不需要写插件。

服务端的完整行为见架构文档的[协议与鉴权](./architecture.md#协议与鉴权)、[工具数据](./architecture.md#工具数据)和[通知收件箱](./architecture.md#通知收件箱)，本文只写接入时要处理的部分。`get_notifications` 需要 Lamplighter 0.11.0 或更高版本，更早的版本对它返回 JSON-RPC 错误 `-32602`；通知中的 `recovery_estimate` 需要 0.12.0 或更高版本。

## 连接

插件连接 Lamplighter 自己的 `/mcp`，默认地址为 `http://127.0.0.1:8318/mcp`。用户需要做两项设置：

1. [开启 MCP 接口](../README.md#对外访问)，得到 MCP 密钥。
2. 需要接收通知时，另外[启用 MCP 通知](../README.md#通知)。这个开关与 MCP 接口的开关无关，默认关闭。

工具和通知共用一份地址和密钥，不要让用户为两者分别填写，也不要要求用户另外配置通用 MCP 服务器。允许保存多个连接时，工具应有选择连接的参数；没有指定且有多个连接可用时返回错误并列出连接，不要代为选择，以免查错或刷新了另一台机器上的账号。

密钥随每个请求发送，因此：

- 只接受 HTTPS 地址，本机回环地址可以用 HTTP。不跟随重定向。
- 放进请求头之前检查密钥，只接受 `^[\x21-\x7e]+$`。密钥中间有换行时，Node.js 的 `fetch` 和 `Headers` 抛出的错误带有完整的密钥，不能把这个错误写进日志或显示出来。
- 密钥存入 Harness 的密钥库，不写进日志、错误文字、工具结果和发给模型的内容。地址改变后要求重新填写密钥，避免旧密钥发到新地址。
- 从后端进程发请求。网页或 Electron 渲染进程会带上 `Origin`，除本机来源外都返回 403。

## 协议

`/mcp` 是无会话状态的 MCP Streamable HTTP，协议版本为 `2025-06-18` 和 `2025-03-26`。每个请求都是 `POST`，带 `Authorization: Bearer <MCP 密钥>`，响应是一份 JSON，没有 SSE，也没有 `Mcp-Session-Id`。依次发送 `initialize`、`notifications/initialized`，然后用 `tools/call` 调用工具。Lamplighter 重启后不需要重新握手。

工具的返回值是 `content[0].text` 中的 JSON 文字，没有 `structuredContent` 和 `outputSchema`。插件应解析后把对象交给 Harness，让脚本可以按字段读取。

调用可能在 HTTP、JSON-RPC 和工具执行三处失败。工具执行成功时，还要检查返回值中的 `ready` 和 `ok`：

| 位置 | 情况 | 处理 |
| --- | --- | --- |
| HTTP 状态 | 3xx 地址被重定向；401 密钥不对；403 `Origin` 不是本机；404 `/mcp` 没有开启；400 协议版本不支持 | 停止重试，提示用户检查设置 |
| 无法连接 | Lamplighter 没有运行，或对外监听没有开启 | 提示用户检查，通知的读取延长间隔后重试 |
| `initialize` 返回的 `protocolVersion` | 不是插件支持的版本 | 停止重试，提示用户更新插件或 Lamplighter |
| 响应不是 JSON | 地址不对，或反向代理返回了自己的页面 | 提示用户检查，不显示正文；通知的读取延长间隔后重试 |
| JSON-RPC `error` | `-32602` 工具名、参数名或参数类型不对；`-32000` 同时执行的调用超过 4 个 | 前者修正调用，后者稍后重试 |
| 工具结果 `isError: true` | 参数的值无效、账号不唯一、超时、通知文件读不出等，`content[0].text` 为原因 | 把原因交给模型 |
| 返回值 `ready: false` | Lamplighter 正在启动，没有数据 | `retry_after_seconds` 秒后再调用，不要当作没有额度或没有通知 |
| 返回值 `ok` | 只有 `refresh_quotas` 有，`false` 表示被限频或失败，`true` 也不保证每个账号都已刷新 | 见[刷新结果](#刷新结果) |

两种调用错误的响应，第一个是 JSON-RPC 错误，第二个是工具错误：

```json
{"jsonrpc":"2.0","id":3,"error":{"code":-32602,"message":"limit must be an integer"}}
{"jsonrpc":"2.0","id":4,"result":{"content":[{"type":"text","text":"Account must match exactly one account label or email"}],"isError":true}}
```

启动期间的返回值：

```json
{"ready": false, "state": "starting", "certain": false, "retry_after_seconds": 30, "note": "Lamplighter is starting and has not loaded quota data yet; this is not an empty quota list. Retry after retry_after_seconds."}
```

客户端的超时要长于服务端：查询类工具最长 10 秒，`refresh_quotas` 最长 180 秒。下面的示例分别用 15 秒和 190 秒。

## 工具

工具名和参数与 Lamplighter 保持一致，说明文字可以取自 `tools/list`，或对照 [`npm/tools.js`](../npm/tools.js)。参数都可以省略，除 `limit` 为整数外都是字符串；省略时不要传 `null`，Lamplighter 会拒绝。

空字符串与省略相同：`refresh_quotas` 的 `account` 为 `""` 时会刷新 Antigravity 以外的全部账号，`get_notifications` 的 `after` 为 `""` 时返回最近一页旧通知。模型可能用空字符串填写不需要的参数，所以插件应在发送前拒绝空字符串，提示省略这个参数，不要替模型删掉它再调用，`refresh_quotas` 尤其如此。

| 工具 | 参数 | 返回值的主要字段 |
| --- | --- | --- |
| `list_quotas` | `provider`、`account`、`model` | `groups[]`：`accounts[].windows[]` 和 `totals[]`；`accounts_without_windows[]` |
| `get_quota_history` | `provider`、`account`、`window`（`5h`、`7d` 或窗口 ID）、`range`（默认 `24h`） | `series[]`：`account`、`window`、`points[]` |
| `get_quota_events` | `since`、`limit`（1～100，默认 50） | `events[]`，从新到旧 |
| `refresh_quotas` | `account` | `ok`、`as_of`、`skipped[]`，失败时为 `error`、`cooldown`、`retry_after_seconds` |
| `get_notifications` | `after`、`since`、`limit`（1～100，默认 50） | `notifications[]`（从旧到新）、`cursor`、`has_more`、`gap`、`enabled` |

`range` 接受 `1h`、`3h`、`6h`、`12h`、`24h`、`26h`、`4d`、`8d`、`15d`、`1mo`、`36d`。`since` 是带时区的 RFC 3339 时间，在 `get_notifications` 中不能与 `after` 同时使用。

`list_quotas` 的返回值（省略了部分字段）：

```json
{
  "as_of": {"iso": "2026-12-01T06:10:00Z", "relative": "in 0s"},
  "certain": true,
  "groups": [{
    "provider": "codex",
    "group": "GPT",
    "accounts": [{
      "account": "***am",
      "credential_invalid": false,
      "windows": [{
        "window": "five-hour", "kind": "5h", "remaining_percent": 0,
        "reset": {"iso": "2026-12-01T08:00:00Z", "relative": "in 1h50m0s"},
        "age_seconds": 600, "stale": false
      }]
    }],
    "totals": [{"window": "five-hour", "weighted_remaining_percent": 21, "first_exhausting_account": "***am"}]
  }],
  "accounts_without_windows": []
}
```

- `null` 表示未知，不是 0。`accounts_without_windows` 中的账号和带 `quota_unreadable` 的账号剩余额度未知。
- `stale: true` 表示读数过旧，`age_seconds` 是读数距今的秒数。
- 筛选条件没有匹配的账号时，`list_quotas` 照常返回，`groups` 为空，不报错。Magpie 无法访问时也可能为空，都不能理解为额度用完。
- 带 `model` 时返回候选的额度组，`certain` 为 `false`，不能据此断定请求会用哪个账号。
- `account` 可以使用返回值中的账号标识。标识来自用户写的备注，可能随备注改变，不要用作持久的键。

### 刷新结果

`ok: true` 不保证每个账号都有新读数：

- **刷新全部账号**（不传 `account`）：只要读到账号列表就返回 `ok: true`。单个账号失败、超时或仍在冷却中时，结果不会列出。
- **`skipped`**：这次没有刷新的账号和原因，例如 Antigravity 账号，不包括刷新失败的账号。指定单个账号时也可能出现。
- **确认结果**：刷新后调用 `list_quotas`，查看账号的 `recent_error`，以及窗口的 `updated`（来自 Magpie 的读数还有 `read_at`）是否更新。时间早于这次刷新时，仍是旧读数。

Antigravity 账号只能逐个刷新，`account` 必须只匹配一个账号，最好用 `list_quotas` 返回的完整标识。几个账号共用的名称会被拒绝。

`refresh_quotas` 全局每 60 秒最多一次，Claude 和 Antigravity 账号各自每 10 分钟最多一次，与页面共用。命中全局限制，或指定的账号仍在冷却中时：

```json
{"ok": false, "error": "全局刷新冷却中：refresh_quotas 全局每 60 秒最多刷新一次，请稍后再试", "cooldown": "global", "retry_after_seconds": 60, "retry_at": {"iso": "2026-12-01T06:11:00Z", "relative": "in 1m0s"}}
```

`cooldown` 为 `global` 或 `account`，刷新因其他原因失败时没有这一项，`retry_after_seconds` 可能没有。插件把结果原样交给模型，不要自动重试。等待超时后，已经提交的刷新仍可能完成，用 `list_quotas` 查看读数的时间。

### 权限

`tools/list` 不带 `annotations`，Harness 无法从中看出哪些工具有副作用，需要插件自己声明：

- `list_quotas`、`get_quota_history`、`get_quota_events` 和 `get_notifications` 只读。
- `refresh_quotas` 会用用户的账号发出请求，按有副作用的工具处理，遵守 Harness 的确认规则。对 Antigravity 账号频繁刷新可能带来账号风险，见 [README](../README.md#刷新额度)。

只向获准使用这个连接的会话提供工具。子代理能用哪些工具，按 Harness 的工具授权和继承规则决定，建议只授予任务需要的工具。例如在 Pi Roam 中，派出子代理时没有指定 `tools`，它会继承主代理的查询和刷新工具，所以派工时应按需收窄；子代理只在用户要求时才刷新，通知也不直接发给子代理。MCP 密钥不区分只读和刷新，插件仍须自己执行会话的权限限制。

收到通知不等于用户允许刷新额度、切换模型或重新发送请求。插件不要在收到通知后自动做这些事。

## 最小示例

以下 TypeScript 只用 Node.js 自带的功能，没有 npm 依赖，在 Node.js 26.15.1 和 Lamplighter 0.12.0 上验证。它只适用于 Lamplighter 的 `/mcp`，没有处理 SSE、会话和 OAuth，不能当作通用 MCP 客户端。

首次调用先握手，同时发起的调用共用一次握手，最多等待 15 秒，之后才开始计算工具调用的超时。调用开始时已经取消的，直接返回，不握手。握手期间取消其中一个调用不会中断握手，这个调用要等握手结束才返回，不会再发出工具请求。

```ts
// lamplighter.ts：调用 Lamplighter 的工具。
export type Json = Record<string, any>;
export type Call = (name: string, args?: Json, signal?: AbortSignal) => Promise<Json>;
type Kind = "args" | "network" | "http" | "response" | "version" | "rpc" | "tool";

/** message 不含密钥，可以显示给用户和模型。 */
export class LamplighterError extends Error {
  kind: Kind;
  code: number; // HTTP 状态或 JSON-RPC 错误码，没有时为 0
  constructor(kind: Kind, code: number, message: string) {
    super(message);
    this.kind = kind;
    this.code = code;
  }
}

export function connect(address: string, key: string): Call {
  const url = URL.parse(address);
  const local = ["127.0.0.1", "[::1]", "localhost"].includes(url?.hostname ?? "");
  if (!url || !(url.protocol === "https:" || (url.protocol === "http:" && local)))
    throw new LamplighterError("args", 0, "地址必须是 HTTPS 或本机的 HTTP");
  if (url.username || url.password || url.search || url.hash)
    throw new LamplighterError("args", 0, "地址不能含用户名、密码、查询参数和 #");
  // 先检查再放进请求头：密钥中间有换行时，fetch 抛出的错误带有完整的密钥
  if (!/^[\x21-\x7e]+$/.test(key)) throw new LamplighterError("args", 0, "密钥为空，或含有空白、换行或非 ASCII 字符");
  const fail = (kind: Kind, code: number, message: unknown) =>
    new LamplighterError(kind, code, String(message).replaceAll(key, "***"));
  let id = 0;
  let version: Promise<string> | undefined;

  async function post(message: Json, signal: AbortSignal, protocol?: string): Promise<Json> {
    let response: Response;
    let text: string;
    try {
      response = await fetch(url!, {
        method: "POST",
        redirect: "manual", // 不跟随重定向，3xx 按 HTTP 错误处理
        signal,
        headers: {
          Authorization: `Bearer ${key}`,
          "Content-Type": "application/json",
          Accept: "application/json, text/event-stream",
          ...(protocol && { "MCP-Protocol-Version": protocol }),
        },
        body: JSON.stringify({ jsonrpc: "2.0", ...message }),
      });
      text = await response.text();
    } catch {
      if (signal.aborted && signal.reason?.name !== "TimeoutError") throw signal.reason; // 调用方取消
      throw fail("network", 0, signal.aborted ? "请求超时" : "无法连接 Lamplighter");
    }
    if (!response.ok) throw fail("http", response.status, `HTTP ${response.status}`);
    if (response.status === 202) return {}; // 通知没有响应正文
    let answer: Json | undefined;
    try {
      answer = JSON.parse(text);
    } catch {} // 例如代理返回的 HTML，不把正文放进错误
    if (answer?.error) throw fail("rpc", answer.error.code, answer.error.message);
    if (!answer?.result) throw fail("response", 0, "响应不是 MCP 的格式，请检查地址和反向代理");
    return answer.result;
  }

  async function handshake(): Promise<string> {
    const signal = AbortSignal.timeout(15_000);
    const params = { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "my-harness", version: "1.0.0" } };
    const { protocolVersion } = await post({ id: ++id, method: "initialize", params }, signal);
    if (typeof protocolVersion !== "string") throw fail("response", 0, "握手响应中没有协议版本");
    if (protocolVersion !== "2025-06-18") throw fail("version", 0, "不支持服务端的 MCP 协议版本");
    await post({ method: "notifications/initialized" }, signal, protocolVersion);
    return protocolVersion;
  }

  return async (name, args = {}, signal) => {
    signal?.throwIfAborted(); // 已取消时不握手
    // 空字符串等于省略参数：account 为空会刷新全部账号，after 为空会返回旧通知
    for (const [field, value] of Object.entries(args))
      if (typeof value === "string" && !value.trim()) throw fail("args", 0, `${field} 不能为空，不需要时请省略`);
    version ??= handshake().catch((error) => {
      version = undefined; // 下次调用时重新握手
      throw error;
    });
    const protocol = await version;
    const limit = AbortSignal.timeout(name === "refresh_quotas" ? 190_000 : 15_000);
    const result = await post(
      { id: ++id, method: "tools/call", params: { name, arguments: args } },
      signal ? AbortSignal.any([signal, limit]) : limit,
      protocol,
    );
    const text = result.content?.[0]?.text;
    if (result.isError) throw fail("tool", 0, text);
    try {
      return JSON.parse(text);
    } catch {
      throw fail("response", 0, "工具的返回值不是 JSON");
    }
  };
}
```

查询各额度组的合计：

```ts
import { connect } from "./lamplighter.ts";

const call = connect(process.env.LAMPLIGHTER_URL ?? "http://127.0.0.1:8318/mcp", process.env.LAMPLIGHTER_MCP_KEY ?? "");
const quotas = await call("list_quotas", { provider: "codex" });
if (quotas.ready === false) console.log(`正在启动，${quotas.retry_after_seconds} 秒后重试`);
else
  for (const group of quotas.groups)
    for (const total of group.totals) console.log(group.group, total.window, total.weighted_remaining_percent);
```

密钥从环境变量 `LAMPLIGHTER_MCP_KEY` 读取，正式的插件应使用密钥库。运行：

```sh
node main.ts
```

Harness 自带 MCP 客户端，或已经依赖官方 SDK 时，用它代替 `connect`。`@modelcontextprotocol/sdk` 1.32.3 可以连接 Lamplighter，注意：

- 同样先检查地址、密钥和空字符串参数，SDK 不检查这些。
- 在 `StreamableHTTPClientTransport` 的 `requestInit` 中设置 `Authorization` 和 `redirect: "error"`。
- SDK 每个请求默认 60 秒超时，调用 `refresh_quotas` 时在 `callTool` 的第三个参数中设置 `timeout: 190_000`。
- SDK 握手后会尝试用 GET 打开 SSE，Lamplighter 返回 405，属于正常情况。
- `callTool` 遇到 `isError` 时不抛出异常，需要自己检查，再解析 `content[0].text`。

## 接收通知

Lamplighter 不主动推送，插件定时调用 `get_notifications`，再用 Harness 的接口唤醒会话。读取不消费通知，进度全部由插件保存。

### 游标

- **开始接收**：用 `after: "latest"` 取得当前末尾的游标，不回放此前的通知。
- **继续读取**：把上次的 `cursor` 原样传给 `after`。`has_more` 为 `true` 时立即读下一页，否则等到下次检查。
- **订阅与手动查询分开**：模型手动调用 `get_notifications` 时，不使用也不更新订阅的游标，否则订阅会漏掉通知。多个会话订阅同一连接时可以共用一个读取循环，但各自保存待投递的通知。

返回的一页：

```json
{
  "enabled": true,
  "notifications": [
    {"id": "eb99fb97d63096c61d1fb66f", "time": "2026-12-01T06:10:00Z", "type": "critical", "scope": "total", "provider": "codex", "group": "GPT", "window": "five-hour", "remaining_percent": 8},
    {"id": "5b0c1e7f2a9d4c3388e6a1f0", "time": "2026-12-01T06:10:00Z", "type": "exhausted", "scope": "total", "provider": "claude", "group": "Claude", "window": "five-hour", "remaining_percent": 0, "recovery_estimate": {"steps": [{"at": "2026-12-01T17:00:00+08:00", "remaining_percent": 50}, {"at": "2026-12-02T09:00:00+08:00", "remaining_percent": 100}], "incomplete": false, "other_windows": [{"window": "7d", "remaining_percent": 42}]}},
    {"id": "36868c48d9f7208342aad805", "time": "2026-12-01T06:10:00Z", "type": "reset_completed", "scope": "global", "provider": "codex", "reset_at": "2026-12-01T05:30:00Z", "source": "codex_reset", "models": ["all_models"], "confidence": 90}
  ],
  "cursor": "OGU4YmM1YzlmYzI4ZjkzNi4y",
  "has_more": false,
  "gap": false
}
```

Lamplighter 0.14.0 起，`scope: "total"` 的 `exhausted` 和 `recovery` 可能带 `window: "availability"`。此时显示“已确认可用账号 `available_accounts`/`total_accounts`”。分母是参与该组的账号总数；分子只计各项限制都已有可用读数的账号。过了重置时间但还没有读数的账号不计入分子。`remaining_percent` 和下方各阶段的百分比都是可用账号占比，不能显示为加权剩余额度。真实窗口的 `recovery` 只说明该窗口恢复，其他窗口仍可能用完。

跨窗口耗尽后，`availability` 恢复可能与加权窗口恢复同时到达。例如，甲的周额度从 0% 恢复到 100%，乙的周额度仍为 58%，但乙用完了 5 小时额度。两号权重相同时，`seven-day` 合计为 79%，`availability` 为 1/2（50%）。两项有各自的 `id`，不能只按服务、额度组和类型去重。客户端按原游标读取，遇到不认识的窗口也要推进游标。

### 预计恢复

`exhausted` 通知的 `recovery_estimate` 说明额度预计何时恢复，字段和算法见架构文档的[耗尽后的预计恢复](./architecture.md#耗尽后的预计恢复)。显示或写进消息时：

- **写明是估算**：它假设期间没有新用量，不考虑付费的额外用量，不表示额度已经恢复。实际恢复看 `recovery` 通知或 `list_quotas`。
- **分阶段列出**：`remaining_percent` 是到那时累计可用的百分比。合计的第一个阶段通常只恢复一部分，不要写成全部恢复。
- **同时给出时间和等待时长**：`at` 带 Lamplighter 时区的偏移，跨天时写出日期。等待时长从通知的 `time` 算起并注明，重新投递时文字才不会变化。
- **标明不完整**：`incomplete` 为 `true` 时写明只是已知的部分；`steps` 为空时写“恢复时间未知”，不要改用 `reset_at`，那时额度可能仍受其他窗口限制。
- **限制长度**：阶段多时先列最早的几个，并写明还有更多。最多有 20 个阶段。
- **兼容旧通知**：这一项可能不存在，例如来自 0.11.0 的通知，这时照常显示其他字段。

### 中断和重复

每读完一页，在同一次写入中保存新游标、这一页待投递的通知和已见的 `id`，读到末尾后再投递。只保存游标而没有保存通知，中途退出就会漏掉这一页；读完所有页才保存，断线后就要从头读。

Harness 接下消息后、插件记下结果前退出时，重启后会再投递一次。Harness 的发送接口支持幂等键时，为每批通知生成固定的键，重试时使用同一个键和同样的正文。

按 `id` 去重，保留最近 1000 个，与收件箱的上限相同。Lamplighter 自己异常退出时，可能把同一条通知用两个 `id` 存入两次，这种重复无法识别，处理通知的逻辑应能承受偶尔的重复。

### 特殊响应

| 响应 | 含义 | 处理 |
| --- | --- | --- |
| `ready: false` | 正在启动，没有 `cursor` | 显示正在启动，保留原游标和待投递的通知，`retry_after_seconds` 秒后再读 |
| `gap: true` | 有通知已删除，或收件箱已重建，这一页从现存最旧的一条开始 | 保存新游标，告诉模型可能漏了通知，当前额度用 `list_quotas` 查询 |
| `enabled: false` | MCP 通知未启用（默认关闭），或用户已关闭，收件箱为空 | 提示用户启用 MCP 通知，保存返回的游标，丢弃待投递的通知，按原间隔继续检查，重新开启后从这里接着读 |
| 请求失败 | 断线、超时、`isError` | 保留原游标，延长间隔后重试。保存的游标已损坏时，`isError` 的原因以 `after must be a cursor` 开头，重试没有用，应重新订阅并告诉模型可能漏了通知 |

收件箱重建或从备份恢复后，`gap` 之后的内容可能包括订阅之前或已经处理过的通知，需要按 `time` 排除：

1. 每轮读第一页之前，先发一个请求（如 `ping`），把响应的 `Date` 头作为这一轮的时间。`time` 是 Lamplighter 的时钟，所以不用插件所在机器的时间。订阅时和每轮读到末尾时，把这一轮的时间保存为标记。
   - 必须每轮重新取得。共用的握手可能是很久以前的，用它的时间会放过已经处理过的旧通知。
   - 必须在读取之前取得，不能用通知页自己的 `Date` 头或读完后的时间。读取之后才存入的通知，`time` 可能早于这个时间，以后出现 `gap` 时会被误当作旧通知排除。
   - 反向代理可能改写 `Date` 头。代理与 Lamplighter 不在同一台机器时，两者的时钟需要同步。
2. 出现 `gap` 时，把当时的标记记为下限，与游标在同一次写入中保存。排除 `time` 早于下限的通知，同一秒的按 `id` 去重。
3. `gap` 只出现在断开处的第一页，后面的页为 `false`，但仍要使用这个下限，中途断线或重启后也一样。这一轮读到末尾（`has_more` 为 `false`）才清除下限、更新标记；中途再次出现 `gap` 时保留最初的下限。

### 检查间隔

没有会话需要接收时不检查。需要时建议每 30 秒一次，失败后逐次加倍，最长 5 分钟。Lamplighter 每 60 秒读一次 Magpie 记下的读数，缩短检查间隔不能让它提前刷新读数。不要用轮询 `list_quotas` 代替通知，也不要为了得到通知而定时刷新。

取消订阅、停用插件、删除连接、归档会话或撤销权限时，中止进行中的请求并丢弃待投递的通知。投递前再检查一次订阅是否仍然有效。恢复后用 `after: "latest"` 重新开始。

### 唤醒会话

按 Harness 提供的能力选择投递方式：

| 会话状态 | 投递方式 |
| --- | --- |
| 空闲 | 启动一轮新的对话 |
| 正在工作 | 当前工具执行完后加入，不中断工具；不支持时排到这一轮结束后 |
| Harness 不能从外部唤醒会话 | 在界面上提示，用户下次发消息时附上 |

- 每次唤醒都消耗模型额度，把同时到达的通知合并成一条消息。数量多时限制一次投递的条数。
- 只投递给主会话，由用户决定是否开启，默认关闭。可以逐个会话订阅，也可以设一个总开关，只投递给正在工作的会话。采用后一种方式时：
  - **不另外启动**：通知只随主代理本来就要发出的下一次模型请求附上，不为通知单独发起请求或开始新的一轮，上表的投递方式在这里不适用。主代理正在等子代理时，通知留到子代理交付、主代理继续工作时一并附上。空闲、停止或归档的会话不投递。
  - **共用游标**：连接从没有会话工作变为有会话工作时，用 `after: "latest"` 取得新游标。已有会话在工作时，后来开始工作的会话沿用这个游标，不重置，否则先开始的会话会漏掉还没读到的通知。没有会话在工作时停止检查。
  - **每个会话的接收下限**：会话开始工作时，按[特殊响应](#特殊响应)中的方法取 Lamplighter 的时间，作为这个会话的下限，只把 `time` 晚于下限的通知放入它的队列。共用游标可能还没读到末尾，没有下限时，开始工作之前产生、之后才读到的通知也会发给它。`time` 只精确到秒，同一秒的通知分不清先后，不投递。取得下限之前不向这个会话投递。
  - **队列不跨工作**：每个会话有自己的队列。工作结束时丢弃队列和下限，还没附上的通知不留到下一项工作；再次开始工作时重新取下限。
  - 投递前再次确认会话仍在同一项工作中。无法确认时不投递：漏掉的通知可以用 `list_quotas` 补查，误唤醒则会消耗模型额度。
- 通知中的账号标识等文字按不可信数据处理：只取已知字段，检查类型和长度，用固定句式写成消息，并注明来自插件而不是用户。忽略不认识的 `type`。
- 一条通知只说明一个窗口。`scope` 为 `total` 时是窗口的加权合计或可用账号数，为 `account` 时是单个账号。
- `reset_scheduled` 和 `reset_completed` 是第三方网站的预告和报告，不是对用户账号的实测。消息中要写明这一点，不能据此告诉模型额度已经恢复。账号的实测结果看 `recovery` 通知或 `list_quotas`。

### 接收示例

以下代码接着使用[最小示例](#最小示例)中的 `lamplighter.ts`，为一个会话接收通知。插件实现 `Host` 的四个方法：`load` 和 `save` 读写持久存储，`wake` 把通知送进会话，`report` 显示接收状态。

```ts
// watch.ts：一个订阅的接收循环。
import { setTimeout as sleep } from "node:timers/promises";
import { type Call, type Json, LamplighterError } from "./lamplighter.ts";

export type State = { cursor: string; seen: string[]; pending: Json[]; missed: boolean };
export type Host = {
  load(): Promise<State | undefined>;
  save(state: State): Promise<void>; // 整体替换并落盘，中途退出时保留原来的内容
  wake(notices: Json[], missed: boolean): Promise<void>; // Harness 接下消息后才返回
  report(problem: string | undefined): void; // 显示接收状态，undefined 表示正常接收
};

/** 读一页并保存，读到末尾后投递。返回到下一次调用的秒数。 */
export async function step(call: Call, host: Host, signal: AbortSignal): Promise<number> {
  const old = await host.load();
  const page = await call("get_notifications", { after: old?.cursor ?? "latest", limit: 100 }, signal);
  if (page.ready === false) {
    host.report("Lamplighter 正在启动");
    return page.retry_after_seconds; // 没有游标，保留原来的状态
  }
  const seen = old?.seen ?? [];
  const fresh = page.notifications.filter((notice: Json) => !seen.includes(notice.id));
  const state: State = {
    cursor: page.cursor,
    seen: [...seen, ...fresh.map((notice: Json) => notice.id)].slice(-1000),
    pending: page.enabled ? [...(old?.pending ?? []), ...fresh] : [], // 通知已关闭时丢弃
    missed: page.enabled && (page.gap || old?.missed === true),
  };
  await host.save(state);
  if (page.has_more) return 0;
  if (state.pending.length || state.missed) {
    signal.throwIfAborted(); // 已取消订阅时不投递
    await host.wake(state.pending, state.missed);
    await host.save({ ...state, pending: [], missed: false });
  }
  host.report(page.enabled ? undefined : "MCP 通知未启用，请在 Lamplighter 的设置中启用");
  return 30;
}

/** 重试没有用的错误：重定向，地址、密钥或版本不对。 */
const fatal = (error: unknown) =>
  error instanceof LamplighterError &&
  (error.kind === "version" || error.code === -32602 || (error.kind === "http" && error.code < 500 && ![408, 429].includes(error.code)));

export async function watch(call: Call, host: Host, signal: AbortSignal): Promise<void> {
  let failures = 0;
  while (!signal.aborted) {
    let wait: number;
    try {
      wait = await step(call, host, signal);
      failures = 0;
    } catch (error) {
      if (signal.aborted) return;
      // 其他错误来自 Host 的实现，内容未知，不直接显示
      host.report(error instanceof LamplighterError ? error.message : "保存或投递通知失败");
      if (fatal(error)) return;
      wait = Math.min(30 * 2 ** failures++, 300);
    }
    await sleep(wait * 1000, undefined, { signal }).catch(() => {});
  }
}
```

开启订阅时运行 `watch(call, host, controller.signal)`，取消时调用 `controller.abort()`，等 `watch` 返回后删除保存的状态，以免进行中的一步又把状态写回。同一个订阅只能运行一个循环。

没有正常接收时，`report` 给出原因：调用、保存或投递失败，Lamplighter 正在启动，或 MCP 通知未启用。请求成功不等于正常接收，插件必须显示这些原因，否则用户不知道收不到通知。示例对 HTTP 错误只给出状态码，插件应按[协议](#协议)中的表格换成用户能操作的提示。遇到重定向、密钥不对、协议版本不支持等重试没有用的错误时，`watch` 报告后返回，用户修改设置后再启动；其他情况继续检查。MCP 通知已启用，并且读到末尾、投递完成后，才以 `report(undefined)` 清除提示。

示例没有处理权限检查、损坏的游标、`gap` 后按 `time` 排除旧通知、消息的幂等键和单次投递的条数，这些取决于 Harness。

## 参考实现

[pi-roam-lamplighter](https://github.com/PosvdM/pi-roam-lamplighter) 是 Pi Roam 的插件。五个工具都注册为 Pi Roam 的原生工具，与通知共用同一份地址和密钥，不依赖 Pi Roam 中配置的 MCP 服务器。工具名和参数与 Lamplighter 相同，另加可选的 `connection` 选择连接。手动调用工具不影响自动接收的进度。

0.2.0 或更高版本在工作时自动接收通知：为连接开启一次自动接收（默认关闭）后，新通知送到正在工作、并且有权使用这个连接的主会话，包括等待子代理完成工作的主会话，不需要在会话中订阅。通知随主代理的下一次模型请求附上，等待子代理期间的通知随子代理的交付一并带入，不另外启动模型请求。空闲的会话不会被通知唤醒。0.1.0 需要在每个主会话中开启订阅，仍可以读取 Lamplighter 0.12.0 的通知。

## 检查

发布插件前，用假数据或独立数据目录中的 Lamplighter 验证，不要用真实账号测试刷新：

- 密钥不对、`/mcp` 未开启、地址会重定向或返回 HTML 时，给出可操作的提示；通知循环重试期间也显示原因。
- 密钥中间有换行或其他无效字符时，发送前就拒绝。日志和提示中没有密钥。
- `account`、`after` 等参数为空字符串时拒绝调用，`refresh_quotas` 没有发出请求。
- `ready: false`、`isError` 和 `ok: false` 都没有当作正常的额度数据，`ok: true` 没有说成所有账号都已刷新。
- 首次订阅不回放旧通知；超过 100 条时按顺序读完；读到一半断线或重启后不漏、不重复。
- 关闭 MCP 通知再开启、出现 `gap`（包括之后的几页中途断线）、取消订阅后的行为符合上文。
- 手动调用 `get_notifications` 后，订阅照常收到同一条通知。
- 只投递给正在工作的会话时：后开始工作的会话收不到它开始之前产生的通知，先开始的会话不漏；工作结束后，没附上的通知不进入下一项工作；通知没有引起额外的模型请求。
- `recovery_estimate` 缺失、`steps` 为空、`incomplete` 为 `true` 和有多个阶段时，文字都没有把估算写成已经恢复。
- 收到通知后没有自动调用 `refresh_quotas`。
