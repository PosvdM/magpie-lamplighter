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
    description: "Read current quota windows grouped by provider and quota pool, weighted remaining totals and earliest account exhaustion. Per-account fields include remaining percent, reset/start state, forecast consumption in percentage points per hour, estimated exhaustion and pre-reset risk, seven-day even-pace budget, freshness/source/error/credential state (credential_invalid, account_suspended), next ignition, plan and weight. A window Magpie read has read_at, when Magpie read it, which age_seconds and stale follow. Antigravity (agy-cli) figures are Magpie's last reading of the account. Magpie reads an Antigravity account when refreshed in Magpie, on the Lamplighter page, or with refresh_quotas for that single account, and may read agy's signed-in account on its own; refreshing all accounts skips it. An Antigravity account Magpie has not read yet is listed under accounts_without_windows with usage_not_read=true, a usage_note and next_ignition, and no quota figures; its remaining quota is unknown, neither 0% nor 100%. Claude figures are Magpie's last reading of the account, which Magpie takes from Claude Code's replies or with Claude Code's /usage; usage outside Magpie shows after Magpie reads the account again. This plugin asks Magpie to refresh a reading 6 hours old, less often while refreshes bring no new reading; Magpie may run /usage for it, defer the read, or be unable to read the account (such as one added by a setup-token). When Magpie's last read of a Claude account failed, the account carries the error, its windows are not counted as reset, and it is not ignited automatically; when Magpie has no reading of it to stand by, it stays in its quota pool with quota_unreadable=true, unreadable_reason (Magpie's reason) and no windows, and counts in no total. When Magpie says the account must be signed in again, credential_invalid=true. Time objects contain ISO 8601 with timezone and relative time. Null means unknown. Forecasts are estimates. When the quota history cannot be read, history_unavailable=true: current quota figures are returned as usual, and the forecasts that need the history (rates and exhaustion estimates other than seven-day ones) are null. Model filtering returns conservative candidate pools with certain=false because Magpie's aliases, routing rules and live account selection are not visible to this plugin. Accounts use the first note line with embedded emails masked, else *** plus the email user name's last two characters (or all characters if shorter; e.g. ***rk), else account-number. Duplicate labels receive unique #n suffixes; full emails are never returned." + NOT_READY,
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
    description: "Request an active quota refresh for all accounts or one exact account label or email. Requires a running engine, but does not wait for its first full poll. A non-running engine returns ready=false, state=starting and retry_after_seconds=30. This response does not consume the refresh limit. Running-engine attempts are globally limited to once per 60 seconds, including refresh failures. Ambiguous account filters are rejected. Throttled calls return ok=false with error and cooldown (global or account), plus retry_after_seconds and retry_at when known. The refresh runs at most 48 seconds once the engine takes it. Lamplighter itself waits at most 50 seconds on the tool route used by Magpie and 180 seconds on its own /mcp endpoint (Lamplighter's own wait limits, not the host's); when the engine is busy and does not take the refresh in time, the call ends with a timeout error, and queued work may still complete. Antigravity (agy-cli) accounts are skipped when refreshing all accounts (listed under skipped with the reason), because each Magpie read sends a request to Google through the official agy client; specify one exact Antigravity account to refresh it through Magpie. Each Claude or Antigravity (agy-cli) account is refreshed at most once in 10 minutes, shared with page refreshes and surviving plugin restarts; Magpie may read it through Claude Code or the official agy client, defer the read, or be unable to read the account. A refresh during cooldown fails without asking Magpie, and a failed or stale refresh returns ok=false while Magpie's last reading stays. Read list_quotas afterward for per-account freshness and errors.",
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
  get_notifications: {
    description: "Read the notifications Lamplighter keeps for MCP clients, oldest first: quota levels (notice, low, critical, exhausted), recovery, reminder, and reset signals of public sites (reset_scheduled, reset_completed). The user chooses the types and scopes on the Lamplighter page; the MCP channel is off by default and needs no push channel. Reading consumes nothing: each client keeps its own cursor. To subscribe, call once with after=latest, which returns only the current cursor, then poll with after set to the last returned cursor; repeat at once while has_more=true, and leave out items whose id was seen before. Without after and since, returns the newest page. after returns the items behind a cursor; since returns the items from an RFC3339 time on, inclusive, and the next page is read with after. after and since exclude each other. cursor is opaque. gap=true means that items asked for are no longer kept, or that the cursor belongs to an inbox that was rebuilt; the page then starts at the oldest item kept. At most 1000 notifications are kept, for 30 days, across restarts. enabled=false means that the user turned the channel off, which also deletes its notifications. Each item is about one window and has id, time (when it was recorded, UTC), type, scope (account, total: weighted window quota or pool availability, or global: a site's signal), provider, and as far as known group, account (an account label as in list_quotas at that time), window, remaining_percent, reset_at, source (agy_reset, codex_reset), models and confidence (0-100). For scope total and window availability, available_accounts counts confirmed usable accounts among total_accounts. remaining_percent is their unweighted share; recovery steps forecast that share. After a cross-window outage, availability and weighted window recoveries may arrive together with distinct IDs. A single window recovering need not make an account usable. reset_at is a stated or predicted time and does not show that quota is available; read list_quotas for that. An exhausted item also has recovery_estimate, a forecast made with the notification and no sign that quota is back: steps, earliest first, each with at (RFC3339, in Lamplighter's time zone) and remaining_percent, the cumulative percentage of this window expected to be usable from then on without new use, counting every used-up window that applies to the account; incomplete=true when the time of some account is unknown or later steps are left out, with steps empty when no time is known; and, when known, other_windows, the window and remaining_percent of the other windows of the same scope and quota group at that time. Returns ready=false and state=starting with retry_after_seconds=30 and no cursor while the engine starts; keep the last cursor and retry.",
    properties: {
      after: text("Cursor returned by an earlier call; returns the items behind it. latest returns no items, only the current cursor."),
      since: text("RFC3339 timestamp with timezone, inclusive; not together with after."),
      limit: { type: "integer", minimum: 1, maximum: 100, description: "Maximum notifications, default 50." },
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
