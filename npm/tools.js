// The tools the plugin gives Magpie's agents: one for each tool of
// Lamplighter's own MCP server (toolDefinitions in internal/mcp/server.go),
// with the same names, arguments and descriptions. Each one runs through the
// internal listener's POST /api/tools/{name}. npm/test/tools.test.mjs checks
// the names and arguments against internal/mcp.

const ACCOUNT = "Exact returned account label (unique), base label before #n, original first note line, or full email; omitted means all. Shared base labels or note names select multiple accounts, which refresh rejects. Exact returned labels take priority over other matches."

const NOT_READY = " Returns ready=false, certain=false and state=starting with retry_after_seconds=30 instead of data until the engine runs and completes its first full poll; a credential-list failure counts as ready. These are successful tool results, not errors."

const text = (description) => ({ type: "string", description })

export const TOOLS = {
  list_quotas: {
    description: "Read current quota windows grouped by provider and quota pool, weighted remaining totals and earliest account exhaustion. Per-account fields include remaining percent, reset/start state, forecast consumption in percentage points per hour, estimated exhaustion and pre-reset risk, seven-day even-pace budget, freshness/source/error/credential state (credential_invalid, account_suspended), next ignition, plan and weight. A window Magpie read has read_at, when Magpie read it, which age_seconds and stale follow. Antigravity (agy-cli) figures are Magpie's last reading of the account. Magpie reads an Antigravity account when the user refreshes it in Magpie or on the Lamplighter page, and may read agy's signed-in account on its own; this plugin's tools never ask it to. An Antigravity account Magpie has not read yet is listed under accounts_without_windows with usage_not_read=true, a usage_note and next_ignition, and no quota figures; its remaining quota is unknown, neither 0% nor 100%. Claude figures are Magpie's last reading of the account, which Magpie takes from Claude Code's replies or with Claude Code's /usage; usage outside Magpie shows after Magpie reads the account again. This plugin asks Magpie to refresh a reading 6 hours old, less often while refreshes bring no new reading; Magpie may run /usage for it, defer the read, or be unable to read the account (such as one added by a setup-token). When Magpie's last read of a Claude account failed, the account carries the error, its windows are not counted as reset, and it is not ignited automatically; when Magpie has no reading of it to stand by, it stays in its quota pool with quota_unreadable=true, unreadable_reason (Magpie's reason) and no windows, and counts in no total. When Magpie says the account must be signed in again, credential_invalid=true. Time objects contain ISO 8601 with timezone and relative time. Null means unknown. Forecasts are estimates. When the quota history cannot be read, history_unavailable=true: current quota figures are returned as usual, and the forecasts that need the history (rates and exhaustion estimates other than seven-day ones) are null. Model filtering returns conservative candidate pools with certain=false because Magpie's aliases, routing rules and live account selection are not visible to this plugin. Accounts use the first note line with embedded emails masked, else *** plus the email user name's last two characters (or all characters if shorter; e.g. ***rk), else account-number. Duplicate labels receive unique #n suffixes; full emails are never returned." + NOT_READY,
    properties: {
      provider: text("Provider ID, e.g. codex or claude; omitted means all."),
      account: text(ACCOUNT),
      model: text("Magpie model ID or alias. Returns conservative candidates, never a definitive routing claim."),
    },
  },
  get_quota_history: {
    description: "Read downsampled quota history, including retired windows. An account Magpie cannot read keeps its quota pool name. At most 2000 points total and 200 per series. provider is a provider ID; account is an exact account label or email. window accepts 5h, 7d or a window ID. range accepts 1h, 3h, 6h, 12h, 24h, 26h, 4d, 8d, 15d, 1mo, 36d (default 24h). Each point has timestamp, relative time, remaining percent and active/passive source." + NOT_READY,
    properties: {
      provider: text("Provider ID, e.g. codex or claude; omitted means all."),
      account: text(ACCOUNT),
      window: text("Window kind (5h, 7d) or exact window ID."),
      range: text("Named history range; default 24h."),
    },
  },
  refresh_quotas: {
    description: "Request an active quota refresh for all accounts or one exact account label or email. Requires a running engine, but does not wait for its first full poll. A non-running engine returns ready=false, state=starting and retry_after_seconds=30. This response does not consume the refresh limit. Running-engine attempts are globally limited to once per 60 seconds, including refresh failures. Ambiguous account filters are rejected. Returns retry_after_seconds when throttled. The refresh runs at most 48 seconds once the engine takes it. A call through the Magpie tool host waits at most 50 seconds, a call to the plugin's own /mcp endpoint at most 180 seconds; when the engine is busy and does not take the refresh in time, the call ends with a timeout error, and queued work may still complete. Antigravity accounts are never refreshed, as each Magpie read of one sends a request to Google through the official agy client: only the user can refresh one, on the Lamplighter page. They are listed under skipped with the reason, and asking for one of them alone returns ok=true and skipped at once, without using the refresh limit. A Claude account is refreshed by asking Magpie to read it again, at most once per account in 10 minutes, a limit that survives plugin restarts; Magpie may run Claude Code's /usage for it, defer the read, or be unable to read the account. A refresh sooner fails without asking Magpie, and Magpie's last reading stays. Read list_quotas afterward for per-account freshness and errors.",
    properties: {
      account: text(ACCOUNT),
    },
  },
  get_quota_events: {
    description: "Read recent quota reset, exhaustion, ignition success/failure and credential problem events, newest first. credential_invalid events carry reason auth, suspended or rate_limited and source ignite or query; credential events of an account without quota groups yet have an empty group. since is an RFC3339 timestamp with timezone; limit is an integer, 1-100 (default 50). In-memory retention is at most 200 events of all kinds. Account filters elsewhere use exact account labels or email, never credential paths." + NOT_READY,
    properties: {
      since: text("RFC3339 timestamp with timezone; omitted means all retained events."),
      limit: { type: "integer", minimum: 1, maximum: 100, description: "Maximum events, default 50." },
    },
  },
}

// toolArguments turns a tool call's arguments into the string map that
// /api/tools/{name} takes: absent and null ones left out, limit, an
// integer, as its decimal digits. An argument the tool does not take, or
// one other than limit that is no string, is refused, as Lamplighter's MCP
// server refuses it: /api/tools/{name} does not check the names.
export function toolArguments(name, args) {
  const out = {}
  const known = TOOLS[name]?.properties ?? {}
  for (const [key, value] of Object.entries(args ?? {})) {
    if (value === undefined || value === null) continue
    if (!Object.hasOwn(known, key)) throw new Error(`Unknown argument: ${key}`)
    if (key === "limit" && Number.isInteger(value)) out[key] = String(value)
    else if (typeof value === "string") out[key] = value
    else throw new Error(key === "limit" ? "limit must be an integer" : `${name}: arguments must be strings except limit`)
  }
  return out
}
