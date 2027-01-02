const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const { test } = require("node:test");

const source = fs.readFileSync(path.join(__dirname, "page.js"), "utf8");
// Load the actual pure functions without starting the DOM or polling timers.
function context(names, globals) {
  const code = names.map((name) => {
    const match = source.match(new RegExp("  function " + name + "\\([^]*?\\n  }"));
    assert.ok(match, name);
    return match[0];
  }).join("\n");
  const ctx = vm.createContext(globals || {});
  vm.runInContext(code, ctx);
  return ctx;
}

// CSS.supports("color", v) of a browser, for the color values the tests use.
const fakeCSS = { supports: (prop, v) => prop === "color" && /^(#[0-9a-f]{3,8}|(rgba?|hsla?|oklch|color-mix)\(.*\)|[a-z]+)$/i.test(v) };

test("a save counts as applied only by its own config token or a later one", () => {
  const ctx = context(["tokenApplied", "checkApplied"], { status: { config: { bark_url: "已设置" } } });
  const tokens = ["a1", "b2", "c3"];
  assert.equal(ctx.tokenApplied(tokens, "b2", "a1"), false);
  assert.equal(ctx.tokenApplied(tokens, "b2", "b2"), true);
  assert.equal(ctx.tokenApplied(tokens, "b2", "c3"), true);
  assert.equal(ctx.tokenApplied(tokens, "b2", ""), false);
  assert.equal(ctx.tokenApplied(tokens, "b2", undefined), false);
  // A token saved elsewhere, or a redacted value in the status, proves nothing.
  assert.equal(ctx.tokenApplied(tokens, "b2", "other"), false);
  assert.equal(ctx.tokenApplied(tokens, "zz", "c3"), false);

  const settled = [];
  ctx.savedTokens = tokens;
  const wait = (token) => {
    const w = { token, done: (v) => { settled.push([token, v]); ctx.applyWaits = ctx.applyWaits.filter((x) => x !== w); } };
    return w;
  };
  ctx.applyWaits = [wait("b2"), wait("c3")];
  ctx.status.config_applied_token = "b2";
  ctx.checkApplied();
  assert.deepEqual(settled, [["b2", true]]);
  assert.equal(ctx.applyWaits.length, 1);
  ctx.status.config_applied_token = "c3";
  ctx.checkApplied();
  assert.deepEqual(settled.at(-1), ["c3", true]);
  assert.equal(ctx.applyWaits.length, 0);
  assert.doesNotMatch(source, /function sameConfig|mcp_key_set/);
});

test("config tokens are 16 hexadecimal digits", () => {
  const ctx = context(["newConfigToken"], { crypto: require("node:crypto").webcrypto, Uint8Array });
  const a = ctx.newConfigToken(), b = ctx.newConfigToken();
  assert.match(a, /^[0-9a-f]{16}$/);
  assert.notEqual(a, b);
});

test("account names are saved in account_names by pin and clearing removes the entry", async () => {
  const writes = [];
  const ctx = context(["saveAccountName", "rereadConfig"], {
    rawConfig: { account_names: { "codex/b": "B" } }, status: { accounts: [{ auth_index: "codex/a" }] },
    API: "api",
    patchConfig: async (patch) => { writes.push(plain(patch)); Object.assign(ctx.rawConfig, patch); return "token"; },
    loadConfig: async () => {}, api: async () => ({}), renderStatus: () => {}, loadHistory: () => {},
  });
  await ctx.saveAccountName({ auth_index: "codex/a" }, "A");
  assert.deepEqual(writes.pop(), { account_names: { "codex/b": "B", "codex/a": "A" } });
  assert.equal(ctx.status.accounts[0].note, "A");
  await ctx.saveAccountName({ auth_index: "codex/a" }, "");
  assert.deepEqual(writes.pop(), { account_names: { "codex/b": "B" } });
  ctx.rawConfig.account_names = { "codex/a": "A" };
  await ctx.saveAccountName({ auth_index: "codex/a" }, "");
  assert.deepEqual(writes.pop(), { account_names: null });
});

test("drag targets use layout midpoints rather than animated rectangles", () => {
  const ctx = context(["accountDropIndex"]);
  const rows = [0, 100, 200].map((offsetTop) => ({
    offsetTop, offsetHeight: 80,
    getBoundingClientRect: () => { throw new Error("animated geometry must not be read"); },
  }));
  assert.equal(ctx.accountDropIndex(rows, 49, 10), 0);
  assert.equal(ctx.accountDropIndex(rows, 51, 10), 1);
  assert.equal(ctx.accountDropIndex(rows, 150, 10), 1);
  assert.equal(ctx.accountDropIndex(rows, 151, 10), 2);
  assert.equal(ctx.accountDropIndex(rows, 999, 10), 3);
});

test("queued inline weights merge changes and an empty field removes only its own override", async () => {
  const states = [], writes = [];
  const ctx = context(["saveAccountField", "accountFieldHost", "fmtWeight", "rereadConfig"], {
    rawConfig: {}, saveQueue: Promise.resolve(), history: null,
    saveHost: () => ({}), saveEntry: (_, input) => ({ input }),
    translate: (key) => key, setSaveState: (...args) => states.push(args),
    claimState: () => () => {}, showApplied: () => {},
    patchConfig: async (patch) => { writes.push(plain(patch)); Object.assign(ctx.rawConfig, patch); return "token"; },
    loadConfig: async () => {}, renderAccounts: () => {},
  });
  const input = (value) => ({ value, parentNode: { firstChild: {} }, accountSaved: "", accountEdit: 1, accountDirty: true, validity: { badInput: false }, hasAttribute: () => false, getAttribute: () => "weight" });
  const a = input("2.5"), b = input("7");
  ctx.saveAccountField(a, { account: { name: "a" } });
  ctx.saveAccountField(b, { account: { name: "b" } });
  await ctx.saveQueue;
  assert.deepEqual(plain(ctx.rawConfig.account_weights), { a: 2.5, b: 7 });
  a.value = ""; a.accountEdit++;
  ctx.saveAccountField(a, { account: { name: "a" } });
  await ctx.saveQueue;
  assert.deepEqual(plain(ctx.rawConfig.account_weights), { b: 7 });
  for (const bad of ["0", "-1", "Infinity", "NaN"]) {
    ctx.saveAccountField(input(bad), { account: { name: "a" } });
  }
  const invalidEmpty = input(""); invalidEmpty.validity.badInput = true;
  ctx.saveAccountField(invalidEmpty, { account: { name: "a" } });
  await ctx.saveQueue;
  assert.equal(writes.length, 3);
  assert.equal(states.length, 5);
});

test("an earlier account name save does not overwrite a newer unsaved edit", async () => {
  const ctx = context(["saveAccountField", "accountFieldHost", "fmtWeight", "rereadConfig"], {
    saveQueue: Promise.resolve(), history: null, saveHost: () => ({}), saveEntry: (_, input) => ({ input }),
    claimState: () => () => {}, translate: (key) => key, renderAccounts: () => {},
    saveAccountName: async () => {},
  });
  const input = { value: "first", parentNode: { firstChild: {} }, accountSaved: "old", accountEdit: 1, accountDirty: true, getAttribute: () => "name" };
  ctx.saveAccountField(input, { account: { name: "a", note: "old\nrest" } });
  input.value = "new unsaved draft"; input.accountEdit++;
  await ctx.saveQueue;
  assert.equal(input.value, "new unsaved draft");
  assert.equal(input.accountDirty, true);
  assert.equal(input.accountPending, 0);
});

// Minimal DOM doubles exercise the actual state aggregation and save queue.
function saveNode(tagName, attrs = {}) {
  return {
    tagName, id: attrs.id || "", name: attrs.name || "", children: [], attrs: { ...attrs },
    value: "", validity: { badInput: false }, accountSaved: "", accountEdit: 1, accountDirty: true,
    get textContent() { return (this.text || "") + this.children.map(n => n.textContent).join(""); },
    set textContent(value) { this.text = value; this.children = []; },
    getAttribute(name) { return this.attrs[name] ?? null; },
    hasAttribute(name) { return name in this.attrs; },
    setAttribute(name, value) { this.attrs[name] = value; },
    removeAttribute(name) { delete this.attrs[name]; },
    appendChild(node) { this.children.push(node); return node; },
    querySelector(selector) { return selector === ".save-state" ? this.children[0] : null; },
    closest() { return null; },
  };
}

const saveFunctions = ["saveHost", "saveControls", "saveItemKey", "saveEntry", "renderSaveState",
  "updateSaveEntry", "setSaveState", "claimState", "editSaveState"];
function stateContext(names = [], globals = {}) {
  return context([...saveFunctions, ...names], {
    saveSerial: 0,
    translate: (key, ...args) => {
      if (key === "save_field_failed") return "✕ " + args[0] + " save failed";
      if (key === "save_failure_reason") return ": " + args[0];
      if (key === "save_failed_compact") return "✕ Save failed";
      if (key === "save_more_failed") return " (" + args[0] + " more failed)";
      return key;
    },
    saveText: text => text,
    saveItemLabel: input => input.id === "account-order-state" ? "Order" : input.getAttribute("data-account-field") || input.name,
    el: (tag, attrs) => saveNode(tag.toUpperCase(), attrs),
    clear: node => { node.textContent = ""; },
    maskedNodes: text => [{ textContent: text }],
    ...globals,
  });
}

function accountSaveContext(fail) {
  const heading = saveNode("H2", { id: "account-order-state" });
  const section = { tagName: "SECTION", querySelector: selector => { assert.equal(selector, ".card-title"); return heading; } };
  const row = { account: { name: "a", note: "old" }, getAttribute: () => "a" };
  const ctx = stateContext(["saveAccountField", "accountFieldHost", "fmtWeight", "saveAccountOrder", "rereadConfig"], {
    fail, rawConfig: {}, saveQueue: Promise.resolve(), history: null, pendingOrder: null,
    $: () => heading, toast: () => {},
    showApplied: say => { say("waiting", "waiting"); say("saved", "applied"); },
    saveAccountName: async () => { if (ctx.fail === "name" || ctx.fail === "unauthorized") throw new Error(ctx.fail); },
    patchConfig: async patch => {
      if (ctx.fail === "weight" && patch.account_weights || ctx.fail === "order" && patch.account_order) throw new Error("failed");
      Object.assign(ctx.rawConfig, patch);
      return "token";
    },
    loadConfig: async () => {}, sortAccounts: () => {}, renderAccounts: () => {},
  });
  const field = (kind, value) => {
    const input = saveNode("INPUT", { "data-account-field": kind });
    input.value = value;
    input.closest = selector => selector === ".account-setting" ? row : selector === ".settings-section" ? section : null;
    return input;
  };
  return { ctx, heading, row, field, name: field("name", "unsaved name"), weight: field("weight", "2.5") };
}

test("a failed name save stays in the heading after successful weight and order saves", async () => {
  const { ctx, heading, row, name, weight } = accountSaveContext("name");
  ctx.saveAccountField(name, row);
  ctx.saveAccountField(weight, row);
  ctx.saveAccountOrder(["a"]);
  await ctx.saveQueue;
  assert.equal(heading.children.length, 1);
  assert.equal(heading.children[0].getAttribute("data-state"), "failed");
  assert.match(heading.textContent, /name save failed/);
  assert.equal(name.getAttribute("aria-invalid"), "true");
  assert.equal(weight.hasAttribute("aria-invalid"), false);
  assert.equal(name.value, "unsaved name");
  assert.equal(name.accountDirty, true);
  assert.equal(name.accountPending, 0);
  assert.equal(weight.accountDirty, false);
  ctx.fail = null;
  ctx.saveAccountField(name, row);
  await ctx.saveQueue;
  assert.equal(name.hasAttribute("aria-invalid"), false);
  assert.equal(heading.children[0].getAttribute("data-state"), "saved");
  assert.doesNotMatch(heading.textContent, /failed/);
});

test("weight and order failures survive a successful name save", async () => {
  for (const fail of ["weight", "order"]) {
    const { ctx, heading, row, name, weight } = accountSaveContext(fail);
    if (fail === "weight") ctx.saveAccountField(weight, row);
    else ctx.saveAccountOrder(["a"]);
    ctx.saveAccountField(name, row);
    await ctx.saveQueue;
    assert.equal(heading.children[0].getAttribute("data-state"), "failed");
    assert.match(heading.textContent, fail === "weight" ? /weight save failed/ : /Order save failed/);
    if (fail === "weight") {
      assert.equal(weight.getAttribute("aria-invalid"), "true");
      assert.equal(weight.value, "2.5");
      assert.equal(weight.accountDirty, true);
    }
  }
});

test("reverting a failed account field to its saved value still retries and clears the failure", async () => {
  const { ctx, heading, row, weight } = accountSaveContext("weight");
  ctx.saveAccountField(weight, row);
  await ctx.saveQueue;
  assert.equal(weight.getAttribute("aria-invalid"), "true");
  ctx.fail = null;
  weight.value = weight.accountSaved;
  ctx.saveAccountField(weight, row);
  await ctx.saveQueue;
  assert.equal(weight.hasAttribute("aria-invalid"), false);
  assert.equal(heading.children[0].getAttribute("data-state"), "saved");
  assert.equal(ctx.rawConfig.account_weights, null);
});

test("multiple failures show the latest reason and count, with every failed control marked", async () => {
  const { ctx, heading, row, name, weight } = accountSaveContext("unauthorized");
  ctx.saveAccountField(name, row);
  await ctx.saveQueue;
  weight.value = "0";
  ctx.saveAccountField(weight, row);
  assert.match(heading.textContent, /weight save failed: weight_invalid \(1 more failed\)/);
  assert.equal(name.getAttribute("aria-invalid"), "true");
  assert.equal(weight.getAttribute("aria-invalid"), "true");
  ctx.editSaveState(heading, name);
  assert.match(heading.textContent, /1 more failed/);
  ctx.fail = null;
  ctx.saveAccountField(name, row);
  await ctx.saveQueue;
  assert.equal(name.hasAttribute("aria-invalid"), false);
  assert.equal(weight.getAttribute("aria-invalid"), "true");
  assert.doesNotMatch(heading.textContent, /more failed/);
  weight.value = "3";
  ctx.saveAccountField(weight, row);
  await ctx.saveQueue;
  assert.equal(weight.hasAttribute("aria-invalid"), false);
  assert.equal(heading.children[0].getAttribute("data-state"), "saved");
});

test("all settings resolve to section headings or their own advanced legends", () => {
  const ctx = stateContext();
  for (const advanced of [false, true]) {
    for (const name of ["bark_url", "ignition.start_hour", "providers.codex.monitor", "remember_chart_filters", "mcp_enabled"]) {
      const heading = saveNode(advanced ? "LEGEND" : "H2");
      const group = { tagName: advanced ? "FIELDSET" : "SECTION", querySelector: selector => {
        assert.equal(selector, advanced ? "legend" : ".card-title"); return heading;
      } };
      const input = saveNode("INPUT", { name });
      input.closest = selector => selector === (advanced ? "fieldset" : ".settings-section") ? group : null;
      assert.equal(ctx.saveHost(input), heading);
      ctx.setSaveState(heading, "failed", "reason", input);
      assert.equal(heading.children.length, 1);
      assert.equal(heading.children[0].attrs.class, "save-state");
      assert.equal(input.children.length, 0);
      assert.equal(input.getAttribute("aria-invalid"), "true");
    }
  }
  const html = fs.readFileSync(path.join(__dirname, "page.html"), "utf8");
  // The sections in their order: 时区, 账号, 服务, 自动点火, 通知渠道,
  // 提醒规则, 高级.
  const form = html.slice(html.indexOf('<form id="settings">'));
  const sections = [...form.matchAll(/<section class="card settings-section">\s*<h2[^>]*><span data-i18n="(\w+)"/g)].map((m) => m[1]);
  assert.deepEqual(sections, ["timezone", "account_settings", "services", "ignition", "notify_channels", "alert_rules", "advanced"]);
  assert.match(html, /<section[^>]+>\s*<h2[^>]+id="account-order-state"><span data-i18n="account_settings">/);
  // The ignition delays sit in the section's collapsed advanced part, so
  // they save to its heading like the hours.
  const ignition = form.slice(form.indexOf('data-i18n="ignition">'), form.indexOf('data-i18n="notify_channels"'));
  assert.match(ignition, /<details class="advanced">\s*<summary data-i18n="ignition_advanced">[^]*name="ignition\.grace_seconds"[^]*name="ignition\.failure_retry_seconds"[^]*name="ignition\.max_transient_failures"[^]*<\/details>/);
  assert.doesNotMatch(ignition, /<fieldset/);
  assert.doesNotMatch(html, /data-save-in/);
});

test("the failure retry field stops at the backend's cap", () => {
  const html = fs.readFileSync(path.join(__dirname, "page.html"), "utf8");
  const config = fs.readFileSync(path.join(__dirname, "..", "config", "config.go"), "utf8");
  const cap = config.match(/const MaxIgnitionWaitSeconds = (\d+)/)[1];
  // post_success_hold_seconds, the other wait under the cap, has no field
  // on the page.
  const input = html.match(/<input name="ignition\.failure_retry_seconds"[^>]*>/);
  assert.ok(input);
  assert.match(input[0], new RegExp('\\smax="' + cap + '"'));
});

test("ordinary settings keep A's failure through B's save and reject stale replies after editing", () => {
  const ctx = stateContext(), heading = saveNode("H2");
  const a = saveNode("INPUT", { name: "a" }), b = saveNode("INPUT", { name: "b" });
  const sayA = ctx.claimState(heading, a);
  sayA("failed", "A failed");
  const sayB = ctx.claimState(heading, b);
  sayB("saved", "B saved");
  assert.match(heading.textContent, /a save failed: A failed/);
  assert.equal(a.getAttribute("aria-invalid"), "true");
  ctx.editSaveState(heading, a);
  assert.equal(sayA("saved", "late reply"), false);
  assert.match(heading.textContent, /A failed/);
  const retry = ctx.claimState(heading, a);
  assert.match(heading.textContent, /A failed/);
  retry("waiting", "saved, waiting");
  assert.equal(a.hasAttribute("aria-invalid"), false);
  retry("saved", "applied");
  assert.equal(heading.textContent, "applied");
});

test("an older confirmation cannot replace a more recent save's progress", () => {
  const ctx = stateContext(), heading = saveNode("H2");
  const a = saveNode("INPUT", { name: "a" }), b = saveNode("INPUT", { name: "b" });
  const sayA = ctx.claimState(heading, a), sayB = ctx.claimState(heading, b);
  sayB("waiting", "B waiting");
  sayA("saved", "A applied");
  assert.equal(heading.textContent, "B waiting");
});

test("account cards put the plan by the identity and keep footer actions out of screenshots", () => {
  const cards = saveNode("DIV");
  const element = (tag, attrs = {}, children = []) => {
    const node = saveNode(tag.toUpperCase(), attrs);
    if (attrs.text) node.textContent = attrs.text;
    children.filter(Boolean).forEach(child => node.appendChild(child));
    return node;
  };
  const ctx = context(["renderAccounts", "agyQuotaHint", "groupLimits", "accountLimited", "watchLimits", "hiddenGroups", "groupHidden"], {
    actions: {},
    accountDrag: null, accountsBehind: false, SENSITIVE: "account-sensitive",
    status: { accounts: [
      { name: "a", provider: "codex", title: "GPT#first", email: "first@example.com", plan: "Pro", groups: [] },
      { name: "b", provider: "codex", title: "GPT#second", email: "second@example.com", groups: [] },
    ] },
    rawConfig: {}, masked: false, renderAccountSettings: () => {}, accountWeight: () => 2,
    fmtWeight: String, parseTime: () => null, $: () => cards,
    clear: node => { node.textContent = ""; }, el: element,
    translate: (key, value) => value === undefined ? key : key + ": " + value,
    maskedNodes: text => [element("span", { class: "account-sensitive", text })],
    snapshotButton: label => element("button", { class: "snapshot no-snapshot", "aria-label": label }),
  });
  ctx.renderAccounts();
  assert.equal(cards.children.length, 2);
  cards.children.forEach((card, i) => {
    const heading = card.children[0], footer = card.children.at(-1);
    assert.equal(heading.children.length, i ? 2 : 3);
    if (!i) {
      assert.equal(heading.children[2].textContent, "Pro");
      assert.equal(heading.children[2].attrs.title, "Pro");
    }
    assert.ok(heading.children.every(node => node.tagName === "SPAN"));
    assert.match(heading.children[0].attrs.class, /type-badge/);
    assert.equal(heading.children[0].children[0].attrs.class, "type-badge-label");
    assert.equal(heading.children[0].children[0].attrs.title, i ? "GPT#second" : "GPT#first");
    assert.match(heading.children[1].attrs.class, /account-email account-sensitive/);
    assert.equal(heading.children[1].attrs.title, i ? "second@example.com" : "first@example.com");
    assert.match(heading.children[0].children.at(-1).attrs.class, /account-weight/);
    const tools = footer.children[0];
    assert.match(tools.attrs.class, /account-tools no-snapshot/);
    assert.equal(tools.children[0].textContent, "refresh");
    assert.equal(tools.children[1].attrs["aria-label"], "snapshot_card");
    tools.children.forEach(button => {
      assert.equal(button.tagName, "BUTTON");
      assert.match(button.attrs.class, /no-snapshot/);
    });
  });
  // Masked cards omit tooltips that would reveal account titles or emails.
  ctx.masked = true;
  ctx.renderAccounts();
  cards.children.forEach((card, i) => {
    const heading = card.children[0];
    assert.equal(heading.children[0].children[0].attrs.title, null);
    assert.equal(heading.children[1].attrs.title, null);
    if (!i) assert.equal(heading.children[2].textContent, "Pro");
  });
  // All card widths keep the email on its own second row with single-line ellipsis.
  const css = fs.readFileSync(path.join(__dirname, "page.css"), "utf8");
  assert.match(css, /\.account-email \{[^}]*grid-row: 2;[^}]*grid-column: 1 \/ -1;[^}]*text-overflow: ellipsis;[^}]*white-space: nowrap;/);
  const narrow = css.match(/@container \(max-width: 292px\) \{([^}]*\{[^}]*\}[^}]*)\}/);
  assert.ok(narrow && !/\.account-(head|email|plan)|\.type-badge/.test(narrow[1]));
  assert.match(source, /copy.querySelectorAll\("\.no-snapshot,/);
});

test("cards leave out hidden groups and groups without windows", () => {
  const cards = saveNode("DIV");
  const element = (tag, attrs = {}, children = []) => {
    const node = saveNode(tag.toUpperCase(), attrs);
    if (attrs.text) node.textContent = attrs.text;
    children.filter(Boolean).forEach(child => node.appendChild(child));
    return node;
  };
  const win = [{ id: "five-hour", kind: "5h" }];
  const retired = { key: "antigravity:1:old", label: "", source_label: "", windows: null };
  const ctx = context(["renderAccounts", "agyQuotaHint", "groupLimits", "accountLimited", "watchLimits", "hiddenGroups", "hiddenList", "groupHidden"], {
    actions: {},
    accountDrag: null, accountsBehind: false, SENSITIVE: "account-sensitive",
    status: { config: { hidden_groups: ["antigravity|Claude / GPT"] }, accounts: [
      { name: "a", provider: "antigravity", title: "Antigravity", groups: [
        { key: "antigravity:1:gemini", label: "Gemini", source_label: "Gemini", windows: win },
        { key: "antigravity:1:cg", label: "Claude / GPT", source_label: "Claude / GPT", windows: win },
        retired,
      ] },
      // Only a hidden group and a retired one: no card.
      { name: "b", provider: "antigravity", title: "Antigravity", groups: [
        { key: "antigravity:2:cg", label: "Claude / GPT", source_label: "Claude / GPT", windows: win },
        retired,
      ] },
      // Only a retired group: the card stays, without groups.
      { name: "c", provider: "antigravity", title: "Antigravity", error: "failed", groups: [retired] },
    ] },
    rawConfig: {}, masked: false, renderAccountSettings: () => {}, accountWeight: () => 1,
    fmtWeight: String, parseTime: () => null, $: () => cards,
    clear: node => { node.textContent = ""; }, el: element,
    translate: (key, value) => value === undefined ? key : key + ": " + value,
    maskedNodes: text => [element("span", { text })], providerTitle: () => "Antigravity",
    quotaRow: () => element("div", { class: "quota-row" }), freshness: () => null,
    snapshotButton: label => element("button", { "aria-label": label }),
  });
  ctx.renderAccounts();
  assert.deepEqual(cards.children.map(card => card.attrs["data-account"]), ["a", "c"]);
  const blocks = card => card.children.filter(node => node.attrs.class === "quota-group");
  // The retired and hidden groups do not count: the one shown has no title.
  assert.deepEqual(blocks(cards.children[0]).map(block => block.children.map(node => node.attrs.class)), [["quota-row"]]);
  assert.equal(blocks(cards.children[1]).length, 0);
  assert.deepEqual(cards.children[1].children.filter(node => node.attrs.class === "error-text").map(node => node.textContent), ["failed"]);
});

test("an account whose usage Magpie withholds says so on its card, keeps its plan and has no refresh button", () => {
  const cards = saveNode("DIV");
  const element = (tag, attrs = {}, children = []) => {
    const node = saveNode(tag.toUpperCase(), attrs);
    if (attrs.text) node.textContent = attrs.text;
    children.filter(Boolean).forEach(child => node.appendChild(child));
    return node;
  };
  const ctx = context(["renderAccounts", "agyQuotaHint", "groupLimits", "accountLimited", "watchLimits", "hiddenGroups", "groupHidden"], {
    actions: {},
    accountDrag: null, accountsBehind: false, SENSITIVE: "account-sensitive",
    status: { accounts: [
      { name: "a", provider: "antigravity", title: "Antigravity", plan: "Pro", usage_withheld: true, groups: [
        { key: "antigravity:agy-cli/1:antigravity:gemini-models", label: "Gemini", source_label: "Gemini", windows: [] },
        { key: "antigravity:agy-cli/1:antigravity:claude-and-gpt-models", label: "Claude / GPT", source_label: "Claude / GPT", windows: [] },
      ] },
      { name: "b", provider: "codex", title: "GPT", groups: [] },
    ] },
    rawConfig: {}, masked: false, renderAccountSettings: () => {}, accountWeight: () => 1,
    fmtWeight: String, parseTime: () => null, $: () => cards,
    clear: node => { node.textContent = ""; }, el: element,
    translate: (key, value) => value === undefined ? key : key + ": " + value,
    maskedNodes: text => [element("span", { text })], providerTitle: () => "Antigravity",
    quotaRow: () => element("div", { class: "quota-row" }), freshness: () => null,
    snapshotButton: label => element("button", { "aria-label": label }),
  });
  ctx.renderAccounts();
  const [withheld, codex] = cards.children;
  const blocks = withheld.children.filter(node => node.attrs.class === "quota-group");
  assert.deepEqual(blocks.map(block => block.children.map(node => node.textContent)), [["usage_withheld", "usage_withheld_note"]]);
  assert.equal(withheld.children.filter(node => node.attrs.class === "error-text").length, 0);
  assert.equal(withheld.children[0].children.at(-1).textContent, "Pro");
  const buttons = card => card.children.at(-1).children.at(-1).children.map(node => node.textContent || node.attrs["aria-label"]);
  assert.deepEqual(buttons(withheld), ["snapshot_card"]);
  assert.deepEqual(buttons(codex), ["refresh", "snapshot_card"]);
});

test("the card note of an account whose usage Magpie withholds has its text in both languages", () => {
  const ctx = vm.createContext({});
  vm.runInContext(pageVar("I18N"), ctx);
  assert.equal(vm.runInContext("I18N.zh.usage_withheld", ctx), "Magpie 不读取 Antigravity 的额度");
  assert.equal(vm.runInContext("I18N.en.usage_withheld", ctx), "Magpie doesn't read Antigravity quota");
  for (const lang of ["zh", "en"]) {
    for (const key of ["usage_withheld_note", "withheld_due", "ignite_confirm_withheld"]) assert.ok(vm.runInContext("I18N." + lang + "." + key, ctx), lang + " " + key);
    // The confirmation of a manual ignition promises no new window.
    const confirm = vm.runInContext("I18N." + lang + ".ignite_confirm_withheld", ctx);
    assert.ok(confirm.includes("{0}"), lang);
    assert.doesNotMatch(confirm, lang === "zh" ? /会开始一个新的/ : /This starts/, lang);
    for (const key of ["refresh_queued", "refreshed_all_queued", "ignite_pending", "confirming", "confirming_note"]) {
      assert.equal(vm.runInContext("I18N." + lang + "." + key, ctx), undefined, lang + " " + key);
    }
  }
});

test("ignition group choices skip empty names from accounts and the config", () => {
  const ctx = context(["groupChoices"], {
    status: { accounts: [{ provider: "antigravity", groups: [
      { source_label: "Gemini" }, { source_label: "" }, { source_label: "Extra" },
    ] }] },
  });
  assert.deepEqual(plain(ctx.groupChoices({ id: "antigravity", groups: ["Gemini", "Claude / GPT"] }, ["", "Old"])),
    ["Gemini", "Claude / GPT", "Extra", "Old"]);
});

function settingsSaveContext(radio = false) {
  const a = saveNode("INPUT", { name: radio ? "recovery_notify.five_hour" : "ignition.start_hour" });
  const b = saveNode("INPUT", { name: radio ? "recovery_notify.five_hour" : "ignition.end_hour" });
  const inputs = [a, b], applied = [], refilled = [];
  inputs.forEach((input, i) => { input.type = "number"; input.value = String(i ? 22 : 7); input.checkValidity = () => true; });
  if (radio) inputs.forEach((input, i) => {
    input.type = "radio"; input.value = i ? "all" : "off"; input.checked = !i;
    input.closest = selector => selector === ".thresholds, .mode-switch" ? { querySelectorAll: () => inputs } : null;
  });
  const ctx = context(["saveField", "captureIntent", "buildPatch", "refillSaved", "noteEdit", "inputTop", "topKey", "setPath", "saveControls", "rereadConfig"], {
    $: () => ({ elements: inputs }), THRESHOLDS: [], saveQueue: Promise.resolve(),
    rawConfig: { ignition: {} }, status: { config: {} },
    saveHost: () => ({}), claimState: () => () => true,
    patchConfig: async patch => { Object.assign(ctx.rawConfig, patch); return "token"; },
    loadConfig: async () => {},
    showApplied: () => new Promise(resolve => applied.push(resolve)),
    fillSettings: keys => refilled.push(plain(keys)), renderIgnitionOff: () => {}, renderIgnitionSlots: () => {},
  });
  const edit = (input, value) => { input.value = value; input.settingsDirty = true; ctx.noteEdit(input); };
  return { ctx, a, b, applied, refilled, edit };
}

test("consecutive saves within one top-level key clear both submitted drafts independently", async () => {
  const { ctx, a, b, applied, refilled, edit } = settingsSaveContext();
  edit(a, "8"); ctx.saveField({ target: a });
  edit(b, "23"); ctx.saveField({ target: b });
  await ctx.saveQueue;
  assert.equal(applied.length, 2);
  applied[0](true); await Promise.resolve();
  assert.equal(a.settingsDirty, false);
  assert.equal(b.settingsDirty, true);
  applied[1](true); await Promise.resolve();
  assert.equal(a.settingsDirty, false);
  assert.equal(b.settingsDirty, false);
  assert.equal(refilled.length, 2);
});

test("confirmation preserves newer drafts and independently failed controls of the same key", async () => {
  const { ctx, a, b, applied, edit } = settingsSaveContext();
  edit(a, "8"); ctx.saveField({ target: a });
  edit(b, "23"); ctx.saveField({ target: b });
  await ctx.saveQueue;
  edit(a, "9");
  applied[0](true); applied[1](true); await Promise.resolve();
  assert.equal(a.settingsDirty, true);
  assert.equal(a.value, "9");
  assert.equal(b.settingsDirty, false);
  b.settingsDirty = true;
  b.setAttribute("aria-invalid", "true");
  edit(a, "10"); ctx.saveField({ target: a });
  await ctx.saveQueue;
  applied[2](true); await Promise.resolve();
  assert.equal(a.settingsDirty, false);
  assert.equal(b.settingsDirty, true);
  assert.equal(b.getAttribute("aria-invalid"), "true");
});

test("a radio selection owns the generations and submitted state of the whole group", async () => {
  const { ctx, a, b, applied } = settingsSaveContext(true);
  a.settingsDirty = true; ctx.noteEdit(a); ctx.saveField({ target: a });
  a.checked = false; b.checked = true;
  b.settingsDirty = true; ctx.noteEdit(b); ctx.saveField({ target: b });
  await ctx.saveQueue;
  applied[0](true); await Promise.resolve();
  assert.equal(a.settingsDirty, true);
  assert.equal(b.settingsDirty, true);
  applied[1](true); await Promise.resolve();
  assert.equal(a.settingsDirty, false);
  assert.equal(b.settingsDirty, false);
  assert.equal(a.checked, false);
  assert.equal(b.checked, true);
});

test("fields skipped by patch construction keep their drafts after confirmation", () => {
  const { ctx, a, b, edit } = settingsSaveContext();
  edit(a, ""); edit(b, "23");
  const intent = ctx.captureIntent(["ignition"]);
  ctx.buildPatch("ignition", intent);
  assert.equal(intent.submitted.includes(a), false);
  ctx.refillSaved(intent);
  assert.equal(a.settingsDirty, true);
  assert.equal(b.settingsDirty, false);
});

test("saving ignition drops end_grace_minutes that an older config.json still holds", () => {
  const { ctx, a, edit } = settingsSaveContext();
  ctx.rawConfig.ignition = { enabled: true, start_hour: 7, end_hour: 22, end_grace_minutes: 30, grace_seconds: 3 };
  edit(a, "8");
  const patch = plain(ctx.buildPatch("ignition", ctx.captureIntent(["ignition"])));
  assert.deepEqual(patch.ignition, { enabled: true, start_hour: 8, end_hour: 22, grace_seconds: 3 });
  // The saved object is left as it is until the patch is confirmed.
  assert.equal(ctx.rawConfig.ignition.end_grace_minutes, 30);
});

test("the ignition note lists the slots of the day", () => {
  const ctx = context(["ignitionSlots"], {});
  assert.deepEqual(plain(ctx.ignitionSlots({ start_hour: 7, end_hour: 22 })), [7, 12, 17, 22]);
  assert.deepEqual(plain(ctx.ignitionSlots({ start_hour: 7, end_hour: 21 })), [7, 12, 17]);
  assert.deepEqual(plain(ctx.ignitionSlots({ start_hour: 20, end_hour: 2 })), [20, 1]);
  assert.deepEqual(plain(ctx.ignitionSlots({ start_hour: 0, end_hour: 0 })), [0, 5, 10, 15, 20]);
  // The table of TestSlotHours in internal/ignite/slots_test.go: the
  // engine's hours (an hour of 24 or more is on the next day).
  for (const [start, end, want] of [
    [7, 22, [7, 12, 17, 22]], [7, 21, [7, 12, 17]], [1, 2, [1]], [22, 7, [22, 27]],
    [7, 7, [7, 12, 17, 22, 27]], [0, 23, [0, 5, 10, 15, 20]], [23, 0, [23]]
  ]) {
    assert.deepEqual(plain(ctx.ignitionSlots({ start_hour: start, end_hour: end })), want.map((h) => h % 24), start + "-" + end);
  }
});

// The ignition times under the hours follow the fields as typed, with the
// slots of the engine (ignitionSlots) and the time zone set, else the
// server's by its offset.
test("the ignition times follow the hours typed, in the time zone in effect", () => {
  const I18N = { zh: { ignition_slots: "点火时刻：{0}（{1}）", server_zone: "服务器时区 {0}" },
    en: { ignition_slots: "Ignition times: {0} ({1})", server_zone: "server time zone {0}" } };
  const form = { "ignition.start_hour": { value: "7" }, "ignition.end_hour": { value: "22" } };
  const node = { textContent: "" };
  const ctx = context(["ignitionSlots", "slotHour", "ignitionSlotsText", "renderIgnitionSlots", "zoneSet", "utcText", "pad"], {
    status: { timezone: "Asia/Singapore", utc_offset_seconds: 28800, config: { ignition: { start_hour: 7, end_hour: 22 } } },
    $: (id) => id === "settings" ? { elements: form } : id === "ignition-slots" ? node : null,
    lang: "zh",
  });
  ctx.translate = (key, ...args) => I18N[ctx.lang][key].replace(/\{(\d)\}/g, (_, i) => args[i]);
  ctx.renderIgnitionSlots();
  assert.equal(node.textContent, "点火时刻：07:00 · 12:00 · 17:00 · 22:00（Asia/Singapore）");
  form["ignition.start_hour"].value = "8";
  ctx.renderIgnitionSlots();
  assert.equal(node.textContent, "点火时刻：08:00 · 13:00 · 18:00（Asia/Singapore）");
  form["ignition.end_hour"].value = "2";
  ctx.renderIgnitionSlots();
  assert.equal(node.textContent, "点火时刻：08:00 · 13:00 · 18:00 · 23:00（Asia/Singapore）");
  // An hour the plugin would keep in 0-23, and an empty or broken field,
  // which takes the hour in effect.
  form["ignition.start_hour"].value = "30";
  form["ignition.end_hour"].value = "";
  ctx.renderIgnitionSlots();
  assert.equal(node.textContent, "点火时刻：23:00 · 04:00 · 09:00 · 14:00 · 19:00（Asia/Singapore）");
  form["ignition.start_hour"].value = "7.5";
  form["ignition.end_hour"].value = "-3";
  ctx.renderIgnitionSlots();
  assert.equal(node.textContent, "点火时刻：07:00 · 12:00 · 17:00 · 22:00（Asia/Singapore）");
  // Without a time zone set: the server's, by its offset as tz_note_unset
  // names it.
  ctx.status = { timezone: "Local", utc_offset_seconds: 0, config: { ignition: { start_hour: 7, end_hour: 22 } } };
  form["ignition.start_hour"].value = "7";
  form["ignition.end_hour"].value = "22";
  ctx.renderIgnitionSlots();
  assert.equal(node.textContent, "点火时刻：07:00 · 12:00 · 17:00 · 22:00（服务器时区 UTC+0）");
  ctx.lang = "en";
  ctx.status.utc_offset_seconds = -5 * 3600;
  ctx.renderIgnitionSlots();
  assert.equal(node.textContent, "Ignition times: 07:00 · 12:00 · 17:00 · 22:00 (server time zone UTC-5)");
  // The preview takes the hours from the same function as the ignition
  // card, the rules of ignite.Schedule.daySlots.
  assert.match(source, /function ignitionSlotsText\(ignition, st\) \{\n    var times = ignitionSlots\(ignition\)/);
  assert.match(source, /e\.target\.name === "ignition\.start_hour" \|\| e\.target\.name === "ignition\.end_hour"\) renderIgnitionSlots\(\);/);
});

test("recreated account inputs inherit drafts and failures and receive later save results", async () => {
  const { ctx, heading, row, field, name } = accountSaveContext("name");
  ctx.saveAccountField(name, row); await ctx.saveQueue;
  const replacement = field("name", "server value");
  ctx.saveEntry(heading, replacement);
  const entry = heading.saveEntries.get("a:name");
  assert.equal(entry.input, replacement);
  assert.equal(entry.controls[0], replacement);
  assert.equal(replacement.value, "unsaved name");
  assert.equal(replacement.getAttribute("aria-invalid"), "true");
  ctx.saveAccountField(replacement, row); await ctx.saveQueue;
  assert.equal(replacement.getAttribute("aria-invalid"), "true");
  ctx.fail = null;
  ctx.saveAccountField(replacement, row); await ctx.saveQueue;
  assert.equal(replacement.hasAttribute("aria-invalid"), false);
  assert.equal(replacement.accountDirty, false);
});

test("pending account saves settle against the current binding after the row is recreated", async () => {
  const { ctx, heading, row, field, name } = accountSaveContext();
  let finish;
  ctx.saveAccountName = () => new Promise(resolve => { finish = resolve; });
  ctx.saveAccountField(name, row);
  await Promise.resolve();
  const replacement = field("name", "server value");
  ctx.saveEntry(heading, replacement);
  assert.equal(replacement.accountPending, 1);
  finish(); await ctx.saveQueue;
  assert.equal(replacement.value, "unsaved name");
  assert.equal(replacement.accountPending, 0);
  assert.equal(replacement.accountDirty, false);
});

test("failed states separate the compact summary, field summary, reason and count", () => {
  const ctx = stateContext(), heading = saveNode("H2");
  ctx.setSaveState(heading, "failed", "first reason", saveNode("INPUT", { name: "first" }));
  ctx.setSaveState(heading, "failed", "second reason", saveNode("INPUT", { name: "long field name" }));
  const parts = Object.fromEntries(heading.children[0].children.map(n => [n.attrs["data-save-part"], n.textContent]));
  assert.equal(parts.compact, "✕ Save failed");
  assert.equal(parts.summary, "✕ long field name save failed");
  assert.equal(parts.reason, ": second reason");
  assert.equal(parts.count, " (1 more failed)");
  const css = fs.readFileSync(path.join(__dirname, "page.css"), "utf8");
  assert.match(css, /@media \(max-width: 640px\)/);
  assert.match(css, /\.save-state\[data-state="failed"\] > \[data-save-part="summary"\], \.save-state > \[data-save-part="reason"\] { display: none; }/);
});

test("saved messages and dynamic failure reasons follow language changes", () => {
  const code = source.slice(source.indexOf("  var I18N ="), source.indexOf("\n  function translate("));
  assert.match(code, /save_field_failed/);
  const globals = vm.createContext({});
  vm.runInContext(code, globals);
  globals.translate = (key, value) => globals.I18N.en[key].replace("{0}", value);
  const ctx = context(["saveText"], globals);
  assert.equal(ctx.saveText(globals.I18N.zh.save_applied), globals.I18N.en.save_applied);
  assert.equal(ctx.saveText(globals.I18N.zh.weight_invalid), globals.I18N.en.weight_invalid);
  assert.equal(ctx.saveText(globals.I18N.zh.mcp_error.replace("{0}", "bind failed")), globals.I18N.en.mcp_error.replace("{0}", "bind failed"));
  assert.equal(ctx.saveText("HTTP 500 upstream error"), "HTTP 500 upstream error");
});

const HOUR = 3600, DAY = 86400, WEEK = 7 * DAY;
const PACE = ["paceSegments", "slidingReset", "unusedBetween", "paceAt", "pooledPace"];
function pace() { return context(PACE, { RESET_DRIFT: 60, SLIDE_TOLERANCE: 120 }); }
// Arrays from the VM context have another prototype.
const plain = (value) => JSON.parse(JSON.stringify(value));

test("an early reset cuts the even pace where the new reset appears", () => {
  const ctx = pace();
  const t0 = 1000 * DAY, x1 = t0 + 5 * DAY, early = t0 + 3 * DAY, x2 = early + WEEK;
  const segs = ctx.paceSegments([[t0 - 3 * DAY, x1], [early, x2]], WEEK, x2, early + DAY);
  assert.equal(segs.length, 2);
  // The old line starts where its window began and stops at the early reset
  // at the share an even pace leaves there, not at 0%.
  assert.deepEqual(plain(segs[0]), [x1 - WEEK, early, x1, false]);
  assert.ok(Math.abs(ctx.paceAt(segs, WEEK, early - 1) - 100 * 2 / 7) < 0.01);
  // From the early reset on, the new window runs from 100% over a full week.
  assert.ok(Math.abs(ctx.paceAt(segs, WEEK, early) - 100) < 1e-9);
  assert.ok(Math.abs(ctx.paceAt(segs, WEEK, early + DAY) - 100 * 6 / 7) < 1e-9);
  assert.equal(ctx.paceAt(segs, WEEK, x2 + 1), null);
});

test("reset times that drift by seconds keep one continuous line", () => {
  const ctx = pace();
  const x = 2000 * DAY, t0 = x - 4 * HOUR, t1 = x - 3 * HOUR;
  const segs = ctx.paceSegments([[t0, x], [t1, x + 2]], 5 * HOUR, x + 30, t1 + 600);
  // The status reset within RESET_DRIFT of the history adds no segment.
  assert.equal(segs.length, 2);
  const before = ctx.paceAt(segs, 5 * HOUR, t1 - 1e-6), after = ctx.paceAt(segs, 5 * HOUR, t1);
  assert.ok(Math.abs(before - after) < 0.05, before + " " + after);
  assert.ok(Math.abs(after - 60) < 0.05);
});

test("the even pace is 100% while the reset is unknown, and a new status reset applies from now", () => {
  const ctx = pace();
  const L = 5 * HOUR, x = 3000 * DAY, now = x + 2 * HOUR;
  const segs = ctx.paceSegments([[x - 4 * HOUR, x], [x - HOUR, 0]], L, x + 4 * HOUR, now);
  assert.ok(Math.abs(ctx.paceAt(segs, L, x - 2 * HOUR) - 40) < 1e-9);
  assert.equal(ctx.paceAt(segs, L, x - 30 * 60), 100);
  // From the moment the reset is unknown, not only after it.
  assert.equal(ctx.paceAt(segs, L, x - HOUR), 100);
  assert.ok(Math.abs(ctx.paceAt(segs, L, x - HOUR - 1) - 100 * (HOUR + 1) / L) < 1e-9);
  assert.equal(ctx.paceAt(segs, L, now - 60), 100);
  assert.ok(Math.abs(ctx.paceAt(segs, L, now) - 40) < 1e-9);
  assert.ok(Math.abs(ctx.paceAt(segs, L, x + 3 * HOUR) - 20) < 1e-9);
  assert.deepEqual(plain(ctx.paceSegments(undefined, L, null, now)), []);
  assert.deepEqual(plain(ctx.paceSegments([[now - HOUR, now + HOUR]], 0, null, now)), []);
});

test("a window the status reports without a reset and the history has no resets for is at 100% from now on", () => {
  const ctx = pace();
  const L = 5 * HOUR, now = 3500 * DAY;
  for (const resets of [[], undefined]) {
    const segs = ctx.paceSegments(resets, L, 0, now);
    assert.deepEqual(plain(segs), [[now, null, 0, false]]);
    assert.equal(segs[0][1], Infinity);
    assert.equal(ctx.paceAt(segs, L, now - 1), null);
    assert.equal(ctx.paceAt(segs, L, now), 100);
    assert.equal(ctx.paceAt(segs, L, now + HOUR), 100);
  }
  // Without the window in the status there is still none.
  assert.deepEqual(plain(ctx.paceSegments([], L, null, now)), []);
  // A total with such an account counts it at 100% from now on.
  const a = { weight: 1, segments: ctx.paceSegments([], L, 0, now) };
  const b = { weight: 1, segments: ctx.paceSegments([[now - HOUR, now + 4 * HOUR]], L, now + 4 * HOUR, now) };
  assert.equal(ctx.pooledPace([a, b], L, now - 60), null);
  assert.ok(Math.abs(ctx.pooledPace([a, b], L, now) - (100 + 80) / 2) < 1e-9);
});

test("a total has an even pace only while every account has one", () => {
  const ctx = pace();
  const L = WEEK, now = 4000 * DAY;
  const a = { weight: 1, segments: ctx.paceSegments([[now - 2 * DAY, now + 5 * DAY]], L, null, now) };
  const b = { weight: 3, segments: ctx.paceSegments([[now - DAY, now + 6 * DAY]], L, null, now) };
  assert.ok(Math.abs(ctx.pooledPace([a, b], L, now) - (100 * 5 / 7 + 3 * 100 * 6 / 7) / 4) < 1e-9);
  // Before b's line starts, the total is left empty rather than a's alone.
  assert.equal(ctx.pooledPace([a, b], L, now - 1.5 * DAY), null);
  assert.equal(ctx.pooledPace([], L, now), null);
});

test("normal saves use the backend URL defaults and generate a key when enabling MCP", () => {
  let inputs = [];
  const ctx = context(["topKey", "setPath", "buildPatch", "mcpKey"], {
    rawConfig: {}, status: { config: {} },
    $: () => ({ elements: inputs }),
    newMcpKey: () => "llmcp_generated",
  });
  function patch(name, value, type) {
    inputs = [{ name, value, type: type || "text", checked: value, getAttribute: () => null }];
    return JSON.parse(JSON.stringify(ctx.buildPatch(name)));
  }
  assert.deepEqual(patch("public_listen", ""), { public_listen: "127.0.0.1:8318" });
  assert.deepEqual(patch("bark_url", "https://api.day.app/test/"), { bark_url: "https://api.day.app/test" });
  ctx.rawConfig.mcp_key = "  ";
  assert.deepEqual(patch("mcp_enabled", true, "checkbox"), { mcp_enabled: true, mcp_key: "llmcp_generated" });
});

test("reset reminder hours accept commas and spaces and save sorted without duplicates", () => {
  const ctx = context(["parseHours", "parseValue", "formatValue"], {
    REMINDER_HOURS: { five_hour: { min: 0.5, max: 4.5, invalid: "hours_invalid_5h" }, seven_day: { min: 1, max: 167, invalid: "hours_invalid_7d" } },
    REMINDER_HOURS_MAX: 3,
    translate: (key) => key,
  });
  const parse = (text, name) => plain(ctx.parseValue("hours", text, "reset_reminder_hours." + name));
  const fails = (text, name, key) => assert.throws(() => ctx.parseValue("hours", text, "reset_reminder_hours." + name), { message: key });
  assert.deepEqual(parse("10, 24", "seven_day"), [24, 10]);
  assert.deepEqual(parse(" 1，0.5 2 ", "five_hour"), [2, 1, 0.5]);
  assert.deepEqual(parse("24,24, 24.0", "seven_day"), [24]);
  assert.deepEqual(parse("4.5,.5", "five_hour"), [4.5, 0.5]);
  fails("", "five_hour", "hours_empty");
  fails(" , ，", "seven_day", "hours_empty");
  fails("5", "five_hour", "hours_invalid_5h");
  fails("0.4", "five_hour", "hours_invalid_5h");
  fails("168", "seven_day", "hours_invalid_7d");
  fails("1h", "seven_day", "hours_invalid_7d");
  fails("-2", "seven_day", "hours_invalid_7d");
  fails("1e2", "seven_day", "hours_invalid_7d");
  fails("1, 2, 3, 4", "seven_day", "hours_too_many");
  assert.equal(ctx.formatValue("hours", [24, 10]), "24, 10");
  assert.equal(ctx.formatValue("hours", undefined), "");
});

test("reset reminder hours save both windows, keeping the effective value of one that does not parse", () => {
  let inputs = [];
  const ctx = context(["topKey", "setPath", "getPath", "buildPatch", "parseHours", "parseValue"], {
    rawConfig: {}, status: { config: { reset_reminder_hours: { five_hour: [1], seven_day: [24] } } },
    $: () => ({ elements: inputs }),
    REMINDER_HOURS: { five_hour: { min: 0.5, max: 4.5, invalid: "hours_invalid_5h" }, seven_day: { min: 1, max: 167, invalid: "hours_invalid_7d" } },
    REMINDER_HOURS_MAX: 3,
    translate: (key) => key,
  });
  const field = (name, value) => ({ name: "reset_reminder_hours." + name, value, type: "text", getAttribute: (a) => a === "data-format" ? "hours" : null });
  inputs = [field("five_hour", "1"), field("seven_day", "10 24")];
  assert.deepEqual(plain(ctx.buildPatch("reset_reminder_hours")), { reset_reminder_hours: { five_hour: [1], seven_day: [24, 10] } });
  inputs = [field("five_hour", "x"), field("seven_day", "48")];
  assert.deepEqual(plain(ctx.buildPatch("reset_reminder_hours")), { reset_reminder_hours: { five_hour: [1], seven_day: [48] } });
  ctx.rawConfig.reset_reminder_hours = { five_hour: [2], seven_day: [24] };
  assert.deepEqual(plain(ctx.buildPatch("reset_reminder_hours")), { reset_reminder_hours: { five_hour: [2], seven_day: [48] } });
});

test("threshold validation accepts equal levels and rejects reversed levels", () => {
  const elements = {};
  const ctx = context(["thresholdsInOrder"], {
    THRESHOLDS: ["notice_threshold", "low_threshold", "critical_threshold"],
    $: () => ({ elements }),
  });
  function valid(values) {
    ctx.THRESHOLDS.forEach((name, i) => { elements[name] = { value: String(values[i]) }; });
    return ctx.thresholdsInOrder();
  }
  assert.equal(valid([20, 20, 10]), true);
  assert.equal(valid([0, 0, 0]), true);
  assert.equal(valid([10, 20, 10]), false);
});

test("five color levels use raw percentages before display rounding", () => {
  const ctx = context(["quotaThresholds", "quotaLevel"], { LEVEL_EPSILON: 1e-6, status: { config: { notice_threshold: 50, low_threshold: 20 } } });
  assert.equal(ctx.quotaLevel(100), "full");
  assert.equal(ctx.quotaLevel(99.6), "high");
  assert.equal(ctx.quotaLevel(50), "medium");
  assert.equal(ctx.quotaLevel(20), "low");
  assert.equal(ctx.quotaLevel(0), "empty");
});

test("window translations have no duplicate definitions", () => {
  assert.equal((source.match(/window_5h:/g) || []).length, 2);
  assert.equal((source.match(/window_7d:/g) || []).length, 2);
  assert.match(source, /window_5h: "5-hour window"/);
});

test("a queued save keeps the value the user chose, whatever the field shows later", () => {
  const input = { name: "mcp_enabled", value: "on", type: "checkbox", checked: false, getAttribute: () => null };
  const ctx = context(["topKey", "setPath", "buildPatch", "mcpKey"], {
    rawConfig: { mcp_key: "llmcp_x" }, status: { config: {} },
    $: () => ({ elements: [input] }),
    newMcpKey: () => "llmcp_generated",
  });
  // The user turned MCP off; a late confirmation of an earlier save then
  // refilled the switch as on.
  const intent = { inputs: [input], states: [{ value: "on", checked: false }] };
  input.checked = true;
  assert.deepEqual(plain(ctx.buildPatch("mcp_enabled", intent)), { mcp_enabled: false });
  assert.deepEqual(plain(ctx.buildPatch("mcp_enabled")), { mcp_enabled: true });
});

test("the confirmation deadline ends a wait even when no status arrives", async () => {
  const ctx = context(["tokenApplied", "whenApplied", "checkApplied"], {
    APPLY_TIMEOUT: 40, setTimeout, clearTimeout, Promise,
    savedTokens: ["a1", "b2"], applyWaits: [], status: { config_applied_token: "old" },
    // The status requests hang: nothing calls checkApplied.
    pollApplied: () => {},
  });
  const started = Date.now();
  assert.equal(await ctx.whenApplied("a1"), false);
  assert.ok(Date.now() - started < 1000);
  assert.equal(ctx.applyWaits.length, 0);
  // The token reported after the deadline settles nothing.
  ctx.status.config_applied_token = "a1";
  ctx.checkApplied();
  assert.equal(ctx.applyWaits.length, 0);

  ctx.status.config_applied_token = "old";
  const pending = ctx.whenApplied("b2");
  assert.equal(ctx.applyWaits.length, 1);
  ctx.status.config_applied_token = "b2";
  ctx.checkApplied();
  assert.equal(await pending, true);
  assert.equal(ctx.applyWaits.length, 0);
  assert.equal(await ctx.whenApplied("a1"), true);
});

test("a current window whose reset became unknown is at 100% from now on", () => {
  const ctx = pace();
  const L = WEEK, now = 5000 * DAY, x = now + 3 * DAY;
  const history = [[now - 2 * DAY, x]];
  // Reset unknown in the status: the line stops now, and the pace is 100%
  // from now on, including the future.
  let segs = ctx.paceSegments(history, L, 0, now);
  assert.ok(Math.abs(ctx.paceAt(segs, L, now - 1) - 100 * (3 * DAY + 1) / L) < 1e-9);
  assert.equal(ctx.paceAt(segs, L, now), 100);
  assert.equal(ctx.paceAt(segs, L, now + HOUR), 100);
  assert.equal(ctx.paceAt(segs, L, x + DAY), 100);
  // Without the window in the status, the history holds.
  segs = ctx.paceSegments(history, L, null, now);
  assert.ok(Math.abs(ctx.paceAt(segs, L, now + HOUR) - 100 * (3 * DAY - HOUR) / L) < 1e-9);
  segs = ctx.paceSegments(history, L, undefined, now);
  assert.ok(ctx.paceAt(segs, L, now + HOUR) < 100);
  // Already unknown in the history: nothing more to add, 100% to the end.
  segs = ctx.paceSegments([[now - DAY, 0]], L, 0, now);
  assert.deepEqual(plain(segs), [[now - DAY, null, 0, false]]);
  assert.equal(segs[0][1], Infinity);
  assert.equal(ctx.paceAt(segs, L, now + 10 * DAY), 100);
  // Neither resets nor the window in the status: no even pace.
  assert.deepEqual(plain(ctx.paceSegments([], L, null, now)), []);
  // A total goes on with the idle account at 100%.
  const a = { weight: 1, segments: ctx.paceSegments(history, L, 0, now) };
  const b = { weight: 1, segments: ctx.paceSegments([[now - DAY, now + 6 * DAY]], L, now + 6 * DAY, now) };
  assert.ok(Math.abs(ctx.pooledPace([a, b], L, now - 1) - (100 * (3 * DAY + 1) / L + 100 * (6 * DAY + 1) / L) / 2) < 1e-9);
  assert.ok(Math.abs(ctx.pooledPace([a, b], L, now) - (100 + 100 * 6 / 7) / 2) < 1e-9);
  assert.ok(Math.abs(ctx.pooledPace([a, b], L, now + HOUR) - (100 + 100 * (6 * DAY - HOUR) / L) / 2) < 1e-9);
});

// Times in minutes from the start of a day, for the resets of idle
// accounts below.
const at = (minutes) => 7000 * DAY + minutes * 60;

test("a rolling placeholder is a flat 100% without a sawtooth, and an ignited window falls as usual", () => {
  const ctx = pace();
  const L = 5 * HOUR;
  // Idle from 03:00: every 5 minutes the reset is the reading time plus 5
  // hours, a few seconds early. At 07:00 a request starts the window, due
  // at 12:00, and the reading after its reset shows a placeholder again.
  const resets = [[at(-60), at(180)]];
  for (let m = 180; m < 420; m += 5) resets.push([at(m) + 4, at(m + 300)]);
  resets.push([at(420) + 4, at(720)], [at(720) + 4, at(1020)]);
  const points = [[at(-30), 40], [at(170), 12]];
  for (let m = 180; m < 420; m += 5) points.push([at(m) + 4, 100]);
  points.push([at(420) + 4, 99], [at(425), 98], [at(720) + 4, 100]);
  const now = at(730);
  const segs = ctx.paceSegments(resets, L, at(1020), now, points);
  // One flat segment per placeholder, each meeting the next at 100%.
  const flat = segs.filter((s) => s[2] === 0);
  assert.equal(flat.length, 48);
  assert.ok(flat.every((s, i) => i === 0 || flat[i - 1][1] === s[0]));
  for (let m = 180; m < 420; m += 5) {
    assert.equal(ctx.paceAt(segs, L, at(m) + 4), 100);
    assert.equal(ctx.paceAt(segs, L, at(m) + 3 * 60), 100);
  }
  // Before 03:00 the window ran down to its reset.
  assert.ok(Math.abs(ctx.paceAt(segs, L, at(120)) - 20) < 1e-9);
  // The ignited window starts at 100% where the placeholders end and falls
  // to its reset, though the next entry moves the reset by the time passed.
  assert.ok(Math.abs(ctx.paceAt(segs, L, at(420) + 4) - 100 * (300 * 60 - 4) / L) < 1e-9);
  assert.ok(Math.abs(ctx.paceAt(segs, L, at(570)) - 50) < 1e-9);
  assert.ok(ctx.paceAt(segs, L, at(719)) < 1);
  // Even if the samples stayed at 100%, as after an ignition that used
  // less than a point: it ran to its reset.
  const full = points.map((p) => [p[0], Math.max(p[1], p[0] >= at(420) ? 100 : 0)]);
  assert.ok(ctx.paceAt(ctx.paceSegments(resets, L, at(1020), now, full), L, at(719)) < 1);
  // A flat segment extends nothing. The line of the first entry, read at
  // 02:00 in a window due at 06:00, has no rise of the samples since
  // 01:00 and extends back to 100% then.
  const ext = extension();
  assert.deepEqual(plain(ext.paceExtensions(ext.paceSegments(resets, L, at(1020), now, points), points, L)), [[at(-120), at(-60), at(180)]]);
});

test("a moving reset is no placeholder when quota was used or the move does not match the time", () => {
  const ctx = pace();
  const L = 5 * HOUR, resets = [[at(0), at(300)], [at(5), at(305)], [at(10), at(310)]];
  const idle = [[at(0), 100], [at(5), 100], [at(10), 100]];
  assert.equal(ctx.paceAt(ctx.paceSegments(resets, L, null, at(10), idle), L, at(3)), 100);
  // A sample below 100% between two readings: the window was running.
  const used = [[at(0), 100], [at(3), 97], [at(5), 96], [at(10), 95]];
  let segs = ctx.paceSegments(resets, L, null, at(10), used);
  assert.ok(Math.abs(ctx.paceAt(segs, L, at(3)) - 100 * 297 / 300) < 1e-9);
  // The reset more than 120 s off one window length after the reading.
  segs = ctx.paceSegments([[at(0), at(290)], [at(5), at(295)]], L, null, at(5), idle);
  assert.ok(ctx.paceAt(segs, L, at(3)) < 100);
  // The reset moving by more than the time passed: a new cycle.
  segs = ctx.paceSegments([[at(0), at(300)], [at(5), at(400)]], L, null, at(5), idle);
  assert.ok(ctx.paceAt(segs, L, at(3)) < 100);
  // A reset that moves within RESET_DRIFT is the same window.
  segs = ctx.paceSegments([[at(0), at(300)], [at(5), at(300) + 30]], L, null, at(5), idle);
  assert.ok(ctx.paceAt(segs, L, at(3)) < 100);
  // The last placeholder has no next reading to tell and falls as usual.
  segs = ctx.paceSegments(resets, L, null, at(10), idle);
  assert.ok(Math.abs(ctx.paceAt(segs, L, at(12)) - 100 * 298 / 300) < 1e-9);
});

test("a total of an idle and a running account stays continuous", () => {
  const ctx = pace();
  const L = 5 * HOUR;
  // Two Claude accounts overnight: the reset is unknown while idle, from
  // the reset of the last window until the next request.
  const second = [[at(902), at(1079)], [at(1080), 0], [at(1081), at(1380)], [at(1380), 0], [at(1440 + 168), at(1440 + 460)]];
  const first = [[at(1320), 0], [at(1321), at(1440 + 180)], [at(1440 + 180), 0]];
  const now = at(1440 + 200);
  const a = { weight: 1, segments: ctx.paceSegments(second, L, at(1440 + 460), now) };
  const b = { weight: 1, segments: ctx.paceSegments(first, L, 0, now) };
  const total = (t) => ctx.pooledPace([a, b], L, t);
  // 23:00 to 02:48: the second account idle at 100%, the first falling to
  // its 03:00 reset.
  for (let m = 1380; m <= 1440 + 168; m += 7) assert.notEqual(total(at(m)), null, String(m));
  assert.ok(Math.abs(total(at(1380)) - (100 + 100 * 240 / 300) / 2) < 1e-9);
  // At 02:48 the second account's window starts near 100%.
  const before = total(at(1440 + 168) - 1), after = total(at(1440 + 168));
  assert.ok(Math.abs(before - after) < 3, before + " " + after);
  // Until 03:00, the first account's reset, the total keeps falling, then
  // jumps back.
  assert.ok(total(at(1440 + 180) - 1) < 50);
  assert.ok(total(at(1440 + 180)) > 95);
  assert.ok(total(now) > 90);
});

// ---- 第三方重置与账号实测 ----

const resetObservations = ["resetFits", "attachObservations", "groupHidden", "hiddenGroups", "loadObservations"];

function resetContext() {
  const ctx = context([...resetObservations, "resetRows", "resetOrder", "resetTime", "resetStamp", "parseTime", "offsetSeconds", "zoneSet", "shifted", "fmtDateTime", "fmtCountdown", "translate", "nextResetPage", "loadResetPage"], {
    lang: "zh", status: { timezone: "Asia/Shanghai" }, pad: n => String(n).padStart(2, "0"), updateResets() {},
    masked: false, accountAlias: i => "#" + (i + 1), observations: { items: [] }, historyGen: 0,
  });
  vm.runInContext(pageVar("I18N"), ctx);
  return ctx;
}

test("重置排期按时间置顶，窗口结束后仍等站点确认，历史按时间倒序", () => {
  const ctx = resetContext();
  const start = "2026-12-31T08:00:00Z", end = "2027-01-01T08:00:00Z";
  const feed = { source: "codex", pages: [{ items: [
    { id: "old", state: "completed", start: "2025-12-31T08:00:00Z" },
    { id: "new", state: "completed", announced: "2026-12-29T08:00:00Z" },
    { id: "later", state: "pending", start: end, end, deadline: true },
    { id: "soon", state: "pending", start, end },
  ] }] };
  const now = Date.parse(start) - 3600000;
  const rows = ctx.resetRows(feed, now).sort(ctx.resetOrder);
  assert.deepEqual(plain(rows.map(r => r.item.id)), ["soon", "later", "new", "old"]);
  assert.deepEqual(plain(ctx.resetTime(rows[0], now)), { label: "预计 12/31 16:00 ～ 2027/01/01 16:00", note: "距窗口开始 1h 00m" });
  assert.equal(ctx.resetTime(rows[0], Date.parse(end) - 1).note, "距窗口结束 <1m");
  assert.equal(ctx.resetTime(rows[1], now).label, "2027/01/01 16:00 前");
  assert.equal(ctx.resetTime(rows[2], now).label, "—", "只有公告时不能用发布时间填入重置时间");
  assert.equal(ctx.resetTime(rows[3], now).label, "2025/12/31 16:00");
  assert.deepEqual(plain(ctx.resetRows(feed, Date.parse(end)).map(r => r.state)), ["completed", "completed", "elapsed", "elapsed"]);
  ctx.lang = "en";
  ctx.status.timezone = "UTC";
  assert.equal(ctx.resetTime(rows[1], now).label, "By 2027/01/01 08:00");
});

test("重置跨页按站内信号和排期去重，不合并不同模型的排期，也不占历史条数", () => {
  const ctx = resetContext();
  const first = { id: "a", state: "pending", schedule: "gemini", preview: "2026-12-30T08:00:00Z" };
  const feed = { source: "agy", due: 2000, pages: [
    { items: [first, { ...first, id: "b", preview: "2026-12-31T08:00:00Z" }, { id: "x", state: "completed" }] },
    { items: [{ id: "x", state: "completed", version: 2 }, { ...first, id: "c", schedule: "other" }], more: true }
  ] };
  const rows = ctx.resetRows(feed, 1000);
  assert.deepEqual(plain(rows.map(r => r.item.id)), ["b", "x", "c"]);
  assert.equal(rows[1].item.version, 2);
  assert.equal(ctx.nextResetPage(feed, rows, 1, 1000), 0);
  assert.equal(ctx.nextResetPage(feed, rows, 5, 1000), 3);
  feed.pages[1].more = false;
  assert.equal(ctx.nextResetPage(feed, rows, 5, 1000), 0);
  assert.equal(ctx.nextResetPage(feed, rows, 5, 2000), 1);
});

test("更新重置首屏时保留未变化的历史，首屏变化后重新分页，读取失败保留原有记录", async () => {
  const ctx = resetContext();
  const feed = { source: "codex", pages: [] };
  let first = "a";
  ctx.api = async (_, path) => ({ items: [{ id: path.endsWith("1") ? first : "b" }], more: true, fresh_for: 20 });
  ctx.API = "api";
  await ctx.loadResetPage(feed, 1);
  assert.ok(feed.due > Date.now() && feed.due <= Date.now() + 20000);
  await ctx.loadResetPage(feed, 2);
  await ctx.loadResetPage(feed, 1);
  assert.equal(feed.pages.length, 2);
  first = "c";
  await ctx.loadResetPage(feed, 1);
  assert.equal(feed.pages.length, 1);
  ctx.api = async () => { throw new Error("timeout"); };
  await ctx.loadResetPage(feed, 1);
  assert.equal(feed.failed, true);
  assert.equal(feed.loading, false);
  assert.equal(feed.pages[0].items[0].id, "c");
  assert.deepEqual(plain(feed.previous.map(p => p.items[0].id)), ["a", "b"]);
});

function resetView(feed) {
  const nodes = {};
  const ctx = context([...resetObservations, "updateResets", "resetRows", "resetOrder", "resetMessage", "nextResetPage", "parseTime"], {
    contentReady: true, magpie: { visible: true }, document: {}, keyAsked: () => false, historyGen: 0,
    observations: { items: [], due: Infinity, generation: 0 },
    resetFeeds: [feed], resetLimit: 15, resetFilter: "all", resetDrawn: "", lang: "zh", status: {}, masked: false,
    zoneKey: () => "UTC", shifted: d => d, translate: key => key, el: (tag, attrs, children) => ({ tag, attrs, children }),
    $: id => nodes[id] ||= { appendChild(v) { this.nodes.push(v); }, setAttribute(k, v) { this[k] = v; }, querySelectorAll: () => [] },
    clear: el => { el.nodes = []; }, appendReset: (body, row) => body.appendChild(row.item.id),
  });
  return { ctx, nodes };
}

test("重读已展开的重置历史时不逐页收缩，再次轮询保留重试按钮", () => {
  const pages = ids => ids.map((id, i) => ({ items: [{ id, state: "completed" }], more: i === 0 }));
  const feed = { source: "agy", site: "Agy Reset", pages: pages(["c"]), previous: pages(["a", "b"]), due: Infinity, loading: true };
  const { ctx, nodes } = resetView(feed);
  ctx.updateResets();
  assert.deepEqual(nodes["reset-rows"].nodes, ["a", "b"]);
  assert.equal(nodes["reset-more"].hidden, false);
  assert.equal(nodes["reset-more"]["aria-disabled"], "true");
  Object.assign(feed, { loading: false, failed: true, retry: Infinity });
  ctx.updateResets();
  const error = nodes["reset-message"].nodes[0];
  assert.equal(error.children[1].tag, "button");
  ctx.updateResets();
  assert.equal(nodes["reset-message"].nodes[0], error);
  ctx.resetMessage([feed], true, false);
  assert.equal(nodes["reset-message"].nodes[0], error, "另一站点加载时保留重试按钮");
  assert.equal(error.hidden, false);
  assert.deepEqual(nodes["reset-rows"].nodes, ["a", "b"]);
  Object.assign(feed, { failed: false, pages: pages(["c", "d"]) });
  ctx.updateResets();
  assert.deepEqual(nodes["reset-rows"].nodes, ["c", "d"]);
  assert.equal(feed.previous, null);
  assert.equal(error.hidden, true);
});

test("站点首屏未读到或翻页失败时暂不判定为仅有实测", () => {
  const feed = { source: "codex", pages: [], loading: true };
  const { ctx, nodes } = resetView(feed);
  ctx.status.accounts = [{ provider: "codex", groups: [{ key: "g" }] }];
  ctx.observations.items = [{ group: "g", kind: "7d", at: 1000 }];
  ctx.appendReset = (body, row) => body.appendChild(row.comparing);
  ctx.updateResets();
  assert.deepEqual(nodes["reset-rows"].nodes, [true]);
  Object.assign(feed, { pages: [{ items: [], more: true }], due: Infinity, loading: false, failed: true, retry: Infinity });
  ctx.updateResets();
  assert.deepEqual(nodes["reset-rows"].nodes, [true]);
  feed.failed = feed.pages[0].more = false;
  ctx.updateResets();
  assert.deepEqual(nodes["reset-rows"].nodes, [false]);
});

test("额度组变化立即重读实测，请求未完成时忽略旧响应再补读", async () => {
  const { ctx } = resetView({ source: "codex", pages: [{ items: [] }], due: Infinity });
  const pending = [];
  ctx.API = "api";
  ctx.api = () => new Promise(resolve => pending.push(resolve));
  ctx.updateResets();
  assert.equal(pending.length, 0);
  ctx.historyGen++;
  ctx.updateResets();
  assert.equal(pending.length, 1);
  ctx.historyGen++;
  ctx.updateResets();
  assert.equal(pending.length, 1);
  pending[0]([{ group: "old" }]);
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(ctx.observations.items.length, 0);
  assert.equal(pending.length, 2);
  pending[1]([{ group: "new" }]);
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(ctx.observations.items[0].group, "new");
  assert.equal(ctx.observations.loading, false);
});

test("多账号按首次实测对照公告，未公布的提前重置单列，打码后不显示邮箱", () => {
  const ctx = resetContext();
  ctx.status.accounts = ["a", "b"].map(key => ({ provider: "codex", email: key + "@example.org", groups: [{ key, source_label: "GPT" }] }));
  const at = Date.parse("2026-12-29T07:35:00+08:00") / 1000;
  const items = [
    { group: "a", kind: "7d", at }, { group: "b", kind: "7d", at: at + 300 },
    { group: "a", kind: "7d", at: at + 17 * 3600 }, { group: "b", kind: "5h", at: at + 17 * 3600 + 60 },
    { group: "deleted", kind: "7d", at: at + 86400 },
  ];
  const feed = { source: "codex", product: "Codex", pages: [{ items: [
    { id: "public", state: "completed", start: "2026-12-29T07:48:00+08:00", plans: ["all"] },
  ] }] };
  function rows() { return ctx.attachObservations(feed, ctx.resetRows(feed, Date.now()), items).sort(ctx.resetOrder); }
  const [local, matched] = rows();
  assert.equal(local.state, "local");
  assert.equal(local.readings.length, 2);
  assert.equal(local.at, (at + 17 * 3600) * 1000);
  assert.equal(matched.readings[0].at, at * 1000);
  assert.equal(matched.at, (at + 13 * 60) * 1000);
  assert.equal(matched.readings[1].name, "b@example.org");
  ctx.masked = true;
  assert.equal(rows()[0].readings[1].name, "#2");
  assert.doesNotMatch(JSON.stringify(rows()), /@example/);
  ctx.status.config = { hidden_groups: ["codex|GPT"] };
  assert.equal(rows().length, 1);
  assert.equal(rows()[0].readings.length, 0);
});

test("不跨服务、套餐、模型、窗口合并实测，也不匹配重置卡和未完成排期", () => {
  const ctx = resetContext(), gemini = { key: "g", source_label: "Gemini" };
  const account = { provider: "antigravity", plan: "Pro", groups: [gemini] };
  ctx.status.accounts = [account];
  const item = { state: "completed", announced: "2026-12-28T21:11:06Z", models: ["gemini"], plans: ["pro"], windows: ["weekly"] };
  assert.equal(ctx.resetFits(item, account, gemini, "7d"), true);
  assert.equal(ctx.resetFits(item, account, gemini, "5h"), false);
  for (const patch of [{ state: "pending" }, { state: "elapsed" }, { banked: true }, { models: ["claude"] }, { plans: ["plus"] }]) {
    assert.equal(ctx.resetFits({ ...item, ...patch }, account, gemini, "7d"), false);
  }
  const items = [{ group: "g", kind: "7d", at: 1000 }];
  assert.equal(ctx.attachObservations({ source: "codex" }, [], items).length, 0);
  assert.equal(ctx.attachObservations({ source: "agy" }, [], items).length, 1);
  account.usage_withheld = true;
  assert.equal(ctx.attachObservations({ source: "agy" }, [], items).length, 0);
});

test("第三方模型匹配 Claude / GPT，Team 匹配 Business 套餐", () => {
  const ctx = resetContext();
  const item = { state: "completed", announced: "2026-12-28T21:11:06Z", models: ["third_party"] };
  for (const name of ["Gemini", "Claude / GPT"]) {
    assert.equal(ctx.resetFits(item, { provider: "antigravity" }, { source_label: name }, "7d"), name !== "Gemini");
  }
  for (const plan of ["Business", "Business Premium", "Enterprise"]) {
    const team = { ...item, models: [], plans: ["team"] };
    assert.equal(ctx.resetFits(team, { provider: "codex", plan }, {}, "7d"), plan !== "Enterprise");
  }
});

test("实测加载独立于站点，重试失败保留上次数据", async () => {
  const ctx = resetContext();
  ctx.API = "api";
  ctx.api = async () => [{ group: "g", kind: "7d", at: 1 }];
  await ctx.loadObservations();
  ctx.api = async () => { throw new Error("offline"); };
  await ctx.loadObservations();
  assert.equal(ctx.observations.items.length, 1);
  assert.equal(ctx.observations.failed, true);
  assert.equal(ctx.observations.loading, false);
});

test("提前重置标记对齐原始采样，回升不足五个百分点但确定换窗时也断开", () => {
  const ctx = context(["estimateLine", "resetTimes", "isReset"], { RESET_JUMP: 5 });
  for (const percent of [82, 99]) {
    const line = ctx.estimateLine([[1, percent], [300, 100], [600, 100]], [[1, 540000], [300, 605100]], 3150, 900, 0, 900, [300]);
    assert.deepEqual(plain(line.filter(ctx.isReset).map(p => p[0])), [300]);
  }
});

// ---- Events ----

// A var statement of page.js, such as the NOTIFY_TRIGGERS table.
function pageVar(name) {
  const match = source.match(new RegExp("\\n  var " + name + " = [^]*?;\\n"));
  assert.ok(match, name);
  return match[0];
}

const EVENT_FUNCTIONS = ["groupLabel", "retryText", "cutText", "errorSummary", "notifyKind", "eventWindow", "sameSubject",
  "eventSeconds", "eventRows", "notifyTitle", "eventView", "eventParts", "eventMasked", "pushMarks", "parseTime",
  "sharedGroups", "servicePrefix", "serviceShort", "shortPrefix", "groupName", "groupTitle", "eventTitle"];

// Elements and text nodes as plain objects; translate shows the key and
// its arguments.
function eventContext(globals = {}) {
  const ctx = context(EVENT_FUNCTIONS, {
    status: { accounts: [] }, masked: false, SENSITIVE: "account-sensitive",
    providerTitle: (id) => ({ antigravity: "Antigravity", claude: "Claude", codex: "GPT" })[id] || id,
    translate: (key, ...args) => args.length ? key + "(" + args.join("|") + ")" : key,
    fmtDateTime: (t) => t ? t.toISOString().slice(5, 16) : "—",
    pct: (v) => v == null || isNaN(v) ? "—" : Math.round(v) + "%",
    el: (tag, attrs = {}, children = []) => ({ tag, ...attrs, children }),
    document: { createTextNode: (text) => ({ text }) },
    maskedNodes: (text, extra) => {
      // Like page.js: each listed name in its own sensitive span.
      let rest = String(text), out = [];
      const names = (extra || []).filter((n) => n && n.trim()).sort((a, b) => b.length - a.length);
      while (rest) {
        let at = -1, hit = "";
        for (const n of names) { const i = rest.indexOf(n); if (i >= 0 && (at < 0 || i < at)) { at = i; hit = n; } }
        if (at < 0) { out.push({ text: rest }); break; }
        if (at) out.push({ text: rest.slice(0, at) });
        out.push({ tag: "span", class: "account-sensitive", text: hit });
        rest = rest.slice(at + hit.length);
      }
      return out;
    },
    ...globals,
  });
  vm.runInContext(["EVENT_TYPES", "NOTIFY_TRIGGERS", "RESET_SITES", "NOTIFY_LAG", "PAUSE_PAIR", "ERROR_CHARS", "ACCOUNT_EVENTS", "ACCOUNT_NOTIFY_KINDS", "SERVICE_SHORT"].map(pageVar).join("\n"), ctx);
  return ctx;
}

const T0 = Date.UTC(2026, 10, 16, 0, 0, 0) / 1000;
function event(kind, at, fields = {}) {
  return { time: new Date((T0 + at) * 1000).toISOString(), kind, level: "info", ...fields };
}

test("event dates use the display zone and do not count towards the row limit", () => {
  const children = [], list = { appendChild: node => children.push(node) }, more = {};
  const ctx = eventContext({
    $: id => ({ events: list, "events-more": more })[id], clear: () => { children.length = 0; },
    badge: () => ({}), showFiveHourResets: false, EVENTS_MAX: 5, EVENTS_COLLAPSED: 2, eventsExpanded: false,
    shifted: d => new Date(d.getTime() + 8 * 3600000), pad: n => String(n).padStart(2, "0"),
  });
  for (const name of ["renderEvents", "fmtDateTime"]) {
    vm.runInContext(source.match(new RegExp("  function " + name + "\\([^]*?\\n  }"))[0], ctx);
  }
  ctx.status.events = [event("ignite", 30), event("ignite", -10), event("reset", -15, { params: { window: "five-hour", label: "5h", kind: "5h" } }), event("ignite", -28860)];
  const lines = () => children.map(n => n.children[0].text);
  ctx.renderEvents();
  assert.equal(more.hidden, false);
  assert.deepEqual(lines(), ["11/16", "08:00", "07:59"]);
  ctx.eventsExpanded = true;
  ctx.renderEvents();
  assert.deepEqual(lines(), ["11/16", "08:00", "07:59", "11/15", "23:59"]);
});

test("a notification joins the row of the event it reports", () => {
  const ctx = eventContext();
  const g = { group: "codex:a", label: "GPT" };
  const events = [
    event("notify", 70, { ...g, params: { title: "✅ GPT · 7d 已恢复", notify_kind: "recovery", windows: "seven-day" } }),
    event("reset", 60, { ...g, params: { window: "seven-day", kind: "7d", label: "7d", remaining: "100.00" } }),
    event("notify_failed", 40, { ...g, level: "warn", params: { title: "⚠️ GPT 点火已暂停", notify_kind: "circuit", error: "bark: 500" } }),
    event("notify", 39, { ...g, params: { title: "⚠️ GPT 点火已暂停", notify_kind: "circuit" } }),
    event("ignite_paused", 30, { ...g, level: "error", params: { until: "2026-11-17T00:00:00Z", error: "boom", summary: "boom" } }),
    // No event before it: a quota alert stays a row of its own.
    event("notify", 20, { ...g, params: { title: "🟡 GPT · 5h 45%", notify_kind: "quota" } }),
    // Too late for the reset of another group.
    event("notify", 10, { group: "codex:b", label: "GPT 2", params: { title: "✅ GPT 2 · 7d 已恢复", notify_kind: "recovery" } }),
  ];
  const built = ctx.eventRows(events, false);
  assert.deepEqual(plain(built.rows.map((r) => r.event.kind + "@" + (r.event.params.title || ""))), [
    "reset@", "ignite_paused@", "notify@🟡 GPT · 5h 45%", "notify@✅ GPT 2 · 7d 已恢复"]);
  assert.deepEqual(plain(built.rows[0].pushes.map((ev) => ev.kind)), ["notify"]);
  assert.deepEqual(plain(built.rows[1].pushes.map((ev) => ev.kind).sort()), ["notify", "notify_failed"]);
  const marks = ctx.pushMarks(built.rows[1].pushes);
  assert.deepEqual(plain(marks.map((m) => m.text)), ["ev_notify", "ev_notify_failed"]);
  assert.match(marks[1].title, /bark: 500/);
  assert.equal(marks[1].class, "event-mark failed");
  // A standalone quota alert has its own badge, without the repeated label.
  const view = ctx.eventView(built.rows[2].event, built.rows[2].notifyKind);
  assert.equal(view.badge, "ev_notify_quota");
  assert.equal(view.detail, "🟡 5h 45%");
  // An unmatched recovery falls back to the plain badge.
  assert.equal(ctx.eventView(built.rows[3].event, built.rows[3].notifyKind).badge, "ev_notify");
});

test("matching needs the same group, the order, the time limit and the windows", () => {
  const ctx = eventContext();
  const g = { group: "k", label: "Gemini" };
  const reset = (at, window) => event("reset", at, { ...g, params: { window, remaining: "100.00" } });
  const recovery = (at, windows) => event("notify", at, { ...g, params: { title: "✅ Gemini · 7d 已恢复", notify_kind: "recovery", windows } });
  // Sent before the event, or more than 70 minutes after it, as retries
  // can be: no match.
  assert.equal(ctx.eventRows([reset(100, "gemini-weekly"), recovery(99, "gemini-weekly")], true).rows.length, 2);
  assert.equal(ctx.eventRows([recovery(4301, "gemini-weekly"), reset(100, "gemini-weekly")], true).rows.length, 2);
  assert.equal(ctx.eventRows([recovery(4300, "gemini-weekly"), reset(100, "gemini-weekly")], true).rows.length, 1);
  // The window must be one the notification names.
  let built = ctx.eventRows([recovery(110, "gemini-weekly"), reset(100, "gemini-5h")], true);
  assert.equal(built.rows.length, 2);
  // A notification for two windows marks both resets.
  built = ctx.eventRows([recovery(110, "gemini-5h,gemini-weekly"), reset(100, "gemini-5h"), reset(100, "gemini-weekly")], true);
  assert.equal(built.rows.length, 2);
  assert.ok(built.rows.every((r) => r.pushes.length === 1));
  // Hidden 5-hour resets take their notifications with them.
  built = ctx.eventRows([recovery(110, "gemini-5h"), reset(100, "gemini-5h"), reset(50, "gemini-weekly")], false);
  assert.deepEqual(plain(built.rows.map((r) => r.event.params.window)), ["gemini-weekly"]);
  assert.equal(built.hidden, 1);
  assert.equal(built.fiveHour, 1);
});

test("older notifications are told by their titles", () => {
  const ctx = eventContext();
  const kind = (title, kindName = "notify") => ctx.notifyKind({ kind: kindName, params: { title } });
  assert.equal(kind("✅ GPT · 7d 已恢复"), "recovery");
  assert.equal(kind("✅ GPT · 7d recovered"), "recovery");
  assert.equal(kind("⚠️ Gemini 点火已暂停"), "circuit");
  assert.equal(kind("⚠️ Gemini ignition paused"), "circuit");
  assert.equal(kind("🎫 GPT · 套餐 plus → free"), "plan");
  assert.equal(kind("🟡 GPT · 5h 45%"), "quota");
  assert.equal(kind("🟠 GPT · 5h 18%"), "quota");
  assert.equal(kind("🔴 GPT · 5h 5%"), "quota");
  assert.equal(kind("⏰ GPT · 5h 重置提醒"), "reminder");
  // Codex reset signals also start with ✅ but report no reset of an account.
  assert.equal(kind("✅ Codex 全局重置已完成"), "codex_reset");
  assert.equal(kind("🕯️ Lamplighter 测试通知"), "");
  // Failed notifications recorded without params.
  assert.equal(ctx.notifyKind({ kind: "notify_failed", detail: "✅ GPT · 7d 已恢复：timeout" }), "recovery");
  assert.equal(ctx.notifyKind({ kind: "notify", params: { title: "x", notify_kind: "suspended" } }), "suspended");
});

test("resets and exhaustion name the window by its short label", () => {
  const ctx = eventContext();
  assert.deepEqual(plain(ctx.eventWindow({ window: "five-hour" })), { kind: "5h", label: "5h" });
  assert.deepEqual(plain(ctx.eventWindow({ window: "gemini-5h" })), { kind: "5h", label: "5h" });
  assert.deepEqual(plain(ctx.eventWindow({ window: "seven-day" })), { kind: "7d", label: "7d" });
  assert.deepEqual(plain(ctx.eventWindow({ window: "3p-weekly" })), { kind: "7d", label: "7d" });
  assert.deepEqual(plain(ctx.eventWindow({ window: "seven-day-opus" })), { kind: "", label: "seven-day-opus" });
  assert.deepEqual(plain(ctx.eventWindow({ window: "seven-day-opus", kind: "", label: "Opus 7d" })), { kind: "", label: "Opus 7d" });
  let view = ctx.eventView(event("reset", 0, { label: "GPT", params: { window: "seven-day", remaining: "100.00", reset: "2026-11-23T00:00:00Z" } }));
  assert.equal(view.badge, "ev_reset");
  assert.equal(view.style, "success");
  assert.equal(view.detail, "ev_window_next(7d|100%|11-23T00:00)");
  view = ctx.eventView(event("exhausted", 0, { label: "GPT", params: { window: "five-hour", kind: "5h", label: "5h", remaining: "0.00", reset: "2026-11-16T05:00:00Z" } }));
  assert.equal(view.badge, "ev_exhausted");
  assert.equal(view.detail, "ev_window_due(5h|0%|11-16T05:00)");
  view = ctx.eventView(event("reset", 0, { label: "GPT", params: { window: "seven-day", remaining: "100.00" } }));
  assert.equal(view.detail, "ev_window_left(7d|100%)");
  // Exhaustion of a 5-hour window always shows.
  const built = ctx.eventRows([event("exhausted", 0, { params: { window: "five-hour", remaining: "0" } })], false);
  assert.equal(built.rows.length, 1);
});

test("error texts shrink to one line and stay masked", () => {
  const ctx = eventContext();
  const google = 'host_call_failed: {\n  "error": {\n    "code": 403,\n    "message": "The caller does not have permission for alice@example.com",\n' +
    '    "status": "PERMISSION_DENIED",\n    "details": [{ "@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "TOS_VIOLATION" }]\n  }\n} (HTTP 403)';
  assert.equal(ctx.errorSummary(google), "host_call_failed: HTTP 403 · TOS_VIOLATION · The caller does not have permission for alice@example.com");
  assert.equal(ctx.errorSummary('{"error":{"message":"Rate limit reached","type":"rate_limit_error","code":"rate_limit_exceeded"}} (HTTP 429)'),
    "HTTP 429 · rate_limit_error · Rate limit reached");
  assert.equal(ctx.errorSummary('刷新失败：{"error":"invalid_grant","error_description":"Token has been expired"}'), "刷新失败：invalid_grant · Token has been expired");
  assert.equal(ctx.errorSummary("dial tcp: timeout\nmore lines"), "dial tcp: timeout");
  assert.equal(ctx.errorSummary("{not json\nsecond"), "{not json");
  const long = ctx.errorSummary("x".repeat(400));
  assert.equal(Array.from(long).length, 160);
  assert.ok(long.endsWith("…"));

  const ev = event("ignite_failed", 0, { group: "g", label: "alice", params: { retry_seconds: "300", error: google } });
  const view = ctx.eventView(ev);
  assert.ok(!view.detail.includes("\n"));
  assert.ok(view.detail.includes("TOS_VIOLATION"));
  assert.ok(view.tip.includes('"code": 403'));
  // The summary from the backend wins over the page's own.
  assert.ok(ctx.eventView({ ...ev, params: { ...ev.params, summary: "账号被封禁" } }).detail.includes("账号被封禁"));
  // Masked, neither the label nor the error leaves a plain text node.
  const nodes = ctx.eventMasked(ev, view);
  const plainText = (list) => list.filter((n) => n.class !== "account-sensitive").map((n) => n.text || "").join("");
  assert.equal(plainText(nodes.label), "");
  assert.ok(!plainText(nodes.detail).includes("alice"), plainText(nodes.detail));
  assert.ok(!plainText(nodes.detail).includes("TOS_VIOLATION"));
  // The tooltips of notification marks are left out while masked.
  ctx.masked = true;
  const marks = ctx.pushMarks([event("notify_failed", 0, { params: { title: "⚠️ alice 点火已暂停", error: "x" } })]);
  assert.equal(marks[0].title, null);
});

test("credential events show the reason, a summary and an appeal link", () => {
  const ctx = eventContext();
  const invalid = (params) => ctx.eventView(event("credential_invalid", 0, { level: "error", label: "Gemini", params }));
  let view = invalid({ reason: "suspended", status: "403", code: "TOS_VIOLATION", summary: "账号因违反服务条款被停用", appeal_url: "https://support.example.com/appeal", source: "ignite" });
  assert.equal(view.badge, "ev_credential_suspended");
  assert.equal(view.style, "failure");
  // Found by ignition: the row says ignition is paused.
  assert.equal(view.detail, "ev_ignite_paused_note(账号因违反服务条款被停用)");
  assert.equal(view.link, "https://support.example.com/appeal");
  // The tooltip shows the status, code and summary, and the appeal address.
  assert.equal(view.tip, "HTTP 403 · TOS_VIOLATION · 账号因违反服务条款被停用\nhttps://support.example.com/appeal");
  assert.ok(view.secrets.includes("账号因违反服务条款被停用"));
  view = invalid({ reason: "auth", summary: "", status: "401", appeal_url: "javascript:alert(1)" });
  assert.equal(view.badge, "ev_credential_invalid");
  assert.equal(view.detail, "HTTP 401");
  assert.equal(view.link, "");
  view = invalid({ reason: "rate_limited", summary: "请求过多", until: "2026-11-16T08:00:00Z" });
  assert.equal(view.badge, "ev_credential_rate_limited");
  assert.equal(view.detail, "ev_limited_until(请求过多|11-16T08:00)");
  view = ctx.eventView(event("credential_restored", 0, { label: "Gemini", params: { source: "query" } }));
  assert.equal(view.badge, "ev_credential_restored");
  assert.equal(view.style, "success");
  assert.equal(view.detail, "ev_source_query");
  // A credential notification joins its event.
  const built = ctx.eventRows([
    event("notify", 5, { group: "k", label: "Gemini", params: { title: "⚠️ Gemini", notify_kind: "suspended" } }),
    event("credential_invalid", 0, { group: "k", label: "Gemini", params: { reason: "suspended" } }),
    event("notify", 5, { group: "j", label: "Claude", params: { title: "✅ Claude", notify_kind: "credential_ok" } }),
    event("credential_restored", 0, { group: "j", label: "Claude", params: { source: "query" } }),
  ], false);
  assert.deepEqual(plain(built.rows.map((r) => [r.event.kind, r.pushes.length])), [["credential_invalid", 1], ["credential_restored", 1]]);
});

// ---- Even pace extended back to the cycle start ----

function extension() {
  return context(PACE.concat(["paceExtensions", "extendedPace"]), { RESET_DRIFT: 60, SLIDE_TOLERANCE: 120, RESET_JUMP: 5 });
}

// Synthetic samples shaped like a 7-day window whose quota came back to
// 100% at rise and whose scheduled reset moved back to an earlier time at
// move: [time, remaining].
function movedReset() {
  const rise = 6000 * DAY, x1 = rise + WEEK + 4 * 60 + 14, x2 = rise + 6 * DAY - 52 * 60, move = rise + 16.5 * HOUR;
  const points = [[rise - 2 * HOUR, 22], [rise - HOUR, 21], [rise, 100], [rise + 6 * HOUR, 91], [move - 2 * HOUR, 65], [move, 21], [move + HOUR, 20]];
  // The history records a change of the reset only beyond 60 s; the
  // reset wavered between x1 and x1 + 1 meanwhile.
  const resets = [[rise - 3 * DAY, x2], [rise, rise + WEEK], [rise + 4 * 60, x1], [move, x2]];
  return { rise, x1, x2, move, points, resets };
}

test("a reset that moves within its cycle extends the new line back to the cycle start", () => {
  const ctx = extension();
  const d = movedReset();
  const segs = ctx.paceSegments(d.resets, WEEK, d.x2, d.move + 2 * HOUR);
  const ext = ctx.paceExtensions(segs, d.points, WEEK);
  assert.deepEqual(plain(ext), [[d.rise, d.move, d.x2]]);
  // The old line stays: just before the move it follows the reset x1.
  assert.ok(Math.abs(ctx.paceAt(segs, WEEK, d.move - 1) - 100 * (d.x1 - d.move + 1) / WEEK) < 1e-6);
  // The extension runs the line of x2 back to the rise.
  const part = { weight: 1, segments: segs, extensions: ext };
  assert.ok(Math.abs(ctx.extendedPace([part], WEEK, d.rise) - 100 * (d.x2 - d.rise) / WEEK) < 1e-9);
  assert.ok(Math.abs(ctx.extendedPace([part], WEEK, d.move) - ctx.paceAt(segs, WEEK, d.move)) < 1e-9);
  // Outside the extension there is none.
  assert.equal(ctx.extendedPace([part], WEEK, d.rise - 1), null);
  assert.equal(ctx.extendedPace([part], WEEK, d.move + 1), null);
});

test("resets that waver by a second extend nothing", () => {
  const ctx = extension();
  const d = movedReset();
  // The same cycle recorded with every one-second change, as a backend
  // without the 60 s tolerance would: x1, x1 + 1, x1, x1 + 1.
  const resets = [[d.rise, d.rise + WEEK], [d.rise + 4 * 60, d.x1], [d.rise + 6 * HOUR, d.x1 + 1], [d.rise + 8 * HOUR, d.x1], [d.rise + 9 * HOUR, d.x1 + 1]];
  const segs = ctx.paceSegments(resets, WEEK, d.x1, d.rise + 10 * HOUR);
  assert.deepEqual(plain(ctx.paceExtensions(segs, d.points, WEEK)), []);
  // The status reset that wavers adds no segment either.
  assert.equal(ctx.paceSegments(resets, WEEK, d.x1 + 1, d.rise + 10 * HOUR).length, segs.length);
  // A line that starts with its cycle, or an early reset, extends nothing.
  const early = d.rise + 2 * DAY;
  assert.deepEqual(plain(ctx.paceExtensions(ctx.paceSegments([[d.rise, d.x1], [early, early + WEEK]], WEEK, null, early + HOUR),
    [[d.rise, 100], [early - HOUR, 40], [early, 100]], WEEK)), []);
  // Without a rise in the samples or a reset that came due, the line
  // extends back one window length before its reset, to 100%.
  assert.deepEqual(plain(ctx.paceExtensions(ctx.paceSegments([[d.move, d.x2]], WEEK, null, d.move + HOUR), [[d.move, 21]], WEEK)), [[d.x2 - WEEK, d.move, d.x2]]);
});

test("a total extends where an account does, with the other accounts' lines", () => {
  const ctx = extension();
  const d = movedReset();
  const segsA = ctx.paceSegments(d.resets, WEEK, d.x2, d.move + HOUR);
  const a = { weight: 1, segments: segsA, extensions: ctx.paceExtensions(segsA, d.points, WEEK) };
  const xb = d.rise + 3 * DAY;
  const segsB = ctx.paceSegments([[xb - WEEK, xb]], WEEK, xb, d.move + HOUR);
  const b = { weight: 3, segments: segsB, extensions: ctx.paceExtensions(segsB, [], WEEK) };
  const t = d.rise + HOUR;
  const want = (100 * (d.x2 - t) / WEEK + 3 * 100 * (xb - t) / WEEK) / 4;
  assert.ok(Math.abs(ctx.extendedPace([a, b], WEEK, t) - want) < 1e-9);
  assert.equal(ctx.extendedPace([b], WEEK, t), null);
});

// A 5-hour window in a 26-hour view: idle, the reset unknown or the
// account at 100%, until a reading at 16:04 gives a reset at 19:27 and 56%
// left; at 16:39 it is still 56%. The cycle began at 14:27.
const clock = (h, m) => 8000 * DAY + (h * 60 + m) * 60;
function lateReset(resets) {
  const points = [[clock(9, 0), 100], [clock(12, 0), 100], [clock(15, 30), 100], [clock(16, 4), 56], [clock(16, 39), 56]];
  return { weight: 1, resets: resets || [[clock(9, 0), 0], [clock(16, 4), clock(19, 27)]], samples: points, reset: clock(19, 27) };
}
function paceRow() {
  return context(PACE.concat(["paceExtensions", "extendedPace", "trimPace", "rowPace", "resetTimes", "counted"]),
    { RESET_DRIFT: 60, SLIDE_TOLERANCE: 120, RESET_JUMP: 5, WINDOW_SECONDS: { "5h": 5 * HOUR, "7d": WEEK }, historyWindow: "5h" });
}
const near = (a, b) => a != null && Math.abs(a - b) < 1e-9;

test("a reset read late extends the even pace back to 100% one window before it, in place of the 100% while idle", () => {
  const ctx = paceRow(), L = 5 * HOUR, now = clock(16, 39);
  for (const resets of [undefined, [[clock(16, 4), clock(19, 27)]]]) {
    const row = lateReset(resets), even = ctx.rowPace(row, now);
    // Dash-dot from 100% at 14:27 down to the line of 19:27 at 16:04.
    assert.ok(near(even.extended(clock(14, 27)), 100));
    assert.ok(near(even.extended(clock(15, 27)), 80));
    assert.ok(near(even.extended(clock(16, 4)), even.at(clock(16, 4))));
    assert.equal(even.extended(clock(14, 26)), null);
    assert.equal(even.extended(clock(16, 5)), null);
    // The line of 19:27 and the even pace now stay as they were.
    const segs = ctx.paceSegments(row.resets, L, row.reset, now, row.samples);
    assert.ok(near(even.at(now), ctx.paceAt(segs, L, now)));
    assert.ok(near(even.at(now), 56));
    assert.ok(near(even.at(clock(19, 0)), ctx.paceAt(segs, L, clock(19, 0))));
    assert.ok(even.breaks.includes(clock(14, 27)));
  }
  // The 100% while the reset was unknown ends where the extension begins,
  // so the two lines are never drawn over each other.
  const even = ctx.rowPace(lateReset(), now);
  assert.equal(even.at(clock(14, 0)), 100);
  assert.equal(even.at(clock(14, 27)), 100);
  assert.equal(even.at(clock(14, 28)), null);
  assert.equal(even.at(clock(16, 3)), null);
  assert.ok(near(even.at(clock(16, 4)), 100 * 203 / 300));
  // Untrimmed, the 100% ran up to 16:04.
  assert.equal(ctx.paceAt(ctx.paceSegments(lateReset().resets, L, clock(19, 27), now), L, clock(16, 3)), 100);
});

test("an extension stops at a reset that came due, however little the samples rose there", () => {
  const ctx = paceRow(), now = clock(16, 39);
  // The window due at 15:00 reset, the samples only rising from 96% to
  // 99% there; 19:27 is read at 16:04. Its line extends back to 15:00,
  // not to 14:27, and not across 15:00 to the rise of 14:40 either.
  const row = lateReset([[clock(10, 0), clock(15, 0)], [clock(16, 4), clock(19, 27)]]);
  row.samples = [[clock(10, 0), 50], [clock(14, 39), 20], [clock(14, 40), 96], [clock(15, 1), 99], [clock(16, 4), 56], [clock(16, 39), 56]];
  const ext = ctx.paceExtensions(ctx.paceSegments(row.resets, 5 * HOUR, row.reset, now, row.samples), row.samples, 5 * HOUR, ctx.resetTimes(row.resets, now));
  assert.deepEqual(plain(ext), [[clock(15, 0), clock(16, 4), clock(19, 27)]]);
  const even = ctx.rowPace(row, now);
  assert.ok(near(even.extended(clock(15, 0)), 100 * 267 / 300));
  assert.equal(even.extended(clock(14, 59)), null);
  // The old line runs to its reset as before.
  assert.ok(near(even.at(clock(14, 0)), 100 * 60 / 300));
  // A rise by RESET_JUMP after the due reset is the later start.
  row.samples = [[clock(10, 0), 50], [clock(14, 59), 20], [clock(15, 1), 21], [clock(15, 10), 100], [clock(16, 4), 56]];
  assert.deepEqual(plain(ctx.paceExtensions(ctx.paceSegments(row.resets, 5 * HOUR, row.reset, now, row.samples), row.samples, 5 * HOUR,
    ctx.resetTimes(row.resets, now))), [[clock(15, 10), clock(16, 4), clock(19, 27)]]);
  // A rise read after a gap that a due reset falls in counts at the reset,
  // or one window length before the new reset when the due one is older.
  // (The line of the first entry, read at 08:00, extends back too.)
  const gap = (first, samples) => {
    const resets = [[clock(8, 0), first], [clock(15, 0), clock(18, 0)]];
    return plain(ctx.paceExtensions(ctx.paceSegments(resets, 5 * HOUR, clock(18, 0), now, samples), samples, 5 * HOUR, ctx.resetTimes(resets, now))).slice(-1);
  };
  assert.deepEqual(gap(clock(13, 30), [[clock(12, 0), 60], [clock(15, 0), 70]]), [[clock(13, 30), clock(15, 0), clock(18, 0)]]);
  assert.deepEqual(gap(clock(11, 0), [[clock(10, 0), 60], [clock(15, 0), 70]]), [[clock(13, 0), clock(15, 0), clock(18, 0)]]);
});

test("a reset moved within its cycle or a rolling placeholder is no cycle boundary for an extension", () => {
  const ctx = paceRow(), L = 5 * HOUR, now = clock(16, 39);
  // Due at 19:00, moved to 19:27 at 16:04 before it came due: the new line
  // extends back to 14:27, and the old line stays beside it.
  const moved = lateReset([[clock(14, 0), clock(19, 0)], [clock(16, 4), clock(19, 27)]]);
  assert.deepEqual(plain(ctx.resetTimes(moved.resets, now)), []);
  const even = ctx.rowPace(moved, now);
  assert.ok(near(even.extended(clock(14, 27)), 100));
  assert.ok(near(even.at(clock(15, 0)), 100 * 240 / 300));
  assert.ok(near(even.extended(clock(15, 0)), 100 * 267 / 300));
  // Idle with a rolling placeholder every 5 minutes from 13:00, then the
  // reading at 16:04: the placeholders never came due, and the 100% they
  // leave ends at 14:27.
  const resets = [];
  for (let m = 13 * 60; m <= 16 * 60; m += 5) resets.push([clock(0, m) + 4, clock(0, m + 300)]);
  resets.push([clock(16, 4), clock(19, 27)]);
  const idle = lateReset(resets);
  idle.samples = resets.slice(0, -1).map((r) => [r[0], 100]).concat([[clock(16, 4), 56], [clock(16, 39), 56]]);
  assert.deepEqual(plain(ctx.resetTimes(resets, now)), []);
  const ext = ctx.paceExtensions(ctx.paceSegments(resets, L, idle.reset, now, idle.samples), idle.samples, L, []);
  assert.deepEqual(plain(ext), [[clock(14, 27), clock(16, 4), clock(19, 27)]]);
  const pace = ctx.rowPace(idle, now);
  assert.equal(pace.at(clock(14, 0)), 100);
  assert.equal(pace.at(clock(15, 0)), null);
  assert.ok(near(pace.extended(clock(15, 0)), 100 * 267 / 300));
});

test("an extension starts where the same line was drawn before, so the two never run over each other", () => {
  const ctx = paceRow(), L = 5 * HOUR, now = clock(14, 0);
  const ext = (resets) => plain(ctx.paceExtensions(ctx.paceSegments(resets, L, null, now, []), [], L, ctx.resetTimes(resets, now)));
  // Due at 15:00, unknown from 12:00 to 13:00, then 15:00 again: only the
  // hour without a line is extended, not 10:00 to 12:00 a second time.
  const gapped = [[clock(10, 0), clock(15, 0)], [clock(12, 0), 0], [clock(13, 0), clock(15, 0)]];
  assert.deepEqual(ext(gapped), [[clock(12, 0), clock(13, 0), clock(15, 0)]]);
  const row = { weight: 1, resets: gapped, samples: [[clock(10, 0), 90], [clock(13, 30), 60]], reset: clock(15, 0) };
  const even = ctx.rowPace(row, now);
  assert.ok(near(even.at(clock(11, 0)), 80));
  assert.equal(even.extended(clock(11, 0)), null);
  assert.equal(even.at(clock(12, 30)), null);
  assert.ok(near(even.extended(clock(12, 30)), 50));
  assert.ok(near(even.at(clock(13, 30)), 30));
  assert.equal(even.extended(clock(13, 30)), null);
  // Unknown twice: each extension fills its own gap.
  const twice = [[clock(10, 0), clock(15, 0)], [clock(11, 0), 0], [clock(12, 0), clock(15, 0)], [clock(12, 30), 0], [clock(13, 0), clock(15, 0)]];
  assert.deepEqual(ext(twice), [[clock(11, 0), clock(12, 0), clock(15, 0)], [clock(12, 30), clock(13, 0), clock(15, 0)]]);
  // Moved to 16:00 and back to 15:00: the line of 15:00 extends back over
  // the hour of 16:00, which stays beside it as another line.
  const moved = [[clock(10, 0), clock(15, 0)], [clock(12, 0), clock(16, 0)], [clock(13, 0), clock(15, 0)]];
  assert.deepEqual(ext(moved), [[clock(11, 0), clock(12, 0), clock(16, 0)], [clock(12, 0), clock(13, 0), clock(15, 0)]]);
  const both = ctx.rowPace({ ...row, resets: moved }, now);
  assert.ok(near(both.at(clock(12, 30)), 70));
  assert.ok(near(both.extended(clock(12, 30)), 50));
  assert.ok(near(both.at(clock(10, 30)), 90));
  assert.equal(both.extended(clock(10, 30)), null);
  // A total reads the same: the plain line where the account had one,
  // the extension in the gap only.
  const b = { weight: 3, resets: [[clock(9, 0), clock(14, 30)]], samples: [[clock(9, 30), 90]], reset: clock(14, 30) };
  const total = ctx.rowPace({ children: [row, b] }, now);
  assert.ok(near(total.at(clock(11, 0)), (80 + 3 * 70) / 4));
  assert.equal(total.extended(clock(11, 0)), null);
  assert.equal(total.at(clock(12, 30)), null);
  assert.ok(near(total.extended(clock(12, 30)), (50 + 3 * 40) / 4));
});

test("an extension never crosses a reset that came due where its line begins, and a rise there is its start", () => {
  const ctx = paceRow(), L = 5 * HOUR, now = clock(16, 0);
  const ext = (resets, samples) => plain(ctx.paceExtensions(ctx.paceSegments(resets, L, null, now, samples), samples, L, ctx.resetTimes(resets, now)));
  // Due at 14:00 and read at 14:00 with a reset at 18:00, four hours on,
  // the samples rising only from 97% to 99%: the new window began at
  // 14:00 at the earliest, so its line does not extend back to 13:00.
  const due = [[clock(9, 0), clock(14, 0)], [clock(14, 0), clock(18, 0)]];
  const samples = [[clock(13, 50), 97], [clock(14, 0), 99]];
  assert.deepEqual(plain(ctx.resetTimes(due, now)), [clock(14, 0)]);
  assert.deepEqual(ext(due, samples), []);
  // The same where the next reset is only 5 minutes short of a window:
  // due at 15:05 and read at 15:05 with 20:00, from 96% to 100%.
  const short = [[clock(10, 5), clock(15, 5)], [clock(15, 5), clock(20, 0)]];
  assert.deepEqual(ext(short, [[clock(15, 0), 96], [clock(15, 5), 100]]), []);
  const even = ctx.rowPace({ weight: 1, resets: due, samples, reset: clock(18, 0) }, now);
  assert.ok(near(even.at(clock(13, 30)), 10));
  assert.equal(even.extended(clock(13, 30)), null);
  // The reset unknown before, a rise by RESET_JUMP at the first sample of
  // the line after a gap, and no reset that came due in the gap: the rise
  // is the start, and the line is not counted back to 13:00.
  const idle = [[clock(9, 0), 0], [clock(14, 0), clock(18, 0)]];
  assert.deepEqual(ext(idle, [[clock(10, 0), 60], [clock(14, 0), 95]]), []);
  // Without the rise, it is.
  assert.deepEqual(ext(idle, [[clock(10, 0), 96], [clock(14, 0), 97]]), [[clock(13, 0), clock(14, 0), clock(18, 0)]]);
});

test("the last of a run of placeholders is left out where the next line extends over it", () => {
  const ctx = paceRow(), L = 5 * HOUR, now = clock(16, 39);
  // Rolling placeholders every 5 minutes up to 16:00:04, then 19:27 read
  // at 16:04. The last placeholder has no next one that moves it on, and
  // paceSegments draws it as a window from 16:00:04 to 16:04; the
  // extension of 19:27 runs over it, so it is left out like the 100%
  // before it.
  const chain = (last) => {
    const resets = [];
    for (let m = 13 * 60; m <= 16 * 60; m += 5) resets.push([clock(0, m) + 4, clock(0, m + 300)]);
    resets.push(last || [clock(16, 4), clock(19, 27)]);
    const row = lateReset(resets);
    row.reset = resets[resets.length - 1][1];
    row.samples = resets.slice(0, -1).map((r) => [r[0], 100]).concat([[clock(16, 4), 56], [clock(16, 39), 56]]);
    return row;
  };
  const idle = chain();
  const segs = ctx.paceSegments(idle.resets, L, idle.reset, now, idle.samples);
  assert.deepEqual(plain(segs.filter((s) => s[2] > 0)), [[clock(16, 0) + 4, clock(16, 4), clock(21, 0), false, true], [clock(16, 4), clock(19, 27), clock(19, 27), false]]);
  const pace = ctx.rowPace(idle, now);
  assert.equal(pace.at(clock(14, 27)), 100);
  assert.equal(pace.at(clock(15, 59)), null);
  assert.equal(pace.at(clock(16, 2)), null);
  assert.ok(near(pace.extended(clock(16, 2)), 100 * (clock(19, 27) - clock(16, 2)) / L));
  assert.ok(near(pace.at(clock(16, 4)), 100 * 203 / 300));
  // A total reads the same.
  const b = { weight: 3, resets: [[clock(12, 0), clock(17, 0)]], samples: [[clock(12, 0), 90]], reset: clock(17, 0) };
  const total = ctx.rowPace({ children: [idle, b] }, now);
  assert.equal(total.at(clock(16, 2)), null);
  assert.ok(near(total.extended(clock(16, 2)), (100 * 205 / 300 + 3 * 100 * 58 / 300) / 4));
  // Without an extension over it, here a new window due 21:30 read at
  // 16:04, it stays a window.
  const later = chain([clock(16, 4), clock(21, 30)]);
  assert.ok(near(ctx.rowPace(later, now).at(clock(16, 2)), 100 * (clock(21, 0) - clock(16, 2)) / L));
  // Quota used after the last placeholder: a window that started.
  const used = chain();
  used.samples.splice(-2, 0, [clock(16, 2), 99]);
  assert.ok(near(ctx.rowPace(used, now).at(clock(16, 2)), 100 * (clock(21, 0) - clock(16, 2)) / L));
  // A full window read once, with no placeholders before it, stays too.
  const alone = lateReset([[clock(9, 0), 0], [clock(16, 0) + 4, clock(21, 0)], [clock(16, 4), clock(19, 27)]]);
  alone.samples = [[clock(9, 0), 100], [clock(16, 0) + 4, 100], [clock(16, 4), 56]];
  const lone = ctx.rowPace(alone, now);
  assert.ok(near(lone.at(clock(16, 2)), 100 * (clock(21, 0) - clock(16, 2)) / L));
  assert.ok(near(lone.extended(clock(16, 2)), 100 * (clock(19, 27) - clock(16, 2)) / L));
  assert.equal(lone.at(clock(15, 0)), null);
});

test("a reset that came due after a gap stays the start, though the next reset tells an earlier one", () => {
  const ctx = paceRow(), L = 5 * HOUR, now = clock(14, 30);
  // Due at 13:00, no readings until 14:00, which gives 17:00: the reset at
  // 13:00 is the start, though 17:00 tells 12:00, with or without a rise.
  const gap = [[clock(8, 0), clock(13, 0)], [clock(14, 0), clock(17, 0)]];
  for (const last of [70, 42]) {
    const samples = [[clock(8, 0), 90], [clock(12, 50), 40], [clock(14, 0), last]];
    assert.deepEqual(plain(ctx.paceExtensions(ctx.paceSegments(gap, L, null, now, samples), samples, L, ctx.resetTimes(gap, now))),
      [[clock(13, 0), clock(14, 0), clock(17, 0)]]);
    const even = ctx.rowPace({ weight: 1, resets: gap, samples, reset: clock(17, 0) }, now);
    assert.ok(near(even.at(clock(12, 30)), 10));
    assert.equal(even.extended(clock(12, 30)), null);
    assert.ok(near(even.extended(clock(13, 30)), 70));
  }
});

test("a total with a reset read late extends with its accounts, and its even pace now stays", () => {
  const ctx = paceRow(), now = clock(16, 39);
  const a = lateReset(), b = { weight: 3, resets: [[clock(12, 0), clock(17, 0)]], samples: [[clock(12, 0), 90]], reset: clock(17, 0) };
  const total = { children: [a, b] };
  const even = ctx.rowPace(total, now);
  const t = clock(15, 0), want = (100 * 267 / 300 + 3 * 100 * 120 / 300) / 4;
  assert.ok(near(even.extended(t), want));
  // While a's extension runs, the total has no plain even pace: a's 100%
  // is left out there, as on its own row.
  assert.equal(even.at(t), null);
  assert.ok(near(even.at(clock(14, 0)), (100 + 3 * 100 * 180 / 300) / 4));
  assert.ok(near(even.at(now), (56 + 3 * 100 * 21 / 300) / 4));
  // Each account reads the same on its own row.
  assert.ok(near(ctx.rowPace(a, now).extended(t), 100 * 267 / 300));
  assert.equal(ctx.rowPace(a, now).at(t), null);
});

test("the detail heading moves left of the plot only where it fits", () => {
  const ctx = context(["placeDetailHead"], { SIDE_GAP: 46 });
  const wrap = () => {
    const classes = new Set(), style = {};
    return { classList: { add: (c) => classes.add(c), remove: (c) => classes.delete(c) }, style: { setProperty: (k, v) => { style[k] = v; } }, classes, css: style };
  };
  const box = { clientWidth: 1000, offsetHeight: 206 };
  let w = wrap();
  ctx.placeDetailHead(w, { offsetHeight: 180 }, box, { labelW: 190, width: 1000 });
  assert.ok(w.classes.has("side"));
  assert.equal(w.css["--detail-side"], "144px");
  // With stacked bands the left margin only fits the y-axis labels.
  w = wrap();
  ctx.placeDetailHead(w, { offsetHeight: 100 }, { clientWidth: 600, offsetHeight: 206 }, { labelW: 46, width: 600 });
  assert.ok(!w.classes.has("side"));
  // Too tall, such as a long name over several lines.
  w = wrap();
  ctx.placeDetailHead(w, { offsetHeight: 240 }, box, { labelW: 190, width: 1000 });
  assert.ok(!w.classes.has("side"));
});

test("manual ignition failures show no retry, and credential pauses no end time", () => {
  const ctx = eventContext();
  const json = '{"error":{"code":401,"message":"token expired","status":"UNAUTHENTICATED"}}';
  let view = ctx.eventView(event("ignite_failed", 0, { label: "GPT", params: { manual: "1", error: json, summary: "凭证已失效" } }));
  assert.equal(view.detail, "凭证已失效");
  assert.equal(view.tip, json);
  view = ctx.eventView(event("ignite_failed", 0, { label: "GPT", params: { manual: "1", error: json } }));
  assert.equal(view.detail, "HTTP 401 · UNAUTHENTICATED · token expired");
  assert.ok(view.secrets.includes(json));
  // Automatic failures keep the retry; older manual failures without params
  // keep their stored text.
  assert.match(ctx.eventView(event("ignite_failed", 0, { label: "GPT", params: { retry_seconds: "300", error: "x" } })).detail, /^ev_retry\(/);
  // A retry past the tolerance of the slot names the next slot.
  view = ctx.eventView(event("ignite_failed", 0, { label: "GPT", params: { retry_seconds: "900", retry_at: "2026-11-17T09:00:00Z", error: "x" } }));
  assert.equal(view.detail, "ev_retry_slot(11-17T09:00|x)");
  assert.equal(view.tip, "ev_retry_slot(11-17T09:00|x)");
  // No slot found for the retry.
  view = ctx.eventView(event("ignite_failed", 0, { label: "GPT", params: { retry_seconds: "900", retry_unknown: "1", error: "x" } }));
  assert.match(view.detail, /^ev_retry_unknown\(/);
  assert.equal(ctx.eventView(event("ignite_failed", 0, { label: "GPT", detail: "点火失败：x" })).detail, "点火失败：x");

  const paused = (params) => ctx.eventView(event("ignite_paused", 0, { level: "error", label: "Gemini", params }));
  assert.equal(paused({ reason: "auth", error: json, summary: "凭证已失效" }).detail, "ev_paused_auth(凭证已失效)");
  view = paused({ reason: "suspended", error: json });
  assert.equal(view.detail, "ev_paused_suspended(HTTP 401 · UNAUTHENTICATED · token expired)");
  assert.equal(view.tip, "ev_paused_suspended(" + json + ")");
  assert.equal(paused({ reason: "rate_limited", until: "2026-11-17T00:00:00Z", error: "x", summary: "请求过多" }).detail, "ev_paused(11-17T00:00|请求过多)");
  assert.equal(paused({ until: "2026-11-17T00:00:00Z", error: "boom" }).detail, "ev_paused(11-17T00:00|boom)");
  // Without an end time or a known reason, no "until —".
  assert.equal(paused({ error: "boom" }).detail, "boom");
});

test("a credential problem shares its row with the ignition pause and the notifications", () => {
  const ctx = eventContext();
  const g = { group: "claude:k", label: "Claude" };
  const until = "2026-11-16T23:00:00Z";
  const events = [
    event("notify", 1800, { ...g, params: { title: "⏳ Claude 被限流", notify_kind: "rate_limited" } }),
    event("notify_failed", 30, { ...g, level: "warn", params: { title: "⚠️ Claude 点火已暂停", notify_kind: "circuit", error: "Bark: 500" } }),
    event("credential_invalid", 0, { ...g, level: "error", params: { reason: "rate_limited", status: "429", summary: "请求过多", until, source: "ignite" } }),
    event("ignite_paused", 0, { ...g, level: "error", params: { until, error: '{"error":{"code":429,"message":"Number of requests has exceeded your rate limit"}}', summary: "请求过多" } }),
    // Another group's pause stays its own row.
    event("ignite_paused", 10, { group: "gemini:k", label: "Gemini", level: "error", params: { until, error: "x" } }),
  ];
  const built = ctx.eventRows(events, false);
  assert.deepEqual(plain(built.rows.map((r) => r.event.kind + ":" + r.event.label)), ["credential_invalid:Claude", "ignite_paused:Gemini"]);
  const row = built.rows[0];
  assert.equal(row.paused.kind, "ignite_paused");
  // The rate limit notification half an hour later and the circuit
  // notification of the pause both join it.
  assert.deepEqual(plain(row.pushes.map((ev) => ev.params.notify_kind).sort()), ["circuit", "rate_limited"]);
  const view = ctx.eventView(row.event, row.notifyKind, row.paused);
  assert.equal(view.badge, "ev_credential_rate_limited");
  assert.equal(view.detail, "ev_ignite_paused_until(请求过多|11-16T23:00)");
  // The tooltip adds the full error of the pause on a line of its own.
  assert.equal(view.tip, 'HTTP 429 · 请求过多\n{"error":{"code":429,"message":"Number of requests has exceeded your rate limit"}}');
  // A pause more than PAUSE_PAIR seconds away is a row of its own.
  assert.equal(ctx.eventRows([events[2], { ...events[3], time: new Date((T0 - 61) * 1000).toISOString() }], false).rows.length, 2);
  // Found by a query, without a pause: the rate limit alone.
  assert.equal(ctx.eventView(event("credential_invalid", 0, { ...g, params: { reason: "rate_limited", summary: "请求过多", until, source: "query" } })).detail,
    "ev_limited_until(请求过多|11-16T23:00)");
  // An account suspended at ignition: one row too.
  const suspended = ctx.eventRows([
    event("credential_invalid", 0, { ...g, params: { reason: "suspended", summary: "停用", source: "ignite" } }),
    event("ignite_paused", 0, { ...g, params: { reason: "suspended", error: "x", summary: "停用" } }),
  ], false);
  assert.equal(suspended.rows.length, 1);
  const merged = ctx.eventView(suspended.rows[0].event, undefined, suspended.rows[0].paused);
  assert.equal(merged.detail, "ev_ignite_paused_note(停用)");
  // With an appeal address, the pause's error follows it; a pause without
  // an error adds nothing.
  const appeal = { reason: "suspended", status: "403", summary: "停用", appeal_url: "https://appeal.example.com/", source: "ignite" };
  const withPause = (error) => ctx.eventView(event("credential_invalid", 0, { ...g, params: appeal }), undefined,
    event("ignite_paused", 0, { ...g, params: error ? { reason: "suspended", error, summary: "停用" } : { reason: "suspended", summary: "停用" } }));
  assert.equal(withPause("raw").tip, "HTTP 403 · 停用\nhttps://appeal.example.com/\nraw");
  assert.equal(withPause("").tip, "HTTP 403 · 停用\nhttps://appeal.example.com/");
});

test("Did Codex Reset notifications join the event recorded after them", () => {
  const ctx = eventContext();
  const signal = (at) => event("codex_reset", at, { label: "Did Codex Reset", params: { count: "1" } });
  const push = (at, fields = {}) => event("notify", at, { params: { title: "✅ Codex 全局重置已完成", notify_kind: "codex_reset" }, ...fields });
  let built = ctx.eventRows([signal(10), push(5), push(0, { params: { title: "📅 Codex 全局重置已排期" } })], false);
  assert.equal(built.rows.length, 1);
  assert.equal(built.rows[0].event.kind, "codex_reset");
  assert.equal(built.rows[0].pushes.length, 2);
  // More than five minutes apart: the notification stays a row, under the
  // label of Did Codex Reset.
  built = ctx.eventRows([signal(400), push(0)], false);
  assert.equal(built.rows.length, 2);
  const view = ctx.eventView(built.rows[1].event, built.rows[1].notifyKind);
  assert.equal(view.label, "Did Codex Reset");
  assert.equal(view.detail, "✅ Codex 全局重置已完成");
});

test("Agy Reset notifications join their own event, not one of Did Codex Reset", () => {
  const ctx = eventContext();
  const signal = (kind, label, at) => event(kind, at, { label, params: { count: "1" } });
  const push = (kind, title, at) => event("notify", at, { params: { title, notify_kind: kind } });
  const codex = push("codex_reset", "✅ Codex 全局重置已完成", 9);
  const agy = push("agy_reset", "✅ Antigravity 全局重置已完成", 10);
  let built = ctx.eventRows([signal("agy_reset", "Agy Reset", 12), signal("codex_reset", "Did Codex Reset", 11), agy, codex], false);
  assert.deepEqual(built.rows.map((r) => [r.event.kind, r.pushes.length]).map(String), ["agy_reset,1", "codex_reset,1"]);
  // Without an event of its own site the notification stays a row, under
  // the site's label.
  built = ctx.eventRows([signal("codex_reset", "Did Codex Reset", 11), agy], false);
  assert.equal(built.rows.length, 2);
  const row = built.rows.find((r) => r.event.kind === "notify");
  const view = ctx.eventView(row.event, row.notifyKind);
  assert.equal(view.label, "Agy Reset");
  assert.equal(view.detail, "✅ Antigravity 全局重置已完成");
});

test("older failure events without params hide their whole detail when masked", () => {
  const ctx = eventContext();
  const plainText = (list) => list.filter((n) => n.class !== "account-sensitive").map((n) => n.text || "").join("");
  // A manual ignition failure from before params, naming an account that
  // has since been removed: no name list can catch it.
  const old = [
    event("ignite_failed", 0, { group: "claude:k", label: "Claude", level: "warn", detail: "手动点火失败：permission denied for gone@example.com" }),
    event("ignite_paused", 0, { group: "claude:k", label: "Claude", level: "error", detail: "暂停到 11/17：gone@example.com" }),
    event("notify_failed", 0, { group: "claude:k", label: "Claude", level: "warn", detail: "Bark：gone@example.com" }),
    event("error", 0, { level: "error", label: "Claude", detail: "额度查询失败：gone@example.com" }),
  ];
  for (const ev of old) {
    const view = ctx.eventView(ev);
    assert.ok(view.whole, ev.kind);
    const nodes = ctx.eventMasked(ev, view);
    assert.equal(plainText(nodes.detail), "", ev.kind);
    assert.ok(nodes.detail.some((n) => n.text.includes("gone@example.com")), ev.kind);
  }
  // An older success keeps its detail, with only the names hidden.
  const ok = event("ignite", 0, { group: "claude:k", label: "Claude", detail: "claude-haiku · 下次重置 11/17" });
  assert.equal(ctx.eventView(ok).whole, false);
  assert.equal(plainText(ctx.eventMasked(ok).detail), "claude-haiku · 下次重置 11/17");
  // An older success without a stored label hides whole too, even when its
  // group gives a label now: the account may have been renamed since.
  const ctx2 = eventContext({ status: { accounts: [{ groups: [{ key: "claude:k", label: "Claude Now" }] }] } });
  const unlabeled = event("ignite", 0, { group: "claude:k", message: "Claude Old 点火成功（claude-haiku），下次重置 11/17" });
  const view = ctx2.eventView(unlabeled);
  assert.equal(view.label, "Claude Now");
  assert.ok(view.whole);
  const nodes = ctx2.eventMasked(unlabeled, view);
  assert.equal(plainText(nodes.detail), "");
  assert.ok(nodes.detail.some((n) => n.text.includes("Claude Old")));
  // Events with params keep the masking by names and error texts.
  assert.equal(ctx.eventView(event("ignite_failed", 0, { label: "Claude", params: { manual: "1", error: "x", summary: "y" } })).whole, false);
});

test("the theme and language follow Magpie, else the browser", () => {
  const ctx = context(["pageTheme", "pageLanguage"]);
  assert.equal(ctx.pageTheme({ dark: true, lang: "en" }, false), "dark");
  assert.equal(ctx.pageTheme({ dark: false, lang: "en" }, true), "light");
  assert.equal(ctx.pageTheme(null, true), "dark");
  assert.equal(ctx.pageTheme({}, false), "light");
  assert.equal(ctx.pageLanguage({ dark: false, lang: "zh-TW" }, "en-US"), "zh");
  assert.equal(ctx.pageLanguage({ dark: false, lang: "ja" }, "zh-CN"), "en");
  assert.equal(ctx.pageLanguage(null, "zh-CN"), "zh");
  assert.equal(ctx.pageLanguage({ dark: true }, "fr"), "en");
  assert.equal(ctx.pageLanguage(null, ""), "en");
});

test("the page speaks Magpie's bridge protocol to its parent only", async () => {
  const posted = [], calls = { theme: 0, language: 0, refresh: 0 };
  const parent = { postMessage: (msg, target) => posted.push([plain(msg), target]) };
  const ctx = context(["inFrame", "magpieCall", "magpieMessage", "magpieTheme", "magpieVisible", "themeTokens", "tokenValue"], {
    window: { parent }, magpie: { ready: false, theme: null, visible: true, calls: {}, next: 0 }, MAGPIE_TOKENS: ["bg"], FONT_TOKENS: {},
    SANDBOXED: true, CSS: fakeCSS,
    status: null, history: null, renderChart: () => {},
    applyTheme: () => calls.theme++, applyLanguage: () => calls.language++,
    loadStatus: () => { calls.refresh++; return Promise.resolve(); }, refreshHistory: () => {},
    contentReady: true, keyAsked: () => false, loadPage: () => { calls.load = (calls.load || 0) + 1; },
  });
  const hello = ctx.magpieCall("hello");
  assert.deepEqual(posted, [[{ magpie: 1, id: 1, method: "hello" }, "*"]]);
  // Another window's answer, or one without the marker, is ignored.
  ctx.magpieMessage({ source: {}, data: { magpie: 1, id: 1, result: { dark: false } } });
  ctx.magpieMessage({ source: parent, data: { id: 1, result: { dark: false } } });
  ctx.magpieMessage({ source: parent, data: { magpie: 1, id: 1, result: { dark: true, lang: "zh", tokens: {}, visible: true } } });
  assert.deepEqual(plain(await hello), { dark: true, lang: "zh", tokens: {}, visible: true });
  ctx.magpieMessage({ source: parent, data: { magpie: 1, event: "theme", data: { dark: false, lang: "en", tokens: { bg: "#fff" } } } });
  assert.deepEqual(plain(ctx.magpie.theme), { dark: false, lang: "en", tokens: { bg: "#fff" } });
  assert.equal(calls.theme, 1);
  assert.equal(calls.language, 1);
  ctx.magpieMessage({ source: parent, data: { magpie: 1, event: "visibility", data: { visible: false } } });
  assert.equal(ctx.magpie.visible, false);
  ctx.status = {};
  ctx.magpieMessage({ source: parent, data: { magpie: 1, event: "visibility", data: { visible: true } } });
  assert.equal(ctx.magpie.visible, true);
  assert.equal(calls.refresh, 1);
  // Back to a page that has not read a valid config yet, it loads at once.
  ctx.contentReady = false;
  ctx.magpieMessage({ source: parent, data: { magpie: 1, event: "visibility", data: { visible: false } } });
  ctx.magpieMessage({ source: parent, data: { magpie: 1, event: "visibility", data: { visible: true } } });
  assert.equal(calls.load, 1);
  assert.equal(calls.refresh, 1);
  const copy = ctx.magpieCall("image.copy", { png: "blob" });
  ctx.magpieMessage({ source: parent, data: { magpie: 1, id: 2, error: "A picture is a PNG of 16 MB at most" } });
  await assert.rejects(copy, /16 MB/);
  // The page never reports errors to Magpie, which would replace it.
  assert.doesNotMatch(source, /method: "error"|magpieCall\("error"/);
});

test("Magpie's theme tokens become --magpie-<token> variables on the root", () => {
  const ctx = context(["themeTokens", "applyTokens", "tokenValue"], { CSS: fakeCSS });
  vm.runInContext(pageVar("MAGPIE_TOKENS") + pageVar("FONT_TOKENS"), ctx);
  assert.deepEqual([...ctx.MAGPIE_TOKENS], ["bg", "card", "fg", "fg-2", "muted", "faint", "line", "accent", "accent-soft", "accent-fg", "green", "red", "amber", "font", "code"]);
  // Only the known keys with string values are taken.
  const tokens = ctx.themeTokens({ bg: " #1a1a1e ", "fg-2": "#b9b9c1", accent: 5, red: "", font: '"SF Pro Text", sans-serif', "x; color": "red", line: null });
  assert.deepEqual(plain(tokens), { bg: "#1a1a1e", "fg-2": "#b9b9c1", font: '"SF Pro Text", sans-serif' });
  assert.deepEqual(plain(ctx.themeTokens(null)), {});
  assert.deepEqual(plain(ctx.themeTokens("bg")), {});
  const props = {};
  const style = { setProperty: (k, v) => { props[k] = v; }, removeProperty: (k) => { delete props[k]; } };
  ctx.applyTokens(style, tokens);
  assert.deepEqual(props, { "--magpie-bg": "#1a1a1e", "--magpie-fg-2": "#b9b9c1", "--magpie-font": '"SF Pro Text", sans-serif' });
  // A token missing from a later theme falls back to page.css.
  ctx.applyTokens(style, { bg: "#f4f4f6" });
  assert.deepEqual(props, { "--magpie-bg": "#f4f4f6" });
  ctx.applyTokens(style, null);
  assert.deepEqual(props, {});
});

test("page.css takes its colors and fonts from Magpie's tokens, with Magpie's defaults", () => {
  const css = fs.readFileSync(path.join(__dirname, "page.css"), "utf8");
  for (const token of ["bg", "card", "fg", "fg-2", "muted", "faint", "line", "accent", "accent-soft", "accent-fg", "green", "red", "amber", "font", "code"]) {
    assert.match(css, new RegExp("var\\(--magpie-" + token + ", "), token);
  }
  // Magpie's default light and dark values are the fallbacks.
  assert.match(css, /--bg: var\(--magpie-bg, #f4f4f6\)/);
  assert.match(css, /--bg: var\(--magpie-bg, #1a1a1e\)/);
  assert.doesNotMatch(css, /Management Center|CPA/);
  // The quota levels keep colors of their own, full apart from high.
  const level = (name) => css.match(new RegExp("--quota-" + name + "-color: (#[0-9a-f]{6})"))[1];
  assert.notEqual(level("full"), level("high"));
  assert.equal(new Set(["full", "high", "medium", "low", "empty"].map(level)).size, 5);
});

test("a screenshot keeps the root's Magpie tokens", () => {
  assert.match(source, /var rootStyle = root\.getAttribute\("style"\)/);
  const ctx = context(["xmlAttr"]);
  assert.equal(ctx.xmlAttr('--magpie-font: "A&B", <x>'), "--magpie-font: &quot;A&amp;B&quot;, &lt;x>");
});

test("opened on its own the page asks nothing of a parent", async () => {
  const win = {};
  win.parent = win;
  const ctx = context(["inFrame", "magpieCall"], { window: win, magpie: { calls: {}, next: 0 }, SANDBOXED: true });
  assert.equal(ctx.inFrame(), false);
  await assert.rejects(ctx.magpieCall("hello"), /not in Magpie/);
});

test("a page outside a sandbox ignores the site that frames it", async () => {
  const posted = [], calls = { theme: 0 };
  const parent = { postMessage: (msg) => posted.push(msg) };
  // Magpie always frames the page sandboxed; a page from the public
  // listener framed by another site is not.
  const ctx = context(["inFrame", "magpieCall", "magpieMessage", "magpieHello"], {
    window: { parent, addEventListener: () => { throw new Error("listens"); } },
    magpie: { ready: false, theme: null, visible: true, calls: {}, next: 0 }, SANDBOXED: false,
    magpieTheme: () => calls.theme++, magpieVisible: () => calls.theme++,
  });
  assert.equal(ctx.inFrame(), false);
  ctx.magpieHello();
  ctx.magpieMessage({ source: parent, data: { magpie: 1, event: "theme", data: { dark: true, tokens: { bg: "#000" } } } });
  ctx.magpieMessage({ source: parent, data: { magpie: 1, event: "visibility", data: { visible: false } } });
  await assert.rejects(ctx.magpieCall("image.copy", { png: "blob" }), /not in Magpie/);
  assert.deepEqual(posted, []);
  assert.equal(calls.theme, 0);
  assert.equal(ctx.magpie.ready, false);
  assert.match(source, /function inFrame\(\) \{\n    if \(!SANDBOXED\) return false;/);
});

test("theme tokens take only colors and font lists that load nothing", () => {
  const ctx = context(["tokenValue"], { CSS: fakeCSS });
  vm.runInContext(pageVar("FONT_TOKENS"), ctx);
  for (const good of ["#1a1a1e", "rgb(28 28 33)", "rgba(0, 0, 0, .5)", "oklch(70% 0.1 250)", "color-mix(in srgb, #fff 20%, #000)", "white"]) {
    assert.equal(ctx.tokenValue("bg", good), good, good);
  }
  for (const bad of ["url(https://evil.example/x)", "URL(x)", "image-set(\"x.png\" 1x)", "-webkit-image-set(url(x) 1x)", "var(--x)", "env(safe-area-inset-top)",
    "attr(data-x)", "red; background: url(x)", "red}", "#fff\\", "<x>", "notacolor(1)", "#fff 1px", "", "  ", 5, null]) {
    assert.equal(ctx.tokenValue("bg", bad), "", String(bad));
  }
  assert.equal(ctx.tokenValue("font", ' -apple-system, "SF Pro Text", "Segoe UI", sans-serif '), '-apple-system, "SF Pro Text", "Segoe UI", sans-serif');
  assert.equal(ctx.tokenValue("code", 'ui-monospace, "SF Mono", Menlo, monospace'), 'ui-monospace, "SF Mono", Menlo, monospace');
  for (const bad of ["url(x.woff)", "a; color: red", "a{}", "a\\66", "var(--x)", "@import", "x".repeat(301)]) {
    assert.equal(ctx.tokenValue("font", bad), "", bad);
  }
  // Without CSS.supports no color is taken.
  ctx.CSS = undefined;
  assert.equal(ctx.tokenValue("bg", "#fff"), "");
});

test("the sandbox drops neither storage errors nor confirmations", () => {
  // Every use of localStorage tolerates the sandbox's SecurityError.
  const lines = source.split("\n");
  lines.forEach((line, i) => {
    if (!/localStorage\./.test(line) || /^\s*\/\//.test(line)) return;
    const guarded = /try \{/.test(line) || /try \{\s*$/.test(lines[i - 1]) || /try \{\s*$/.test(lines[i - 2]);
    assert.ok(guarded, "line " + (i + 1) + ": " + line.trim());
  });
  assert.doesNotMatch(source, /parentRoot|watchParent|cli-proxy|sessionStorage|document\.cookie|\balert\(|\bprompt\(/);
  // confirm() is called only where it can ask.
  assert.deepEqual(lines.filter((line) => /\bconfirm\(/.test(line) && !/^\s*\/\//.test(line)).map((line) => line.trim()), ["if (!SANDBOXED) return confirm(message);"]);

  const toasts = [];
  let now = 1000;
  const ctx = context(["confirmed"], {
    SANDBOXED: true, toast: (text) => toasts.push(text), translate: (key, arg) => key + ":" + arg,
    confirm: () => { throw new Error("no dialogs in the sandbox"); },
    Date: { now: () => now },
  });
  const button = {};
  assert.equal(ctx.confirmed(button, "Ignite?"), false);
  assert.deepEqual(toasts, ["confirm_again:Ignite?"]);
  now += 4000;
  assert.equal(ctx.confirmed(button, "Ignite?"), true);
  assert.equal(ctx.confirmed(button, "Ignite?"), false);
  now += 6000;
  assert.equal(ctx.confirmed(button, "Ignite?"), false);
  ctx.SANDBOXED = false;
  ctx.confirm = (text) => text === "Ignite?";
  assert.equal(ctx.confirmed(button, "Ignite?"), true);
});

test("Magpie's warm-up accounts are named as the page names them", () => {
  const ctx = context(["warmupAccounts"]);
  const title = (p) => ({ claude: "Claude", codex: "Codex" })[p] || p;
  const accounts = [
    { auth_index: "claude/a", provider: "claude", note: "Work\nsecond line", email: "a@example.com" },
    { auth_index: "codex/b", provider: "codex", email: "b@example.com" },
  ];
  assert.deepEqual(plain(ctx.warmupAccounts(["claude/a", "codex/b", "claude/gone", "claude/off", "", 3], accounts, { "claude/off": "Spare" }, title)), [
    { service: "Claude", name: "Work" }, { service: "Codex", name: "b@example.com" }, { service: "", name: "claude/gone" }, { service: "", name: "Spare" },
  ]);
  assert.deepEqual(plain(ctx.warmupAccounts(undefined, accounts, {}, title)), []);
  assert.deepEqual(plain(ctx.warmupAccounts(null, accounts, {}, title)), []);
});

test("enabling the page on the public listener saves a new admin key with it", () => {
  let inputs = [];
  const ctx = context(["topKey", "setPath", "buildPatch", "mcpKey", "adminKey"], {
    rawConfig: {}, status: { config: {} },
    $: () => ({ elements: inputs }),
    newMcpKey: () => "llmcp_generated", newAdminKey: () => "lladm_generated",
  });
  function patch(name, value) {
    inputs = [{ name, value, type: "checkbox", checked: value, getAttribute: () => null }];
    return JSON.parse(JSON.stringify(ctx.buildPatch(name)));
  }
  assert.deepEqual(patch("web_enabled", true), { web_enabled: true, admin_key: "lladm_generated" });
  assert.deepEqual(patch("web_enabled", false), { web_enabled: false });
  ctx.rawConfig.admin_key = "lladm_saved";
  assert.deepEqual(patch("web_enabled", true), { web_enabled: true });
});

test("generated keys are 32 random bytes in base64url after their prefix", () => {
  const ctx = context(["newSecret", "newMcpKey", "newAdminKey"], { crypto: require("node:crypto").webcrypto, Uint8Array, btoa });
  assert.match(ctx.newAdminKey(), /^lladm_[A-Za-z0-9_-]{43}$/);
  assert.match(ctx.newMcpKey(), /^llmcp_[A-Za-z0-9_-]{43}$/);
  assert.notEqual(ctx.newAdminKey(), ctx.newAdminKey());
});

test("the public listener state falls back to the MCP state", () => {
  const ctx = context(["publicState"]);
  const pub = { listen: "0.0.0.0:8318", running: true, error: "", web: true, mcp: false };
  assert.equal(ctx.publicState({ public: pub, mcp: { running: false } }), pub);
  assert.deepEqual(plain(ctx.publicState({ mcp: { enabled: true, listen: "127.0.0.1:8318", running: false, error: "bind" } })),
    { listen: "127.0.0.1:8318", running: false, error: "bind", web: null, mcp: false });
  assert.equal(ctx.publicState({}), null);
  assert.equal(ctx.publicState(null), null);
});

test("a 401 asks for the key unless the page changed the key meanwhile", async () => {
  const asked = [];
  const ctx = context(["api"], {
    key: "", replacingKey: "", PAGE_TOKEN: "", translate: (k) => k, setTimeout, clearTimeout, askForKey: (message) => asked.push(message),
    fetch: async () => ({ status: 401, ok: false, json: async () => ({ error: "unauthorized" }) }),
  });
  await assert.rejects(ctx.api("GET", "api/status"), /unauthorized/);
  assert.deepEqual(asked, [""]);
  ctx.key = "old";
  await assert.rejects(ctx.api("GET", "api/status"), /unauthorized/);
  assert.deepEqual(asked, ["", "key_invalid"]);
  ctx.fetch = async (path, opts) => {
    assert.equal(opts.headers.Authorization, "Bearer old");
    ctx.key = "new";
    return { status: 401, ok: false, json: async () => ({}) };
  };
  await assert.rejects(ctx.api("GET", "api/status"), /unauthorized/);
  assert.equal(asked.length, 2);
});

test("the key form works without form submission", () => {
  const html = fs.readFileSync(path.join(__dirname, "page.html"), "utf8");
  assert.match(html, /<button id="key-submit"[^>]+type="button"/);
  assert.match(source, /\$\("key-submit"\)\.addEventListener\("click", submitKey\)/);
  assert.match(source, /\$\("key-input"\)\.addEventListener\("keydown"/);
  // The admin key is generated, shown and copied like the MCP key.
  for (const id of ["admin-key-view", "admin-key-show", "admin-key-copy", "admin-key-new", "public-status"]) assert.match(html, new RegExp('id="' + id + '"'));
  assert.match(html, /name="web_enabled" type="checkbox"/);
});

test("API requests carry the page token only when the page has one", async () => {
  const html = fs.readFileSync(path.join(__dirname, "page.html"), "utf8");
  // The internal listener replaces this exact tag (web.PageWith).
  assert.equal(html.split('<meta name="lamplighter-page" content="">').length, 2);
  const meta = (content) => ({ querySelector: (sel) => {
    assert.equal(sel, 'meta[name="lamplighter-page"]');
    return content === null ? null : { getAttribute: () => content };
  } });
  const token = context(["pageToken"]);
  assert.equal(token.pageToken(meta("tok_123")), "tok_123");
  assert.equal(token.pageToken(meta("")), "");
  assert.equal(token.pageToken(meta(null)), "");

  const sent = [];
  const ctx = context(["api"], {
    key: "", authEpoch: 0, PAGE_TOKEN: "tok_123", translate: (k) => k, setTimeout, clearTimeout, askForKey: () => {},
    fetch: async (p, opts) => { sent.push(opts.headers); return { status: 200, ok: true, json: async () => ({}) }; },
  });
  await ctx.api("GET", "api/status");
  await ctx.api("PATCH", "api/config", { a: 1 });
  assert.equal(sent[0]["X-Lamplighter-Page"], "tok_123");
  assert.equal(sent[1]["X-Lamplighter-Page"], "tok_123");
  ctx.PAGE_TOKEN = "";
  await ctx.api("GET", "api/status");
  assert.equal("X-Lamplighter-Page" in sent[2], false);
  // Requests go out only through api(), and never on a parent's message.
  assert.equal(source.match(/\bfetch\(/g).length, 1);
  const handler = source.match(/  function magpieMessage\([^]*?\n  }/)[0];
  assert.doesNotMatch(handler, /api\(|fetch\(/);
});

// ---- Time zone and ignition settings ----

const pageHtml = () => fs.readFileSync(path.join(__dirname, "page.html"), "utf8");

function timezoneContext(rawConfig, statusConfig) {
  const input = saveNode("INPUT", { name: "timezone" });
  input.type = "text";
  input.accountDirty = undefined;
  const unsaved = { hidden: true };
  const ctx = context(["effectiveConfig", "browserTimezone", "renderTimezone", "fillInput", "getPath"], {
    rawConfig, status: { config: statusConfig || {} }, MCP_LISTEN: "127.0.0.1:8318",
    Intl: { DateTimeFormat: () => ({ resolvedOptions: () => ({ timeZone: "Asia/Shanghai" }) }) },
    document: { activeElement: null },
    $: (id) => id === "settings" ? { elements: { timezone: input } } : id === "timezone-unsaved" ? unsaved : null,
  });
  const fill = () => { ctx.fillInput(input, ctx.effectiveConfig()); ctx.renderTimezone(); };
  return { ctx, input, unsaved, fill };
}

test("without a saved time zone the field shows the browser's, marked as not saved", () => {
  const { ctx, input, unsaved, fill } = timezoneContext({}, { timezone: "" });
  fill();
  assert.equal(input.value, "Asia/Shanghai");
  assert.equal(unsaved.hidden, false);
  // The field being edited, a draft or a failed value is left alone.
  input.value = "";
  ctx.document.activeElement = input;
  ctx.renderTimezone();
  assert.equal(input.value, "");
  ctx.document.activeElement = null;
  input.settingsDirty = true;
  ctx.renderTimezone();
  assert.equal(input.value, "");
  input.settingsDirty = false;
  input.setAttribute("aria-invalid", "true");
  ctx.renderTimezone();
  assert.equal(input.value, "");
  input.removeAttribute("aria-invalid");
  // The saved name shows without the mark, whatever the status reports.
  ctx.rawConfig.timezone = "Europe/Berlin";
  fill();
  assert.equal(input.value, "Europe/Berlin");
  assert.equal(unsaved.hidden, true);
  // A browser that reports no time zone leaves the field empty and unmarked.
  const none = timezoneContext({});
  none.ctx.Intl = { DateTimeFormat: () => { throw new Error("no Intl"); } };
  none.fill();
  assert.equal(none.input.value, "");
  assert.equal(none.unsaved.hidden, true);
  // Filling the field writes nothing: the page has no save in that path.
  const render = source.match(/  function renderTimezone\([^]*?\n  }/)[0];
  assert.doesNotMatch(render, /saveField|patchConfig|api\(/);
});

test("the time zone datalist lists the browser's names, or none to type in", () => {
  const ctx = context(["timezoneOptions"]);
  ctx.Intl = { supportedValuesOf: (kind) => { assert.equal(kind, "timeZone"); return ["Asia/Shanghai", "Europe/Berlin"]; } };
  assert.deepEqual(plain(ctx.timezoneOptions()), ["Asia/Shanghai", "Europe/Berlin", "UTC"]);
  ctx.Intl = { supportedValuesOf: () => ["UTC", "Asia/Tokyo"] };
  assert.deepEqual(plain(ctx.timezoneOptions()), ["UTC", "Asia/Tokyo"]);
  ctx.Intl = {};
  assert.deepEqual(plain(ctx.timezoneOptions()), []);
  ctx.Intl = { supportedValuesOf: () => { throw new RangeError("unsupported"); } };
  assert.deepEqual(plain(ctx.timezoneOptions()), []);
  const html = pageHtml();
  assert.match(html, /<input name="timezone" type="text" list="timezone-options"/);
  assert.match(html, /<datalist id="timezone-options"><\/datalist>/);
  assert.match(source, /timezoneOptions\(\)\.forEach\(function \(name\) \{ \$\("timezone-options"\)\.appendChild\(el\("option", \{ value: name \}\)\); \}\);/);
});

function timezoneSaveContext(reply) {
  const heading = saveNode("H2");
  const section = { tagName: "SECTION", querySelector: (selector) => { assert.equal(selector, ".card-title"); return heading; } };
  const input = saveNode("INPUT", { name: "timezone" });
  input.type = "text";
  input.closest = (selector) => selector === ".settings-section" ? section : null;
  const sent = [], refilled = [];
  const ctx = stateContext(["saveField", "captureIntent", "buildPatch", "inputTop", "topKey", "setPath", "getPath", "noteEdit", "patchConfig", "keepSaved", "api", "rereadConfig"], {
    rawConfig: {}, status: { config: {} }, saveQueue: Promise.resolve(), savedTokens: [], authEpoch: 0, pendingOrder: null,
    THRESHOLDS: ["notice_threshold", "low_threshold", "critical_threshold"],
    CONFIG_API: "api/config", key: "", PAGE_TOKEN: "", askForKey: () => {}, setTimeout, clearTimeout,
    newConfigToken: () => "0123456789abcdef",
    $: () => ({ elements: [input] }),
    fetch: async (p, opts) => { sent.push(JSON.parse(opts.body)); return reply(JSON.parse(opts.body)); },
    showApplied: (say) => { say("saved", "applied"); return Promise.resolve(true); },
    refillSaved: (intent) => refilled.push(intent),
    loadConfig: async () => { Object.assign(ctx.rawConfig, { timezone: sent.at(-1).timezone }); },
  });
  vm.runInContext(pageVar("PAGE_STATE_KEYS"), ctx);
  return { ctx, heading, input, sent, refilled };
}

test("saving the filled-in time zone writes it to the config", async () => {
  const { ctx, heading, input, sent, refilled } = timezoneSaveContext(() => ({ status: 200, ok: true, json: async () => ({}) }));
  // The browser's time zone shown in the field, saved with the button.
  input.value = "Asia/Shanghai";
  ctx.saveField({ target: input });
  await ctx.saveQueue;
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(sent, [{ timezone: "Asia/Shanghai", config_token: "0123456789abcdef" }]);
  assert.equal(ctx.rawConfig.timezone, "Asia/Shanghai");
  assert.equal(heading.textContent, "applied");
  assert.equal(refilled.length, 1);
  assert.match(source, /\$\("timezone-save"\)\.addEventListener\("click", function \(\) \{ saveField\(\{ target: \$\("settings"\)\.elements\.timezone \}\); \}\);/);
});

test("saving an empty time zone writes an empty string, which leaves it unset", async () => {
  const { ctx, input, sent } = timezoneSaveContext(() => ({ status: 200, ok: true, json: async () => ({}) }));
  ctx.rawConfig.timezone = "Asia/Shanghai";
  input.value = "  ";
  ctx.saveField({ target: input });
  await ctx.saveQueue;
  await new Promise((resolve) => setImmediate(resolve));
  // internal/config treats "" as no timezone and does not reject it.
  assert.deepEqual(sent, [{ timezone: "", config_token: "0123456789abcdef" }]);
});

test("a time zone the plugin rejects shows its 400 error as a save failure", async () => {
  const error = 'unknown time zone "Mars/Olympus"';
  const { ctx, heading, input, sent } = timezoneSaveContext(() => ({ status: 400, ok: false, json: async () => ({ error }) }));
  input.value = " Mars/Olympus ";
  ctx.saveField({ target: input });
  await ctx.saveQueue;
  assert.equal(sent[0].timezone, "Mars/Olympus");
  assert.equal(ctx.rawConfig.timezone, undefined);
  assert.equal(heading.textContent, "✕ Save failed✕ timezone save failed: " + error);
  assert.equal(input.getAttribute("aria-invalid"), "true");
  assert.equal(input.value, " Mars/Olympus ");
});

test("the ignition switch shows the saved config and assumes no default", () => {
  const effective = (raw, statusEnabled) => {
    const { ctx } = timezoneContext(raw, { ignition: { enabled: statusEnabled, start_hour: 7 } });
    return plain(ctx.effectiveConfig().ignition);
  };
  assert.deepEqual(effective({ ignition: { enabled: false } }, true), { enabled: false, start_hour: 7 });
  assert.deepEqual(effective({ ignition: { enabled: true } }, false), { enabled: true, start_hour: 7 });
  // A config file without the key shows what the plugin applies.
  assert.equal(effective({}, false).enabled, false);
  assert.equal(effective({ ignition: {} }, true).enabled, true);
  const html = pageHtml();
  assert.match(html, /<input name="ignition\.enabled" type="checkbox">/);
  // The hint about the time zone and Magpie's warm-up sits by the switch.
  assert.match(html, /name="ignition\.enabled"[^\n]*\n\s*<\/div>\n\s*<p class="hint" id="ignition-enable-hint" data-i18n="ignition_enable_hint">/);
  for (const language of ["zh", "en"]) {
    const dictionary = source.match(new RegExp("\\n    " + language + ": \\{[^]*?\\n    \\}"))[0];
    for (const name of ["ignition_enable_hint", "timezone", "timezone_name", "timezone_save", "timezone_unsaved", "timezone_hint"]) {
      assert.match(dictionary, new RegExp("\\b" + name + ": \""), language + " " + name);
    }
  }
  assert.match(source, /ignition_enable_hint: "开启前先设置时区，并在 Magpie 中关闭预热，以免重复点火。错过的点火时刻不补点，等下一个时刻。"/);
});

test("no text refers to CPA settings the Magpie plugin does not have", () => {
  const html = pageHtml();
  for (const text of [source, html]) {
    assert.doesNotMatch(text, /ignition_models_hint|no_models_key|API key|模型列表 API|管理中心|Management (key|Center)|CLIProxy|lock_error/i);
  }
});

test("without a configured time zone times show in the browser's", () => {
  const translate = (key, ...args) => key + "(" + args.join("|") + ")";
  const ctx = context(["zoneSet", "offsetSeconds", "shifted", "pad", "fmtDateTime", "utcText", "timezoneText"], { translate, status: null });
  // 15:55 UTC; the browser is 8 hours ahead of UTC at that time.
  const at = Date.UTC(2026, 10, 21, 15, 55);
  const t = { getTime: () => at, getTimezoneOffset: () => -480 };
  for (const status of [{ timezone: "Local", utc_offset_seconds: 0 }, { timezone: "", utc_offset_seconds: 0 }, null]) {
    ctx.status = status;
    assert.equal(ctx.zoneSet(status), false);
    assert.equal(ctx.fmtDateTime(t), "11/21 23:55", JSON.stringify(status));
  }
  ctx.status = { timezone: "Local", utc_offset_seconds: 0 };
  assert.equal(ctx.timezoneText(), "tz_note_unset(UTC+0)");
  // A configured time zone wins over the browser's.
  ctx.status = { timezone: "UTC", utc_offset_seconds: 0 };
  assert.equal(ctx.zoneSet(ctx.status), true);
  assert.equal(ctx.fmtDateTime(t), "11/21 15:55");
  ctx.status = { timezone: "America/St_Johns", utc_offset_seconds: -12600 };
  assert.equal(ctx.fmtDateTime(t), "11/21 12:25");
  assert.equal(ctx.timezoneText(), "tz_note(America/St_Johns (UTC-3.5)|tz_config())");
  ctx.status = { timezone: "UTC+8", utc_offset_seconds: 28800 };
  assert.equal(ctx.timezoneText(), "tz_note(UTC+8|tz_config())");
  // A name the browser does not know uses the offset the status gives.
  assert.equal(ctx.fmtDateTime(t), "11/21 23:55");
  // A time across a daylight saving change shows at the offset it has
  // then: on the evening of 2026-03-07 in New York (UTC-5), a retry at
  // 07:00 the next morning, after the change to UTC-4, reads 07:00.
  ctx.status = { timezone: "America/New_York", utc_offset_seconds: -5 * 3600 };
  assert.equal(ctx.fmtDateTime(new Date(Date.UTC(2026, 2, 8, 11, 0))), "03/08 07:00");
  assert.equal(ctx.fmtDateTime(new Date(Date.UTC(2026, 2, 8, 2, 0))), "03/07 21:00");
  // The quota view says when no time zone is set and leads to the setting.
  const html = fs.readFileSync(path.join(__dirname, "page.html"), "utf8");
  assert.match(html, /<div id="view-quota">\s*<div id="zone-notice" class="notice notice-info" hidden><\/div>/);
  assert.match(source, /box\.hidden = zoneSet\(status\);/);
  assert.match(source, /showView\("settings", true\);/);
});

test("a quota group of an account with several names its service apart from the card", () => {
  const titles = { antigravity: "Antigravity", claude: "Claude", codex: "GPT" };
  const status = {
    accounts: [
      { auth_index: "1", provider: "codex", email: "a@example.com", groups: [{ key: "codex:1:gpt", label: "GPT", source_label: "GPT", windows: [{ id: "five-hour", kind: "5h", short: "5h", remaining: 50, reset: "" }] }] },
      { auth_index: "3", provider: "claude", email: "c@example.com", groups: [{ key: "claude:3:claude", label: "Claude", source_label: "Claude", windows: [{ id: "five-hour", kind: "5h", short: "5h", remaining: 40, reset: "" }] }] },
      { auth_index: "4", provider: "antigravity", groups: [
        { key: "antigravity:4:gemini", label: "Gemini", source_label: "Gemini", windows: [{ id: "five-hour", kind: "5h", short: "5h", remaining: 100, reset: "" }] },
        { key: "antigravity:4:cg", label: "Claude / GPT", source_label: "Claude / GPT", windows: [{ id: "five-hour", kind: "5h", short: "5h", remaining: 65, reset: "" }] },
      ] },
    ],
    group_order: ["GPT", "Claude", "Gemini", "Claude / GPT"],
  };
  const providerTitle = (id) => titles[id] || id;
  const ctx = context(["sharedGroups", "servicePrefix", "serviceShort", "shortPrefix", "groupName", "groupTitle", "fitName", "graphemes", "chartRows", "estimateLine", "resetTimes", "lineAt", "pooledSamples", "valueAt", "hiddenGroups", "groupHidden", "windowKind", "cycleFloor", "isReset", "accountWeight", "pooledRow", "parseTime"], {
    status, providerTitle, rawConfig: {}, chartSort: "default", historyWindow: "5h", RESET_JUMP: 5,
    gapLimit: () => 900, sampleStep: () => 300, pooled: () => [], graphemeSegmenter: undefined,
  });
  vm.runInContext(pageVar("SERVICE_SHORT"), ctx);
  assert.deepEqual(plain(ctx.sharedGroups(status.accounts)), { "antigravity:4:gemini": "antigravity", "antigravity:4:cg": "antigravity" });
  assert.equal(ctx.groupTitle("antigravity:4:cg", "Claude / GPT"), "Antigravity · Claude / GPT");
  assert.equal(ctx.groupTitle("claude:3:claude", "Claude"), "Claude");
  assert.equal(ctx.groupTitle("gone:9:x", "X"), "X");
  assert.equal(ctx.groupTitle("antigravity:4:cg", ""), "");

  const now = 1795280000;
  const series = (s, value) => ({ ...s, window: "five-hour", window_label: "5h", kind: "5h", points: [[now - 600, value], [now, value]], resets: [] });
  ctx.history = { from: new Date((now - 6 * 3600) * 1000).toISOString(), series: [
    series({ group: "codex:1:gpt", label: "GPT", source_label: "GPT", provider: "codex", auth_index: "1" }, 50),
    series({ group: "claude:3:claude", label: "Claude", source_label: "Claude", provider: "claude", auth_index: "3" }, 40),
    series({ group: "antigravity:4:gemini", label: "Gemini", source_label: "Gemini", provider: "antigravity", auth_index: "4" }, 100),
    series({ group: "antigravity:4:cg", label: "Claude / GPT", source_label: "Claude / GPT", provider: "antigravity", auth_index: "4" }, 65),
  ] };
  const rows = ctx.chartRows();
  assert.deepEqual(plain(rows.map((r) => r.name)), ["GPT", "Claude", "Antigravity · Gemini", "Antigravity · Claude / GPT"]);
  assert.deepEqual(plain(rows.map((r) => r.short)), ["", "", "AG · ", "AG · "]);
  // Pooled rows of several Antigravity accounts name the service too.
  status.accounts.push({ auth_index: "5", provider: "antigravity", groups: [
    { key: "antigravity:5:gemini", label: "Gemini#b", source_label: "Gemini", windows: [{ id: "five-hour", kind: "5h", short: "5h", remaining: 30, reset: "" }] },
    { key: "antigravity:5:cg", label: "Claude / GPT#b", source_label: "Claude / GPT", windows: [{ id: "five-hour", kind: "5h", short: "5h", remaining: 20, reset: "" }] },
  ] });
  ctx.history.series.push(series({ group: "antigravity:5:cg", label: "Claude / GPT#b", source_label: "Claude / GPT", provider: "antigravity", auth_index: "5" }, 20));
  const pooled = ctx.chartRows().filter((r) => r.children);
  assert.deepEqual(plain(pooled.map((r) => r.name)), ["Antigravity · Gemini", "Antigravity · Claude / GPT"]);
  assert.deepEqual(plain(pooled.map((r) => [r.prefix, r.short])), [["Antigravity · ", "AG · "], ["Antigravity · ", "AG · "]]);
  assert.deepEqual(plain(pooled[1].children.map((c) => c.name)), ["Antigravity · Claude / GPT", "Antigravity · Claude / GPT#b"]);

  // An account whose usage Magpie withholds gets no rows, also for samples
  // the history still has of it, and counts in no total.
  status.accounts[3] = { auth_index: "5", provider: "antigravity", usage_withheld: true, groups: [
    { key: "antigravity:5:gemini", label: "Gemini#b", source_label: "Gemini", windows: [] },
    { key: "antigravity:5:cg", label: "Claude / GPT#b", source_label: "Claude / GPT", windows: [] },
  ] };
  const without = ctx.chartRows();
  assert.deepEqual(plain(without.map((r) => r.name)), ["GPT", "Claude", "Antigravity · Gemini", "Antigravity · Claude / GPT"]);
  assert.ok(without.every((r) => !r.children && !r.inactive));
  assert.equal(without[3].last, 65);
  ctx.chartSort = "low";
  assert.deepEqual(plain(ctx.chartRows().map((r) => r.last)), [40, 50, 65, 100]);
  ctx.chartSort = "default";

  // A narrow label column uses the short form of the service, which always
  // stays in front of the group label.
  // Widths in characters here; the page measures the text.
  const chars = (text) => Array.from(text).length;
  const ag = (name, max) => ctx.fitName(name, "Antigravity · ", max, "AG · ", chars);
  assert.equal(ag("Antigravity · Claude / GPT", 30), "Antigravity · Claude / GPT");
  assert.equal(ag("Antigravity · Claude / GPT", 20), "AG · Claude / GPT");
  assert.equal(ag("Antigravity · Claude / GPT", 17), "AG · Claude / GPT");
  assert.equal(ag("Antigravity · Claude / GPT", 15), "AG · Claude / …");
  assert.equal(ag("Antigravity · Gemini", 15), "AG · Gemini");
  // The narrowest pooled row, and narrower: never the group label alone.
  assert.equal(ag("Antigravity · Claude / GPT", 10), "AG · Clau…");
  assert.equal(ag("Antigravity · Claude / GPT", 4), "AG · C…");
  for (const max of [1, 4, 8, 10, 12, 15, 16, 17]) assert.match(ag("Antigravity · Claude / GPT", max), /^AG · /, String(max));
  assert.equal(ctx.fitName("alice.long.name@example.com", "", 10, "", chars), "alice.lon…");
  // Measured widths: narrow letters fit more characters.
  const narrow = (text) => Array.from(text).reduce((w, c) => w + (/[ ·.il\/]/.test(c) ? 3 : 7), 0);
  assert.equal(ctx.fitName("Antigravity · Claude / GPT", "Antigravity · ", 106, "AG · ", narrow), "AG · Claude / GPT");
  assert.equal(ctx.fitName("Antigravity · Claude / GPT", "Antigravity · ", 80, "AG · ", narrow), "AG · Claude / …");
  assert.equal(ctx.fitName("Antigravity · Claude / GPT", "Antigravity · ", 60, "AG · ", narrow), "AG · Clau…");
  assert.equal(ctx.serviceShort("antigravity"), "AG");
  assert.equal(ctx.serviceShort("codex"), "GPT");
  assert.equal(ctx.serviceShort("claude"), "CL");

  // Events and the ignition table name it the same way.
  const events = eventContext({ status, providerTitle });
  const ev = event("ignite_ok", 0, { group: "antigravity:4:cg", label: "Claude / GPT", params: {} });
  assert.equal(events.eventParts(ev).label, "Antigravity · Claude / GPT");
  assert.equal(events.eventMasked(ev).label[0].text, "Antigravity · Claude / GPT");
  assert.match(source, /title = groupTitle\(t\.key, t\.label\)/);
});

test("time axis labels thin out to fit a narrow chart", () => {
  const ctx = context(["chartTicks", "offsetSeconds", "zoneSet", "unixDate", "fmtDay", "fmtClock", "shifted", "pad"], { status: { timezone: "UTC", utc_offset_seconds: 0 } });
  vm.runInContext("var CHAR_W = 6.6;" + pageVar("TICK_STEPS") + pageVar("TICK_LABEL_W"), ctx);
  const to = Date.UTC(2026, 10, 21, 12) / 1000;
  const geometry = (plotW, days) => ({ from: to - days * 86400, to, plotW });
  const spacing = (g) => { const t = ctx.chartTicks(g); return { gap: g.plotW * (t.list[1] - t.list[0]) / (g.to - g.from), labels: t.list.map(t.label) }; };
  // Wide: one tick a day over 8 days.
  const wide = spacing(geometry(900, 8));
  assert.equal(wide.labels.length, 8);
  // A narrow plot: every other day.
  const narrow = spacing(geometry(248, 8));
  assert.ok(narrow.gap >= 5 * 6.6 + 10, String(narrow.gap));
  assert.ok(narrow.labels.length <= 4 && narrow.labels.length >= 3, narrow.labels.join(" "));
  // Hours thin out the same way.
  const hours = spacing(geometry(248, 1));
  assert.ok(hours.gap >= 5 * 6.6 + 10);
  assert.ok(hours.labels.every((l) => /^\d\d:00$/.test(l)), hours.labels.join(" "));
});

test("the threshold label of the detail chart keeps at most one decimal", () => {
  const ctx = context(["axisPercent"]);
  assert.equal(ctx.axisPercent(20), "20%");
  assert.equal(ctx.axisPercent(12.5), "12.5%");
  assert.equal(ctx.axisPercent(12.345), "12.3%");
  assert.equal(ctx.axisPercent(33.333333), "33.3%");
  assert.match(source, /fill: cssVar\("--failure-text"\) \}, axisPercent\(low\)\)/);
});

test("links to other sites open outside the sandbox, and inside it copy their address or show it", () => {
  const html = fs.readFileSync(path.join(__dirname, "page.html"), "utf8");
  assert.doesNotMatch(html + source, /target="_blank"|target: "_blank"|raw\.githubusercontent|ghfast/);
  const made = [];
  const node = () => { const n = { attrs: {}, listeners: {}, focus: () => { focused.push(n); }, setAttribute: (k, v) => { n.attrs[k] = v; }, addEventListener: (k, f) => { n.listeners[k] = f; } }; made.push(n); return n; };
  const shown = [], copies = [], toasts = [], focused = [];
  const ctx = context(["outsideLink", "copyAddress"], { el: node, SANDBOXED: false, showAddress: (text, url) => shown.push([text, url]),
    copySelected: (url) => { copies.push(url); return ctx.copied; }, toast: (text) => toasts.push(text), translate: (key, arg) => key + ":" + arg });
  const open = ctx.outsideLink({}, "https://example.com/appeal", "copy", "copied");
  // The browser follows the link; nothing is copied.
  assert.deepEqual(open.listeners, {});
  assert.equal(open.attrs.rel, "noopener noreferrer");
  assert.equal(open.attrs.target, "_blank");
  assert.equal(open.attrs.href, "https://example.com/appeal");
  ctx.SANDBOXED = true;
  const boxed = ctx.outsideLink({}, "https://example.com/appeal", "copy", "copied");
  assert.equal(boxed.attrs.target, undefined);
  // Drawing the link copies nothing.
  assert.deepEqual(copies, []);
  let prevented = 0;
  const click = (detail) => boxed.listeners.click({ detail, preventDefault: () => { prevented++; } });
  ctx.copied = true;
  click(0);
  assert.deepEqual([copies, toasts, shown], [["https://example.com/appeal"], ["link_blocked:copied"], []]);
  // A click by key keeps the focus on the link; one by pointer shows no ring.
  assert.deepEqual(focused, [boxed]);
  click(1);
  assert.equal(focused.length, 1);
  ctx.copied = false;
  click(0);
  assert.deepEqual([toasts, shown], [["link_blocked:copied", "link_blocked:copied"], [["copy", "https://example.com/appeal"]]]);
  // The address shown keeps the focus.
  assert.equal(focused.length, 1);
  assert.equal(prevented, 3);
});

test("the logo, the name and the subtitle are one button that copies the repository's address", () => {
  const html = fs.readFileSync(path.join(__dirname, "page.html"), "utf8");
  const heading = html.match(/<h1>([^]*?)<\/h1>\s*<span id="state"[^>]*><\/span>\s*<span id="meta"/);
  assert.ok(heading, "the state, the version and the update icon stay outside the heading");
  assert.match(heading[1], /^<button type="button" class="home" id="home" title="复制 GitHub 仓库链接" data-i18n-title="repo_copy"><img class="logo" [^>]*><span>Lamplighter<\/span><span class="sub" data-i18n="app_sub">点灯人<\/span><\/button>$/);
  const css = fs.readFileSync(path.join(__dirname, "page.css"), "utf8");
  assert.match(css, /h1 \.home \{[^}]*cursor: pointer;/);
  assert.match(css, /\.home:focus-visible[^{]*\{[^}]*box-shadow: 0 0 0 3px var\(--focus-ring\)/);
  const url = "https://github.com/PosvdM/magpie-lamplighter";
  for (const SANDBOXED of [true, false]) {
    // Only the sandbox keeps links from opening, and the toast says so there.
    for (const [lang, blocked, done, text] of [["zh", "Magpie 不允许直接跳转，", "GitHub 仓库链接已复制", "复制下面的地址，在浏览器中打开 GitHub 仓库："],
      ["en", "Magpie does not allow opening links directly. ", "GitHub repository link copied", "Copy this address to open the GitHub repository in a browser:"]]) {
      const copies = [], toasts = [], shown = [], listeners = {}, copied = (SANDBOXED ? blocked : "") + done;
      let focused = 0, ok = true;
      const home = { addEventListener: (k, f) => { listeners[k] = f; }, focus: () => { focused++; } };
      const ctx = context(["setupHome", "copyAddress", "translate"], { SANDBOXED, lang, $: (id) => { assert.equal(id, "home"); return home; },
        copySelected: (u) => { copies.push(u); return ok; }, toast: (t) => toasts.push(t), showAddress: (...args) => shown.push(args) });
      vm.runInContext(pageVar("I18N") + pageVar("REPO_URL"), ctx);
      ctx.setupHome();
      assert.deepEqual(copies, []);
      listeners.click({ detail: 1 });
      assert.deepEqual([copies, toasts, shown, focused], [[url], [copied], [], 0]);
      listeners.click({ detail: 0 });
      assert.equal(focused, 1);
      ok = false;
      listeners.click({ detail: 1 });
      assert.deepEqual([toasts.length, plain(shown)], [2, [[text, url]]]);
    }
  }
});

test("copying through a selected text area reports only a copy the browser made, and leaves no area behind", () => {
  const log = [], toasts = [];
  const body = { nodes: [], appendChild: (n) => body.nodes.push(n), removeChild: (n) => body.nodes.splice(body.nodes.indexOf(n), 1) };
  const ctx = context(["copySelected", "copyText"], {
    SANDBOXED: true, translate: (key) => key, toast: (text) => toasts.push(text),
    navigator: { clipboard: { writeText: () => { throw new Error("no Clipboard API in the sandbox"); } } },
    el: (tag, attrs) => ({ tag, attrs, select() { this.selected = true; } }),
    document: { body, execCommand: (command) => { const area = body.nodes[0]; log.push([command, area.value, area.selected]); return ctx.answer(); } },
  });
  const answers = [[() => true, true], [() => false, false], [() => { throw new Error("denied"); }, false]];
  for (const [answer, want] of answers) {
    ctx.answer = answer;
    assert.equal(ctx.copySelected("https://example.com/a?b=1&c=2"), want);
    assert.deepEqual(log.pop(), ["copy", "https://example.com/a?b=1&c=2", true]);
    assert.equal(body.nodes.length, 0);
    // The copy buttons of the MCP settings say the same as before.
    ctx.copyText("key");
    assert.equal(toasts.pop(), want ? "copied" : "copy_failed_sandbox");
  }
});

test("each link says in both languages what it copied, or what its address is for", () => {
  const made = [];
  const node = () => ({ appendChild() {} });
  const ctx = context(["updateLink", "translate"], { el: node, svg: node, status: { latest_version: "9.9.9", release_url: "https://example.com/release" },
    outsideLink: (attrs, url, text, copied) => { made.push([attrs.title, url, text, copied]); return node(); } });
  vm.runInContext(pageVar("I18N"), ctx);
  ctx.lang = "zh";
  ctx.updateLink();
  const hint = "有新版本 v9.9.9，可在 Magpie 的插件页面更新";
  assert.deepEqual(made.pop(), [hint, "https://example.com/release", hint + "。复制下面的地址，可在浏览器中查看发布说明：", "发布说明链接已复制。" + hint]);
  ctx.lang = "en";
  ctx.updateLink();
  const english = "v9.9.9 is available; update it on the Plugins page of Magpie";
  assert.deepEqual(made.pop(), [english, "https://example.com/release", english + ". Copy this address to read the release notes in a browser:", "Release notes link copied. " + english]);
  const texts = (lang) => ["reset_link_copied", "reset_post_copied", "link_appeal_copied", "reset_link", "reset_post_link", "link_appeal"].map((key) => vm.runInContext("I18N." + lang + "." + key, ctx));
  assert.deepEqual(plain(texts("zh")).slice(0, 3), ["来源链接已复制", "原帖链接已复制", "申诉链接已复制"]);
  assert.deepEqual(plain(texts("en")).slice(0, 3), ["Source link copied", "Original post link copied", "Appeal link copied"]);
  for (const lang of ["zh", "en"]) assert.equal(new Set(texts(lang)).size, 6);
  // Every link gives both texts, of its own purpose.
  const calls = source.split("\n").filter((line) => /outsideLink\(\{/.test(line));
  assert.equal(calls.length, 4);
  for (const [text, copied] of [["link_release", "link_release_copied"], ["reset_link", "reset_link_copied"], ["reset_post_link", "reset_post_copied"], ["link_appeal", "link_appeal_copied"]]) {
    assert.equal(calls.filter((line) => line.includes('translate("' + text + '")') && line.includes('translate("' + copied + '"')).length, 1, text);
  }
});

// The page.css blocks outside @supports, and the declarations of a rule.
function cssParts() {
  const css = fs.readFileSync(path.join(__dirname, "page.css"), "utf8").replace(/\/\*[^]*?\*\//g, "");
  let outside = "", supports = "", i = 0;
  while (i < css.length) {
    const at = css.indexOf("@supports", i);
    if (at < 0) { outside += css.slice(i); break; }
    outside += css.slice(i, at);
    let depth = 0, j = css.indexOf("{", at);
    for (; j < css.length; j++) {
      if (css[j] === "{") depth++;
      else if (css[j] === "}" && --depth === 0) break;
    }
    supports += css.slice(at, j + 1);
    i = j + 1;
  }
  const rule = (selector) => {
    const m = outside.match(new RegExp(selector.replace(/[[\]().*"]/g, "\\$&") + "\\s*\\{([^}]*)\\}"));
    assert.ok(m, selector);
    return Object.fromEntries([...m[1].matchAll(/(--[\w-]+):\s*([^;]+);/g)].map((d) => [d[1], d[2].trim()]));
  };
  return { css, outside, supports, rule };
}

test("browsers without color-mix() get static colors, and token colors are background-color", () => {
  const { css, outside, supports, rule } = cssParts();
  // Every color-mix() is inside a @supports (color: color-mix(...)) block.
  assert.doesNotMatch(outside, /color-mix/);
  assert.match(supports, /^@supports \(color: color-mix\(in srgb, red, blue\)\)/);
  // Each variable the block mixes has a static value outside it.
  const light = rule(":root"), dark = rule(':root[data-theme="dark"]');
  for (const [, name] of supports.matchAll(/(--[\w-]+):\s*color-mix/g)) {
    if (name === "--type-bg") continue;
    assert.ok(light[name], name);
  }
  // The static values of the dark theme replace those of the light theme
  // that are fixed colors.
  for (const name of ["--bg-tertiary", "--bg-hover", "--border-primary-static", "--border-hover", "--primary-hover", "--focus-ring", "--quota-track",
    "--row-hover", "--fieldset-bg", "--seg-track", "--warning-bg", "--success-badge-bg", "--failure-badge-bg", "--amber-bg", "--success-badge-border",
    "--failure-badge-border", "--amber-border", "--chart-lane-static", "--chart-hatch-static", "--chart-select-static"]) {
    assert.ok(dark[name] && dark[name] !== light[name], name);
  }
  for (const type of ["codex", "claude", "antigravity", "kimi"]) assert.ok(light["--type-" + type + "-bg"] && dark["--type-" + type + "-bg"], type);
  // Plain colors of the theme set background-color, never the background
  // shorthand.
  assert.doesNotMatch(css, /background:\s*(var|color-mix|url)/);
  for (const [, value] of css.matchAll(/background:\s*([^;}]+)/g)) assert.match(value.trim(), /^(transparent|currentColor)$/, value);
});

// WCAG contrast of two colors, #rrggbb or rgba() over the color under it.
function rgb(c, under) {
  if (c.startsWith("#")) return [1, 3, 5].map((i) => parseInt(c.slice(i, i + 2), 16));
  const [r, g, b, a] = c.match(/[\d.]+/g).map(Number);
  const u = rgb(under);
  return [r, g, b].map((v, i) => v * a + u[i] * (1 - a));
}
function contrast(a, b) {
  const lum = (c) => { const f = c.map((v) => { v /= 255; return v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4; }); return 0.2126 * f[0] + 0.7152 * f[1] + 0.0722 * f[2]; };
  const [x, y] = [lum(a), lum(b)];
  return (Math.max(x, y) + 0.05) / (Math.min(x, y) + 0.05);
}

test("small status text reads at 4.5:1 or more in both themes", () => {
  const { rule } = cssParts();
  const light = rule(":root"), darkRule = rule(':root[data-theme="dark"]');
  const themes = {
    light: { ...light, card: "#ffffff", bg: "#f4f4f6", green: "#189a58", red: "#d64545", amber: "#b45309" },
    dark: { ...light, ...darkRule, card: "#232327", bg: "#1a1a1e", green: "#6fd99b", red: "#f28b82", amber: "#f2b544" },
  };
  for (const [name, t] of Object.entries(themes)) {
    const texts = {
      green: [t["--success-text-static"], t["--success-badge-bg"]],
      red: [t["--failure-text-static"], t["--failure-badge-bg"]],
      amber: [name === "light" ? t["--amber-text"] : t.amber, t["--amber-bg"]],
    };
    for (const [color, [text, tint]] of Object.entries(texts)) {
      for (const ground of [t.card, t.bg]) {
        assert.ok(contrast(rgb(text), rgb(ground)) >= 4.5, `${name} ${color} on ${ground}`);
        assert.ok(contrast(rgb(text), rgb(tint, ground)) >= 4.5, `${name} ${color} on its tint over ${ground}`);
      }
    }
    for (const type of ["codex", "claude", "antigravity", "kimi"]) {
      assert.ok(contrast(rgb(t["--type-" + type]), rgb(t["--type-" + type + "-bg"])) >= 4.5, `${name} ${type} badge`);
    }
  }
  // The light green, red and amber of Magpie stay for icons, lines and
  // fills; text that is small takes the text colors.
  const css = fs.readFileSync(path.join(__dirname, "page.css"), "utf8");
  assert.match(css, /--success-text: color-mix\(in srgb, var\(--green\) 62%, var\(--fg\)\)/);
  for (const selector of [".badge-success", ".source-passive", ".quota-percent.percent-empty", '.save-state[data-state="failed"]', ".event-mark.failed", ".test-result.failed"]) {
    const m = css.match(new RegExp(selector.replace(/[[\]().*"]/g, "\\$&") + "\\s*\\{([^}]*)\\}"));
    assert.ok(m, selector);
    assert.doesNotMatch(m[1], /color: var\(--(green|red|amber|error-color|viz-success|viz-failure)\)/, selector);
  }
  assert.doesNotMatch(source, /svgText\([^)]*cssVar\("--viz-(success|failure)"/);
});

test("a color the browser cannot resolve falls back to the static value", () => {
  const SENTINEL = "rgb(1, 2, 3)";
  // A browser that knows rgb() and #hex but not color-mix(): the probe keeps
  // its parent's color.
  const make = (knows) => {
    const vars = {
      "--chart-lane": "color-mix(in srgb, #ededf1 4%, transparent)", "--chart-lane-static": "rgba(237, 237, 241, 0.04)",
      "--odd": "color-mix(in srgb, red, blue)", "--fg": "#ededf1",
    };
    const node = (tag) => ({ tag, style: {}, children: [], parent: null });
    const ctx = context(["cssVar", "resolveColor"], {
      colorCache: {}, PROBE_SENTINEL: SENTINEL,
      el: (tag, attrs, children) => { const n = node(tag); (children || []).forEach((c) => { c.parent = n; n.children.push(c); }); return n; },
      document: { documentElement: { root: true }, body: { appendChild: () => {}, removeChild: () => {} } },
      getComputedStyle: (n) => n.root ? { getPropertyValue: (k) => vars[k] || "" }
        : { color: knows(n.style.color) ? "rgb(9, 9, 9)" : n.parent && n.parent.style.color },
    });
    // The style setter of an element rejects what the browser cannot parse.
    return ctx;
  };
  // Assignment taken, computed color inherited: a failure.
  let ctx = make(() => false);
  assert.equal(ctx.cssVar("--chart-lane"), "rgba(237, 237, 241, 0.04)");
  assert.equal(ctx.cssVar("--odd"), "#ededf1");
  // Resolved: the computed color.
  ctx = make((v) => /^color-mix/.test(v));
  assert.equal(ctx.cssVar("--chart-lane"), "rgb(9, 9, 9)");
  // Plain colors are returned as they are.
  assert.equal(ctx.cssVar("--fg"), "#ededf1");
  // The probe sits in a parent of the sentinel color, and an assignment the
  // browser rejects (style.color stays "") counts as a failure too.
  assert.match(source, /host\.style\.color = PROBE_SENTINEL;/);
  assert.match(source, /if \(!probe\.style\.color\) return "";/);
  assert.match(source, /return color && color !== PROBE_SENTINEL \? color : "";/);
});

test("a change of the displayed time zone redraws the chart from the loaded history", () => {
  let drawn = 0;
  const ctx = context(["zoneSet", "zoneKey", "renderZoneChange"], {
    status: { timezone: "Local", utc_offset_seconds: 0 }, history: { series: [] }, shownZone: null,
    chartPointer: false, chartBehind: false, chartCard: { contains: () => false }, document: { activeElement: null },
    renderChart: () => drawn++, timezoneText: () => "note", $: () => ({}), renderIgnitionSlots: () => slots++,
  });
  let slots = 0;
  ctx.renderZoneChange();
  assert.equal(drawn, 0);
  // The same status again: nothing to redraw.
  ctx.renderZoneChange();
  assert.equal(drawn, 0);
  // From unset to set, then another offset, then a different zone.
  ctx.status = { timezone: "Asia/Shanghai", utc_offset_seconds: 28800 };
  ctx.renderZoneChange();
  assert.equal(drawn, 1);
  ctx.status = { timezone: "Asia/Shanghai", utc_offset_seconds: 28800 };
  ctx.renderZoneChange();
  assert.equal(drawn, 1);
  ctx.status = { timezone: "America/St_Johns", utc_offset_seconds: -12600 };
  ctx.renderZoneChange();
  assert.equal(drawn, 2);
  // With the mouse on the chart the redraw waits until it leaves.
  ctx.chartPointer = true;
  ctx.status = { timezone: "", utc_offset_seconds: 0 };
  ctx.renderZoneChange();
  assert.equal(drawn, 2);
  assert.equal(ctx.chartBehind, true);
  assert.equal(ctx.zoneKey({ timezone: "Local", utc_offset_seconds: 3600 }), "browser");
  // Nothing new is fetched, and renderStatus calls it.
  assert.doesNotMatch(source.match(/  function renderZoneChange\(\) \{[^]*?\n  \}/)[0], /fetchHistory|loadHistory/);
  assert.match(source, /renderMcp\(\);\n    renderZoneChange\(\);\n    renderStale\(\);\n  \}/);
});

test("account events keep their account label, without the service in front again", () => {
  const titles = { antigravity: "Antigravity", claude: "Claude" };
  const status = { accounts: [{ auth_index: "4", provider: "antigravity", groups: [
    { key: "antigravity:4:gemini", label: "Gemini#main", source_label: "Gemini" },
    { key: "antigravity:4:cg", label: "Claude / GPT#main", source_label: "Claude / GPT" },
  ] }] };
  const ctx = eventContext({ status, providerTitle: (id) => titles[id] || id });
  // Credential events name the account and carry its first group's key.
  const credential = event("credential_invalid", 0, { group: "antigravity:4:gemini", label: "Antigravity#main", level: "error", params: { reason: "auth" } });
  assert.equal(ctx.eventParts(credential).label, "Antigravity#main");
  assert.equal(ctx.eventMasked(credential).label[0].text, "Antigravity#main");
  const restored = event("credential_restored", 0, { group: "antigravity:4:gemini", label: "Antigravity", params: { source: "query" } });
  assert.equal(ctx.eventParts(restored).label, "Antigravity");
  for (const kind of ["credential", "suspended", "rate_limited", "credential_ok"]) {
    const sent = event("notify", 0, { group: "antigravity:4:gemini", label: "Antigravity#main", params: { title: "x", notify_kind: kind } });
    assert.equal(ctx.eventParts(sent).label, "Antigravity#main", kind);
  }
  // Quota group events, and their notifications, get the service.
  assert.equal(ctx.eventParts(event("reset", 0, { group: "antigravity:4:cg", label: "Claude / GPT#main", params: { window: "five-hour", kind: "5h", label: "5h", remaining: "40" } })).label,
    "Antigravity · Claude / GPT#main");
  assert.equal(ctx.eventParts(event("notify", 0, { group: "antigravity:4:cg", label: "Claude / GPT#main", params: { title: "x", notify_kind: "quota" } })).label,
    "Antigravity · Claude / GPT#main");
  assert.equal(ctx.eventParts(event("ignite_paused", 0, { group: "antigravity:4:cg", label: "Claude / GPT#main", params: { until: "2026-11-21T08:00:00Z" } })).label,
    "Antigravity · Claude / GPT#main");
  // An account label never gets the service twice, whatever the kind.
  assert.equal(ctx.groupTitle("antigravity:4:cg", "Antigravity#main"), "Antigravity#main");
  assert.equal(ctx.groupTitle("antigravity:4:cg", "Antigravity"), "Antigravity");
});

test("a Claude account with several groups never shows Claude · Claude", () => {
  const titles = { claude: "Claude" };
  const win = (remaining) => [{ id: "five-hour", kind: "5h", short: "5h", remaining, reset: "" }];
  // Two Claude accounts, each with its main group and a Fable group.
  const status = {
    accounts: [
      { auth_index: "1", provider: "claude", email: "a@example.com", groups: [
        { key: "claude:1:main", label: "Claude#rk", source_label: "Claude", windows: win(40) },
        { key: "claude:1:fable", label: "Fable#rk", source_label: "Fable", windows: win(70) },
      ] },
      { auth_index: "2", provider: "claude", email: "b@example.com", groups: [
        { key: "claude:2:main", label: "Claude#am", source_label: "Claude", windows: win(60) },
        { key: "claude:2:fable", label: "Fable#am", source_label: "Fable", windows: win(90) },
      ] },
    ],
    group_order: ["Claude", "Fable"],
  };
  const ctx = context(["sharedGroups", "servicePrefix", "serviceShort", "shortPrefix", "groupName", "groupTitle", "chartRows", "estimateLine", "resetTimes", "lineAt", "pooledSamples", "valueAt", "hiddenGroups", "groupHidden", "windowKind", "cycleFloor", "isReset",
    "accountWeight", "pooledRow", "parseTime", "renderChartTable"], {
    status, providerTitle: (id) => titles[id] || id, rawConfig: {}, chartSort: "default", historyWindow: "5h", RESET_JUMP: 5,
    gapLimit: () => 900, sampleStep: () => 300, pooled: () => [],
  });
  vm.runInContext(pageVar("SERVICE_SHORT"), ctx);
  const now = 1795280000;
  const series = (group, label, source, auth, value) => ({ group, label, source_label: source, provider: "claude", auth_index: auth,
    window: "five-hour", window_label: "5h", kind: "5h", points: [[now - 600, value], [now, value]], resets: [] });
  ctx.history = { from: new Date((now - 6 * 3600) * 1000).toISOString(), series: [
    series("claude:1:main", "Claude#rk", "Claude", "1", 40), series("claude:1:fable", "Fable#rk", "Fable", "1", 70),
    series("claude:2:main", "Claude#am", "Claude", "2", 60), series("claude:2:fable", "Fable#am", "Fable", "2", 90),
  ] };
  const rows = ctx.chartRows();
  // The totals, the rows of their accounts and the table name the main
  // group as the service itself, and the Fable group with the service.
  assert.deepEqual(plain(rows.map((r) => [r.name, r.prefix, r.short])), [["Claude", "", ""], ["Claude · Fable", "Claude · ", "CL · "]]);
  assert.deepEqual(plain(rows[0].children.map((c) => [c.name, c.prefix])), [["Claude#rk", ""], ["Claude#am", ""]]);
  assert.deepEqual(plain(rows[1].children.map((c) => c.name)), ["Claude · Fable#rk", "Claude · Fable#am"]);
  const cells = [];
  ctx.$ = () => ({ appendChild: (tr) => cells.push(tr.children[0]) });
  ctx.clear = () => {};
  ctx.el = (tag, attrs = {}, children = []) => ({ tag, ...attrs, children });
  ctx.maskedNodes = (text) => [text];
  ctx.pct = String;
  ctx.fmtCountdown = String;
  ctx.translate = (k) => k;
  ctx.SENSITIVE = "account-sensitive";
  ctx.renderChartTable(rows);
  assert.deepEqual(plain(cells.map((td) => td.text || td.children[0])), ["Claude#rk", "Claude#am", "Claude · Fable#rk", "Claude · Fable#am"]);
  // The events and the ignition table take the same titles.
  assert.equal(ctx.groupTitle("claude:1:main", "Claude#rk"), "Claude#rk");
  assert.equal(ctx.groupTitle("claude:1:main", "Claude"), "Claude");
  assert.equal(ctx.groupTitle("claude:1:fable", "Fable#rk"), "Claude · Fable#rk");
  const all = JSON.stringify(plain(rows));
  assert.doesNotMatch(all, /Claude · Claude/);
  // Every title comes from groupName: nothing else puts the service in front.
  assert.equal(source.match(/servicePrefix\(/g).length, 2);
  assert.equal(source.match(/shortPrefix\(/g).length, 2);
});

test("a label without a length limit is cut with few measurements", () => {
  const ctx = context(["fitName", "graphemes"], { graphemeSegmenter: undefined });
  let calls = 0;
  const chars = (text) => { calls++; return Array.from(text).length; };
  const long = "Antigravity · " + "Model ".repeat(2000) + "end";
  const name = ctx.fitName(long, "Antigravity · ", 20, "AG · ", chars);
  assert.equal(name, "AG · Model Model Mo…");
  // The whole name, its short form, about log2(12000) halvings and the
  // check of the candidate: not one measurement per character.
  assert.ok(calls <= 2 + Math.ceil(Math.log2(long.length)) + 1, String(calls));
  // Too narrow even for the service: the short form and one character.
  assert.equal(ctx.fitName(long, "Antigravity · ", 2, "AG · ", chars), "AG · M…");
});

test("a cut name keeps each letter with its accent and each emoji whole", () => {
  const ctx = context(["fitName", "graphemes"], { graphemeSegmenter: undefined });
  // Widths by graphemes, as a reader counts them.
  const seen = (text) => Array.from(new Intl.Segmenter(undefined, { granularity: "grapheme" }).segment(text)).length;
  const accent = "Cafe\u0301 Cafe\u0301 Cafe\u0301", coder = "👩‍💻👩‍💻👩‍💻👩‍💻 team";
  assert.deepEqual([...ctx.graphemes("e\u0301👩‍💻x")], ["e\u0301", "👩‍💻", "x"]);
  for (let room = 2; room < 12; room++) {
    const cut = ctx.fitName(accent, "", room, "", seen);
    assert.ok(!/e…/.test(cut), cut);
    assert.ok(seen(cut) <= room, cut);
  }
  assert.equal(ctx.fitName(accent, "", 5, "", seen), "Cafe\u0301…");
  assert.equal(ctx.fitName(coder, "", 3, "", seen), "👩‍💻👩‍💻…");
  for (let room = 2; room < 10; room++) {
    const cut = ctx.fitName(coder, "", room, "", seen);
    // Never a part of the emoji, such as 👩 alone or a dangling joiner.
    for (const g of new Intl.Segmenter(undefined, { granularity: "grapheme" }).segment(cut)) assert.ok(["👩‍💻", " ", "t", "e", "a", "m", "…"].includes(g.segment), cut);
  }
  // Widths that grow with each code point, as the estimate without a
  // canvas does: a cut by code points would drop the accent ("Cafe…") or
  // keep 👩 without the rest of the emoji.
  const points = (text) => Array.from(text).length;
  assert.equal(ctx.fitName(accent, "", 5, "", points), "Caf…");
  assert.equal(ctx.fitName(coder, "", 4, "", points), "👩‍💻…");
  assert.equal(ctx.fitName(coder, "", 3, "", points), "👩‍💻…");
  // The short form of the service counts in graphemes too.
  assert.equal(ctx.fitName("Café · Claude", "Café · ", 9, "Cafe\u0301 · ", seen), "Cafe\u0301 · C…");
  assert.equal(ctx.fitName("Café · Claude", "Café · ", 10, "Cafe\u0301 · ", seen), "Cafe\u0301 · Cl…");
  // Without Intl.Segmenter: code points.
  const old = context(["graphemes"], { Intl: {}, graphemeSegmenter: undefined });
  assert.deepEqual([...old.graphemes("e\u0301👩‍💻")], ["e", "\u0301", "👩", "\u200d", "💻"]);
});

test("masking blurs the suffix of an account and leaves its service readable", () => {
  const win = (remaining) => [{ id: "five-hour", kind: "5h", short: "5h", remaining, reset: "" }];
  const status = {
    accounts: [
      { auth_index: "1", provider: "claude", title: "Claude#rk", email: "ann.rk@example.com", name: "claude-ann.json", groups: [
        { key: "claude:1:main", label: "Claude#rk", source_label: "Claude", windows: win(40) },
        { key: "claude:1:fable", label: "Fable#rk", source_label: "Fable", windows: win(70) },
      ] },
      { auth_index: "2", provider: "claude", title: "Claude#am", email: "bo.am@example.com", groups: [
        { key: "claude:2:main", label: "Claude#am", source_label: "Claude", windows: win(60) },
      ] },
    ],
    events: [{ label: "Claude#old" }],
    group_order: ["Claude", "Fable"],
  };
  const element = (tag, attrs = {}, children = []) => ({ tag, ...attrs, children });
  const ctx = context(["accountSecrets", "hasSecret", "maskedNodes", "sharedGroups", "servicePrefix", "serviceShort", "shortPrefix", "groupName",
    "chartRows", "estimateLine", "resetTimes", "lineAt", "pooledSamples", "valueAt", "hiddenGroups", "groupHidden", "windowKind", "cycleFloor", "isReset", "accountWeight", "pooledRow", "parseTime", "renderChartTable"], {
    status, SENSITIVE: "account-sensitive", el: element, document: { createTextNode: (text) => ({ text }) },
    providerList: () => [{ id: "claude", title: "Claude" }, { id: "codex", title: "GPT" }], providerTitle: (id) => ({ claude: "Claude" })[id] || id,
    rawConfig: {}, chartSort: "default", historyWindow: "5h", RESET_JUMP: 5, gapLimit: () => 900, sampleStep: () => 300, pooled: () => [],
    clear: () => {}, pct: String, fmtCountdown: String, translate: (k) => k,
  });
  vm.runInContext(pageVar("SERVICE_SHORT"), ctx);
  const now = 1795280000;
  const series = (group, label, source, auth, value) => ({ group, label, source_label: source, provider: "claude", auth_index: auth,
    window: "five-hour", window_label: "5h", kind: "5h", points: [[now - 600, value], [now, value]], resets: [] });
  ctx.history = { from: new Date((now - 6 * 3600) * 1000).toISOString(), events: [], series: [
    series("claude:1:main", "Claude#rk", "Claude", "1", 40), series("claude:1:fable", "Fable#rk", "Fable", "1", 70),
    series("claude:2:main", "Claude#am", "Claude", "2", 60),
    // A series of an account the status does not list yet.
    series("claude:9:main", "Claude#new", "Claude", "9", 10),
  ] };
  // The parts as [text, sensitive].
  const parts = (nodes) => plain(nodes.map((n) => [n.text, n.class === "account-sensitive"]));
  const secrets = ctx.accountSecrets();
  assert.ok(secrets.includes("#rk") && secrets.includes("#am") && secrets.includes("#old"), secrets.join(" "));
  assert.ok(!secrets.includes("Claude#rk") && !secrets.includes("Fable#rk"));
  assert.ok(secrets.includes("ann.rk@example.com") && secrets.includes("claude-ann.json"));
  // So does the suffix of a series whose account the status does not list.
  assert.ok(secrets.includes("#new") && !secrets.includes("Claude#new"), secrets.join(" "));
  assert.deepEqual(parts(ctx.maskedNodes("Claude#rk")), [["Claude", false], ["#rk", true]]);
  assert.deepEqual(parts(ctx.maskedNodes("Claude · Fable#rk")), [["Claude · Fable", false], ["#rk", true]]);
  assert.deepEqual(parts(ctx.maskedNodes("Claude#old")), [["Claude", false], ["#old", true]]);
  assert.deepEqual(parts(ctx.maskedNodes("Claude#new")), [["Claude", false], ["#new", true]]);
  assert.deepEqual(parts(ctx.maskedNodes("ann.rk@example.com")), [["ann.rk@example.com", true]]);
  assert.equal(ctx.hasSecret("Claude#rk"), true);
  assert.equal(ctx.hasSecret("Claude · Fable"), false);
  // The chart's table with the real maskedNodes: the service shows, the
  // suffix is blurred, also in the row of an account the status does not
  // list yet.
  const rows = ctx.chartRows();
  const cells = [];
  ctx.$ = () => ({ appendChild: (tr) => cells.push(tr.children[0]) });
  ctx.renderChartTable(rows);
  const byName = Object.fromEntries(cells.map((td) => [td.text || td.children.map((n) => n.text).join(""), td.class ? [[td.text, true]] : parts(td.children)]));
  assert.deepEqual(byName["Claude#rk"], [["Claude", false], ["#rk", true]]);
  assert.deepEqual(byName["Claude#am"], [["Claude", false], ["#am", true]]);
  assert.deepEqual(byName["Claude · Fable#rk"], [["Claude · Fable", false], ["#rk", true]]);
  assert.deepEqual(byName["Claude#new"], [["Claude", false], ["#new", true]]);
  // The detail heading masks the same way as the table.
  assert.match(source, /el\("span", \{ class: "detail-name" \}, maskedNodes\(row\.name\)\.concat\(/);
  assert.doesNotMatch(source, /orphan/);
});

test("a redraw reads the font once and sets the canvas font only when it changes", () => {
  let reads = 0, sets = 0, font = "";
  const canvas = { measureText: (text) => ({ width: text.length * (font.startsWith("600 13px") ? 8 : 6) }) };
  Object.defineProperty(canvas, "font", { get: () => font, set: (v) => { sets++; font = v; } });
  const ctx = context(["textMeasure"], {
    measureContext: null,
    document: { body: {}, createElement: () => ({ getContext: () => canvas }) },
    getComputedStyle: () => { reads++; return { fontFamily: "Inter, sans-serif" }; },
  });
  const width = ctx.textMeasure();
  for (let i = 0; i < 50; i++) width("Claude · Fable", 13, 600);
  assert.equal(width("abc", 13, 600), 24);
  assert.equal(width("abc", 11, 400), 18);
  assert.equal(reads, 1);
  assert.equal(sets, 2);
  assert.equal(font, "400 11px Inter, sans-serif");
  // Without a canvas the width is estimated per character.
  const none = context(["textMeasure"], { measureContext: false });
  assert.equal(none.textMeasure()("abcd", 10, 600), 4 * 10 * 0.54);
  // renderOverview makes one measure for all its rows.
  const overview = source.match(/  function renderOverview\([^]*?\n  \}\n/)[0];
  assert.equal(overview.match(/textMeasure\(\)/g).length, 1);
  assert.doesNotMatch(overview, /getComputedStyle/);
});

// The functions of an account's line (estimateLine) and of the totals,
// tooltips and rates that read it.
const LINE_FUNCTIONS = ["valueAt", "estimateLine", "resetTimes", "isReset", "lineAt", "pooled", "pooledAt", "pooledSamples", "rowAt",
  "readingsOf", "cycleFloor", "lineParts", "drawnRuns", "declining", "curvePoints", "straightPath", "monotonePath", "estimatedRuns", "lineEnd",
  "estimatedSpan", "runs", "counted", "ended"];
function lineContext(names = [], globals = {}) {
  return context(LINE_FUNCTIONS.concat(names), { RESET_JUMP: 5, ...globals });
}
const E_STEP = 300, E_LIMIT = 1050, E0 = 1000200;
// An account's row as chartRows builds it, and a total of such rows.
function lineRow(ctx, samples, resets = [], end = null, weight = 1, step = E_STEP, limit = E_LIMIT) {
  const points = ctx.estimateLine(samples, resets, limit, step, 0, end);
  return { weight, resets, samples, points, floor: ctx.cycleFloor(points), sampleFloor: ctx.cycleFloor(samples) };
}
function totalRow(ctx, kids, limit = E_LIMIT) {
  return { children: kids, points: ctx.pooled(kids, limit, "points"), floor: ctx.pooled(kids, limit, "floor"), sampleFloor: ctx.pooledSamples(kids) };
}
// The parts the detail chart draws a row's line in, as renderDetail
// splits one stretch of it.
function lineSplit(ctx, row, keys = [1], limit = E_LIMIT) {
  return ctx.lineParts(row.points, (t) => ctx.rowAt(row, t, limit, "points", true), keys);
}

test("an account's line runs straight across a gap, never above the first sample, and holds after the last", () => {
  const ctx = lineContext();
  // 62% at E0 and 57% 108 minutes later, with nothing in between.
  const samples = [[E0, 62, 0], [E0 + 6480, 57, 1]];
  const out = ctx.estimateLine(samples, [], E_LIMIT, E_STEP, 0, null);
  assert.equal(out[0], samples[0]);
  assert.equal(out.at(-1), samples[1]);
  const added = out.slice(1, -1);
  assert.deepEqual(plain(added.map((p) => p[0])), Array.from({ length: 21 }, (_, i) => E0 + 300 * (i + 1)));
  const straight = (t) => 62 - 5 * (t - E0) / 6480;
  added.forEach((p) => {
    assert.equal(p[5], 2);
    assert.ok(Math.abs(p[1] - straight(p[0])) < 1e-9);
    assert.deepEqual(plain(p.slice(2, 5)), [0, p[1], p[1]]);
  });
  for (let i = 1; i < out.length; i++) {
    assert.ok(out[i][1] <= out[i - 1][1]);
    assert.ok(out[i][0] - out[i - 1][0] <= E_LIMIT);
  }
  // The line is read off between its points too, also near the sample.
  assert.equal(ctx.lineAt(out, E0, E_LIMIT), samples[0]);
  const near = ctx.lineAt(out, E0 + 100, E_LIMIT);
  assert.equal(near[5], 2);
  assert.ok(Math.abs(near[1] - straight(E0 + 100)) < 1e-9);
  assert.equal(ctx.lineAt(out, E0 - 1, E_LIMIT), null);

  // A header's point above the usage API is no rise: the line stays level.
  const rising = ctx.estimateLine([[E0, 51, 0], [E0 + 4000, 53, 1]], [], E_LIMIT, E_STEP, 0, null);
  assert.ok(rising.slice(1, -1).every((p) => p[1] === 51));
  assert.equal(ctx.isReset(rising.at(-1)), false);
  // A rise of RESET_JUMP or more is a reset at an unknown time: the value
  // holds up to the sample, which starts a cycle.
  const jump = ctx.estimateLine([[E0, 10, 0], [E0 + 4000, 80, 0]], [], E_LIMIT, E_STEP, 0, null);
  assert.ok(jump.slice(1, -1).every((p) => p[1] === 10));
  assert.deepEqual(plain(jump.at(-1)), [E0 + 4000, 80, 0, 80, 80, 0, E0 + 4000]);

  // Samples closer than the limit get nothing between them.
  const dense = [[E0, 62, 0], [E0 + 900, 61, 0]];
  assert.deepEqual(plain(ctx.estimateLine(dense, [], E_LIMIT, E_STEP, 0, null)), plain(dense));
  assert.deepEqual(plain(ctx.estimateLine([], [], E_LIMIT, E_STEP, 0, E0)), []);
  // After the last sample: its value up to end, the last point.
  const tail = ctx.estimateLine([[E0, 30, 0]], [], E_LIMIT, E_STEP, 0, E0 + 3000);
  assert.deepEqual(plain(tail.at(-1)), [E0 + 3000, 30, 0, 30, 30, 2]);
  assert.ok(tail.slice(1).every((p) => p[1] === 30 && p[5] === 2));
  // A recent last sample is held as measured; without end, as for an
  // inactive window, nothing comes after the last sample.
  assert.equal(ctx.estimateLine([[E0, 30, 0]], [], E_LIMIT, E_STEP, 0, E0 + E_LIMIT).length, 1);
  assert.equal(ctx.estimateLine([[E0, 30, 0]], [], E_LIMIT, E_STEP, 0, null).length, 1);
  assert.deepEqual(plain(ctx.lineAt([[E0, 30, 0]], E0 + E_LIMIT, E_LIMIT)), [E0, 30, 0]);
  assert.equal(ctx.lineAt([[E0, 30, 0]], E0 + E_LIMIT + 1, E_LIMIT), null);

  // The sample before the range lies days before it: the estimates start
  // at from, still on the line from that sample.
  const before = [[E0 - 5 * 86400, 60, 0], [E0 + 600, 50, 0]];
  const late = ctx.estimateLine(before, [], E_LIMIT, E_STEP, E0 - E_STEP, null);
  assert.ok(late.length < 10, String(late.length));
  late.slice(1, -1).forEach((p) => {
    assert.ok(p[0] >= E0 - E_STEP);
    assert.ok(Math.abs(p[1] - (60 - 10 * (p[0] - before[0][0]) / (before[1][0] - before[0][0]))) < 1e-9);
  });
});

test("a reset counts where its plan held until its time, also where a long range buckets the samples", () => {
  const ctx = lineContext();
  assert.deepEqual(plain(ctx.resetTimes([[E0, E0 + 1200], [E0 + 600, E0 + 6000]], E0 + 1800)), []);
  assert.deepEqual(plain(ctx.resetTimes([[E0, E0 + 1200], [E0 + 1500, E0 + 19200]], E0 + 1800)), [E0 + 1200]);
  assert.deepEqual(plain(ctx.resetTimes([[E0, E0 + 1200]], E0 + 1800)), [E0 + 1200]);
  assert.deepEqual(plain(ctx.resetTimes([[E0, E0 + 1200]], E0 + 1100)), []);
  assert.deepEqual(plain(ctx.resetTimes([[E0, 0], [E0 + 60, E0 - 60]], E0 + 1800)), []);

  // 30-minute buckets: A reads 70% at 10:25, due to reset at 10:45; at
  // 10:35 the reset moves to 12:00, and the 10:55 reading of 65% replaces
  // that one in its bucket. B reads 50% at 10:50.
  const base = 1795278600, m = (minutes) => base + minutes * 60, step = 1800, limit = 6300;
  const moved = [[m(25), m(45)], [m(35), m(120)]];
  const a = lineRow(ctx, [[m(25), 70, 0], [m(55), 65, 0]], moved, m(60), 1, step, limit);
  assert.deepEqual(plain(a.points), plain(a.samples));
  // A is measured from 70% to 65%, straight between the readings.
  const v = 70 - 5 * 25 / 30;
  assert.deepEqual(plain(ctx.lineAt(a.points, m(50), limit)), [m(50), v, 0, v, v, 0]);
  const b = lineRow(ctx, [[m(50), 50, 0]], [], m(60), 1, step, limit);
  const total = totalRow(ctx, [a, b], limit);
  assert.deepEqual(plain(total.points.find((p) => p[0] === m(50))), [m(50), (v + 50) / 2, 0, 50, v, 0]);
  // Had the reset stayed at 10:45, A would be estimated from 100% then.
  const kept = lineRow(ctx, [[m(25), 70, 0], [m(55), 65, 0]], [[m(25), m(45)], [m(55), m(345)]], m(60), 1, step, limit);
  assert.ok(Math.abs(ctx.lineAt(kept.points, m(50), limit)[1] - 82.5) < 1e-9);
});

test("a reset holds the value up to its time and returns to 100%, however short the gap", () => {
  const ctx = lineContext();
  // A reset at E0 + 2050, between the grid times.
  const samples = [[E0, 10, 0], [E0 + 4200, 80, 0]];
  const out = ctx.estimateLine(samples, [[E0, E0 + 2050], [E0 + 4200, E0 + 20000]], E_LIMIT, E_STEP, 0, null);
  const at = (t) => out.find((p) => p[0] === t);
  assert.equal(at(E0 + 1800)[1], 10);
  assert.deepEqual(plain(at(E0 + 2050)), [E0 + 2050, 100, 0, 100, 100, 2, E0 + 2050]);
  assert.ok(Math.abs(at(E0 + 3000)[1] - (100 - 20 * 950 / 2150)) < 1e-9);
  assert.equal(out.at(-1), samples[1]);
  assert.equal(ctx.lineAt(out, E0 + 2049, E_LIMIT)[1], 10);
  assert.equal(ctx.lineAt(out, E0 + 2050, E_LIMIT)[1], 100);

  // Two readings closer than the limit: the reset alone; the reading is
  // measured up to it.
  const resets = [[E0, E0 + 600]];
  const short = ctx.estimateLine([[E0, 20, 0], [E0 + 900, 97, 0]], resets, E_LIMIT, E_STEP, 0, null);
  assert.deepEqual(plain(short.map((p) => p.slice(0, 2))), [[E0, 20], [E0 + 600, 100], [E0 + 900, 97]]);
  assert.deepEqual(plain(ctx.lineAt(short, E0 + 300, E_LIMIT)), [E0, 20, 0]);
  assert.deepEqual(plain(ctx.lineAt(short, E0 + 750, E_LIMIT)), [E0 + 750, 98.5, 0, 98.5, 98.5, 2]);
  // After the last sample: its value up to the reset, then 100% up to end.
  const now = E0 + 3600;
  const tail = ctx.estimateLine([[E0, 20, 0]], resets, E_LIMIT, E_STEP, 0, now);
  tail.slice(1).forEach((p) => assert.equal(p[1], p[0] < E0 + 600 ? 20 : 100));
  assert.deepEqual(plain(tail.find((p) => p[0] === E0 + 600)), [E0 + 600, 100, 0, 100, 100, 2, E0 + 600]);
  assert.ok(tail.filter((p) => p[0] > E0 + 600).every((p) => !ctx.isReset(p)));
  assert.deepEqual(plain(tail.at(-1).slice(0, 2)), [now, 100]);
  const soon = ctx.estimateLine([[E0, 20, 0]], resets, E_LIMIT, E_STEP, 0, E0 + 900);
  assert.deepEqual(plain(soon.map((p) => p.slice(0, 2))), [[E0, 20], [E0 + 600, 100], [E0 + 900, 100]]);
  // A reading taken at the reset, such as Magpie's renewal to 100%, starts
  // the cycle itself, also from 96%.
  const renewed = ctx.estimateLine([[E0, 96, 0], [E0 + 600, 100, 1]], [[E0, E0 + 600], [E0 + 600, 0]], E_LIMIT, E_STEP, 0, null);
  assert.deepEqual(plain(renewed), [[E0, 96, 0], [E0 + 600, 100, 1, 100, 100, 0, E0 + 600]]);
  // Several resets in one gap: 100% from the first to the last, then
  // straight to the next sample.
  const many = ctx.estimateLine([[E0, 30, 0], [E0 + 6000, 50, 0]], [[E0, E0 + 600], [E0 + 1200, E0 + 4800], [E0 + 6000, E0 + 30000]], E_LIMIT, E_STEP, 0, null);
  assert.deepEqual(plain(many.filter((p) => ctx.isReset(p)).map((p) => p[0])), [E0 + 600, E0 + 4800]);
  assert.equal(ctx.lineAt(many, E0 + 300, E_LIMIT)[1], 30);
  assert.equal(ctx.lineAt(many, E0 + 3000, E_LIMIT)[1], 100);
  assert.equal(ctx.lineAt(many, E0 + 5400, E_LIMIT)[1], 75);

  // A reset from 96% starts a new cycle of the band and the line.
  const high = lineRow(ctx, [[E0, 96, 0]], resets, now);
  assert.ok(high.floor.filter((p) => p[0] >= E0 + 600).every((p) => p[1] === 100));
  const split = lineSplit(ctx, high);
  assert.deepEqual(plain(split.resets), [E0 + 600]);
  // The first piece holds 96% up to the reset; that copy is no reset.
  const held = split.parts[0].at(-1);
  assert.deepEqual(plain(held.slice(0, 2)), [E0 + 600, 96]);
  assert.equal(ctx.isReset(held), false);
  assert.equal(split.parts[1][0][1], 100);
});

test("a total takes its accounts' lines and breaks where one of them resets", () => {
  const ctx = lineContext();
  const H = 3600;
  // Both accounts read 96% at E0, due to reset at E0 + 1800, and read
  // nothing since; now is E0 + 2100.
  const both = [0, 1].map(() => lineRow(ctx, [[E0, 96, 0]], [[E0, E0 + 1800]], E0 + 2100));
  const total = totalRow(ctx, both);
  assert.deepEqual(plain(total.points.map((p) => [p[0] - E0, p[1], p[5], ctx.isReset(p)])), [
    [0, 96, 0, false], [300, 96, 2, false], [600, 96, 2, false], [900, 96, 2, false], [1200, 96, 2, false], [1500, 96, 2, false],
    [1800, 100, 2, true], [2100, 100, 2, false]]);
  // The detail line breaks there rather than averaging 96 and 100, and
  // ends where it is drawn.
  const split = lineSplit(ctx, total);
  assert.deepEqual(plain(split.resets), [E0 + 1800]);
  assert.ok(split.parts[0].every((p) => p[1] === 96));
  assert.ok(ctx.declining(split.parts[1], 1).every((p) => p[1] === 100));
  assert.equal(ctx.lineEnd({ ...total, last: 96 }), 100);
  assert.equal(total.floor.find((p) => p[0] === E0 + 1800)[1], 100);

  // One account resets from 96% while the other is measured: the total
  // rises by 2 points only, and still breaks at the reset, solid.
  const every = (from, to, value) => { const out = []; for (let t = from; t <= to; t += 300) out.push([t, value, 0]); return out; };
  const a = lineRow(ctx, [[E0, 96, 0]], [[E0, E0 + 450]], E0 + 1200);
  const b = lineRow(ctx, every(E0, E0 + 1200, 50), [], E0 + 1200);
  const pair = totalRow(ctx, [a, b]);
  assert.deepEqual(plain(pair.points.map((p) => [p[0] - E0, p[1], p[5], ctx.isReset(p)])), [
    [0, 73, 0, false], [300, 73, 1, false], [450, 75, 1, true], [600, 75, 1, false], [900, 75, 1, false], [1200, 75, 1, false]]);
  assert.deepEqual(plain(lineSplit(ctx, pair).resets), [E0 + 450]);
  // The pointer does not stop at the reset, where nobody read.
  assert.deepEqual(plain(ctx.readingsOf({ ...pair }).map((p) => p[0] - E0)), [0, 300, 600, 900, 1200]);

  // An account without data for two hours, beside one measured all along:
  // it holds 51% (52% is a header's point above), and the total 75.5%, up
  // to its last estimated point; from there the line runs straight up to
  // the reading of 52%.
  const t1 = E0 + 7;
  const full = lineRow(ctx, every(t1, t1 + 4 * H, 100), [], t1 + 4 * H);
  const gapped = lineRow(ctx, every(t1, t1 + H, 51).concat([[t1 + 3 * H, 52, 1]], every(t1 + 3 * H + 300, t1 + 4 * H, 51)), [], t1 + 4 * H);
  const idle = totalRow(ctx, [full, gapped]);
  const lastEstimate = gapped.points.filter((p) => p[5] === 2).at(-1)[0];
  const gap = idle.points.filter((p) => p[0] > t1 + H && p[0] < t1 + 3 * H);
  assert.ok(gap.length > 10);
  gap.forEach((p) => {
    assert.equal(p[5], 1);
    if (p[0] <= lastEstimate) assert.equal(p[1], 75.5);
    else assert.ok(p[1] > 75.5 && p[1] < 76, String(p[1]));
  });
  idle.points.filter((p) => p[0] <= t1 + H || p[0] >= t1 + 3 * H).forEach((p) => assert.equal(p[5], 0));

  // Both accounts stop and read again two hours later: where both are
  // estimated the total is too, at their estimated points, without a gap.
  const c = lineRow(ctx, [[E0, 50, 0], [E0 + 2 * H, 40, 0]]);
  const d = lineRow(ctx, [[E0 + 600, 70, 0], [E0 + 2 * H + 300, 60, 0]]);
  const out = totalRow(ctx, [c, d]).points;
  const middle = out.filter((p) => p[0] > E0 + 600 && p[0] < E0 + 2 * H);
  assert.ok(middle.length > 15, String(middle.length));
  middle.forEach((p) => {
    assert.equal(p[5], 2);
    const vc = ctx.lineAt(c.points, p[0], E_LIMIT)[1], vd = ctx.lineAt(d.points, p[0], E_LIMIT)[1];
    assert.ok(Math.abs(p[1] - (vc + vd) / 2) < 1e-9);
    assert.deepEqual(plain([p[3], p[4]]), plain([Math.min(vc, vd), Math.max(vc, vd)]));
  });
  for (let i = 1; i < out.length; i++) assert.ok(out[i][0] - out[i - 1][0] <= E_LIMIT, String(out[i][0] - E0));
  assert.deepEqual(plain(out.find((p) => p[0] === E0)), [E0, 50, 0, 50, 50, 0]);
  assert.equal(out.find((p) => p[0] === E0 + 600)[5], 1);
  // Up to now when both have stopped: the last point is an estimate.
  const now = E0 + 3 * H;
  const tail = totalRow(ctx, [lineRow(ctx, [[E0, 50, 0]], [], now), lineRow(ctx, [[E0 + 600, 70, 0]], [], now)]);
  assert.deepEqual(plain(tail.points.at(-1)), [now, 60, 0, 50, 70, 2]);
});

// The line drawn is the line read: halfway and at the quarters between
// two points of an estimated stretch, the straight line drawn has the
// row's value (rowAt), and each point has the value at its time or just
// before it.
function assertDrawnAsRead(ctx, row, split, limit = E_LIMIT) {
  split.parts.forEach((part) => {
    part.forEach((p) => {
      const at = ctx.rowAt(row, p[0], limit), before = ctx.rowAt(row, p[0], limit, "points", true);
      assert.ok([at, before].some((q) => q && Math.abs(q[1] - p[1]) < 1e-9), String(p));
    });
    for (let i = 1; i < part.length; i++) {
      const a = part[i - 1], b = part[i];
      if (b[0] === a[0] || !(a[5] || b[5])) continue;
      [0.25, 0.5, 0.75].forEach((f) => {
        const t = a[0] + (b[0] - a[0]) * f, v = ctx.rowAt(row, t, limit)[1];
        assert.ok(Math.abs(v - (a[1] + (b[1] - a[1]) * f)) < 1e-9, (t - E0) + ": " + v + " drawn " + (a[1] + (b[1] - a[1]) * f));
      });
    }
  });
}

test("a total breaks at each account's reset, also at resets close together", () => {
  const ctx = lineContext();
  const m = (minutes) => E0 + minutes * 60;
  // A and B read 20% at 10:00; A resets at 10:05, B at 10:10, and the
  // history ends at 10:12: 20, 60, then 100.
  const a = lineRow(ctx, [[m(0), 20, 0]], [[m(0), m(5)]], m(12)), b = lineRow(ctx, [[m(0), 20, 0]], [[m(0), m(10)]], m(12));
  const total = totalRow(ctx, [a, b]);
  const split = lineSplit(ctx, total);
  assert.deepEqual(plain(split.resets), [m(5), m(10)]);
  assert.deepEqual(plain(split.parts.map((part) => part.map((p) => [(p[0] - E0) / 60, p[1]]))),
    [[[0, 20], [5, 20]], [[5, 60], [10, 60]], [[10, 100], [12, 100]]]);
  assertDrawnAsRead(ctx, total, split);
});

test("a total's estimated stretches are drawn as its values are read, up to a reset and where an account joins", () => {
  const ctx = lineContext();
  const m = (minutes) => E0 + minutes * 60;
  // A reads 30% at 10:00 and 10:05, due to reset at 10:07:30; B reads 80%
  // at 9:00 and 40% at 11:00, nothing in between, so it falls straight.
  // Before the reset the total keeps falling with B, to (30 + 57.5) / 2,
  // rather than holding its value at 10:05.
  const a = lineRow(ctx, [[m(0), 30, 0], [m(5), 30, 0]], [[m(0), m(7.5)]], m(60));
  const b = lineRow(ctx, [[m(-60), 80, 0], [m(60), 40, 0]], [], m(60));
  const total = totalRow(ctx, [a, b]);
  const split = lineSplit(ctx, total);
  assert.deepEqual(plain(split.resets), [m(7.5)]);
  const end = split.parts[0].at(-1);
  assert.equal(end[0], m(7.5));
  assert.ok(Math.abs(end[1] - 43.75) < 1e-9, String(end[1]));
  assert.ok(Math.abs(ctx.rowAt(total, m(7.5) - 1, E_LIMIT)[1] - (30 + 80 - 40 * (67.5 * 60 - 1) / 7200) / 2) < 1e-9);
  assert.equal(split.parts[1][0][1], (100 + 57.5) / 2);
  assertDrawnAsRead(ctx, total, split);

  // A has read 80% long ago and is estimated; B starts to read 20% at
  // 10:20. The total is 80% up to then and 50% from then on: the line
  // steps there rather than sloping down from the point before.
  const old = lineRow(ctx, [[m(-60), 80, 0]], [], m(60));
  const joined = lineRow(ctx, Array.from({ length: 9 }, (_, i) => [m(20 + 5 * i), 20, 0]), [], m(60));
  const pair = totalRow(ctx, [old, joined]);
  const parts = lineSplit(ctx, pair);
  assert.deepEqual(plain(parts.resets), []);
  const at20 = parts.parts[0].filter((p) => p[0] === m(20));
  assert.deepEqual(plain(at20.map((p) => [p[1], p[5]])), [[80, 2], [50, 1]]);
  assert.ok(parts.parts[0].filter((p) => p[0] < m(20)).every((p) => p[1] === 80));
  assertDrawnAsRead(ctx, pair, parts);
});

test("a reading at a reset ends the old cycle there, held rather than falling to it", () => {
  const ctx = lineContext();
  // 50% at E0, due to reset at E0 + 3600, where 40% is read.
  const row = lineRow(ctx, [[E0, 50, 0], [E0 + 3600, 40, 0]], [[E0, E0 + 3600], [E0 + 3600, E0 + 21600]]);
  assert.ok(row.points.length > 5);
  assert.ok(row.points.slice(0, -1).every((p) => p[1] === 50));
  assert.ok(ctx.isReset(row.points.at(-1)));
  assert.equal(ctx.lineAt(row.points, E0 + 3599, E_LIMIT)[1], 50);
  const split = lineSplit(ctx, row);
  assert.deepEqual(plain(split.resets), [E0 + 3600]);
  assert.deepEqual(plain(split.parts[0].at(-1).slice(0, 2)), [E0 + 3600, 50]);
  assertDrawnAsRead(ctx, row, split);
});

test("estimated stretches are drawn as they are, without the fit of the readings", () => {
  const ctx = lineContext();
  // 50% and 52% 30 minutes apart, then held for 2 minutes: the estimate
  // holds 50% and runs straight up to the reading from its last point,
  // and the line ends at the reading.
  const now = E0 + 1920;
  const row = lineRow(ctx, [[E0, 50, 0], [E0 + 1800, 52, 1]], [], now);
  const split = lineSplit(ctx, row);
  const part = split.parts[0];
  part.push([now].concat(part.at(-1).slice(1, 6)));
  const drawn = ctx.drawnRuns(part, 1, (t, v) => [t, v]);
  assert.deepEqual(plain(drawn.map((r) => [r.estimated, r.xy.map((p) => p[1])])),
    plain([[true, part.slice(0, -1).map((p) => p[1])], [false, [52, 52]]]));
  assert.deepEqual(plain(drawn[0].xy.slice(-2)), [[E0 + 1500, 50], [E0 + 1800, 52]]);
  assert.equal(ctx.lineEnd({ ...row, last: 52 }), 52);
  assertDrawnAsRead(ctx, row, split);
  // Readings are still fitted: 50 then 51 averages to 50.5.
  const fitted = ctx.drawnRuns([[E0, 50, 0], [E0 + 300, 51, 0]], 1, (t, v) => [t, v]);
  assert.deepEqual(plain(fitted[0].xy.map((p) => p[1])), [50.5, 50.5]);
});

test("a total of an idle account and one in use is straight between its points, without steps", () => {
  const ctx = lineContext();
  const m = (minutes) => E0 + minutes * 60;
  // Both read at 10:00; A, idle, reads nothing since and is estimated at
  // 60%. B reads every 5 minutes 37 seconds after A's estimated points,
  // falling by 0 to 3 points at a time. Now is 11:00.
  const now = m(60);
  const idle = lineRow(ctx, [[m(0), 60, 0]], [], now);
  const readings = [[m(0), 90, 0]].concat(Array.from({ length: 11 }, (_, i) => [m(5 * (i + 1)) + 37, 87 - 2 * i - (i % 3), 1]));
  const busy = lineRow(ctx, readings, [], now);
  const total = totalRow(ctx, [idle, busy]);
  assert.ok(total.points.length > 20, String(total.points.length));
  assert.ok(total.points.slice(1).every((p) => p[5] === 1));
  const split = lineSplit(ctx, total);
  assert.deepEqual(plain(split.resets), []);
  assert.equal(split.parts.length, 1);
  // One estimated run, straight from point to point, with no two points at
  // one time: no vertical step.
  const part = split.parts[0];
  for (let i = 1; i < part.length; i++) assert.ok(part[i][0] > part[i - 1][0], String(part[i][0] - E0));
  const drawn = ctx.drawnRuns(part, 1, (t, v) => [t, v]);
  assert.deepEqual(plain(drawn.map((r) => r.estimated)), [true]);
  assert.equal(drawn[0].d, ctx.straightPath(drawn[0].xy));
  assertDrawnAsRead(ctx, total, split);
  // The tooltip's value lies on that line all along, also just before a
  // reading of B, and at a reading it is made of the reading itself.
  for (let t = m(0) + 10; t < now; t += 10) {
    const k = part.findIndex((p) => p[0] > t), a = part[k - 1], b = part[k];
    const drawnAt = a[1] + (b[1] - a[1]) * (t - a[0]) / (b[0] - a[0]);
    assert.ok(Math.abs(ctx.rowAt(total, t, E_LIMIT)[1] - drawnAt) < 1e-9, String(t - E0));
  }
  readings.forEach((r, i) => {
    assert.equal(ctx.rowAt(busy, r[0], E_LIMIT), r);
    assert.ok(Math.abs(ctx.rowAt(total, r[0], E_LIMIT)[1] - (60 + r[1]) / 2) < 1e-9);
    if (i) assert.ok(Math.abs(ctx.rowAt(total, r[0] - 1, E_LIMIT)[1] - (60 + r[1]) / 2) < 0.01, String(r[0] - E0));
  });
  assert.deepEqual(plain(ctx.readingsOf(total).map((p) => p[0])), plain(readings.map((r) => r[0])));
});

test("estimated stretches of a line are split off and share their ends", () => {
  const ctx = lineContext();
  const pts = [[1, 80, 0, 0, 0, 0], [2, 79, 0, 0, 0, 1], [3, 78, 0, 0, 0, 1], [4, 77, 0, 0, 0, 0], [5, 76, 0, 0, 0, 0]];
  assert.deepEqual(plain(ctx.estimatedRuns(pts).map((r) => [r.estimated, r.pts.map((p) => p[0])])),
    [[true, [1, 2, 3, 4]], [false, [4, 5]]]);
  assert.deepEqual(plain(ctx.estimatedRuns([[1, 50, 0]]).map((r) => [r.estimated, r.pts.length])), [[false, 1]]);
});

test("the detail chart draws estimated quota stretches as solid lines at 0.7 opacity and leaves other dashed lines alone", () => {
  const node = (tag, attrs = {}) => ({
    tag, attrs: { ...attrs }, children: [], style: {}, hidden: false,
    appendChild(child) { this.children.push(child); return child; },
    addEventListener() {},
  });
  const find = (root, pred, out = []) => { if (pred(root)) out.push(root); (root.children || []).forEach((c) => find(c, pred, out)); return out; };
  const nodes = {};
  const ctx = lineContext(["renderDetail", "hatchPattern", "hatchRect", "dataEnd", "svgText", "svgSensitive", "maskedNodes", "hasSecret", "accountSecrets"], {
    QUANTUM: 2, CHAR_W: 6.6, LABEL_H: 15, SENSITIVE: "account-sensitive",
    status: { config: { low_threshold: 20 }, accounts: [] }, history: { events: [] },
    historyWindow: "5h", masked: false, hoverListeners: [],
    gapLimit: () => E_LIMIT, cssVar: (name) => name,
    $: (id) => (nodes[id] = nodes[id] || node("div", { id })),
    svg: (tag, attrs) => node(tag, attrs),
    el: (tag, attrs = {}, children = []) => { const n = node(tag, attrs); (children || []).filter(Boolean).forEach((c) => n.appendChild(typeof c === "string" ? { text: c } : c)); return n; },
    document: { createTextNode: (text) => ({ text }) },
    translate: (key) => key, pct: (v) => String(v), fmtDiff: (v) => String(v), fmtCountdown: () => "", fmtClock: () => "10:00", fmtDateTime: () => "10:00",
    unixDate: (t) => new Date(t * 1000), axisPercent: (v) => v + "%", maskButton: () => node("button"), snapshotButton: () => node("button"),
    chartTicks: (g) => ({ list: [g.from + 1800, g.from + 3600], label: () => "10:30" }),
    ignitionEvents: () => [],
    rowPace: () => ({
      breaks: [E0 + 1800],
      at: (t) => (t >= E0 + 1800 ? 60 : null),
      extended: (t) => (t < E0 + 1800 ? 80 : null),
    }),
    projection: (row, g) => (row.points.at(-1)[5] ? null : { t0: g.now, v0: row.last, end: g.to, out: null, left: 40, at: () => 50 }),
  });

  const render = (row, from, now, to) => {
    const head = node("div"), box = node("div");
    ctx.chartGeom = { width: 900, labelW: 100, plotW: 700, rightW: 100, from, now, to, x: (t) => 100 + ((t - from) / (to - from)) * 700 };
    runStubbed(ctx, () => ctx.renderDetail(row, head, box));
    return box;
  };
  const quotaPaths = (box) => find(box, (n) => n.tag === "path" && n.attrs.fill === "none" && n.attrs.stroke === "--text-primary" && n.attrs["stroke-width"] === 2);

  // Single account with an estimated stretch across a reset, followed by
  // measured readings up to now: estimated stretches are solid at 0.7 opacity
  // with straight geometry and reset breaks; measured stretches keep full
  // opacity; other curves and grid lines keep their dash patterns.
  const m = (minutes) => E0 + minutes * 60;
  const now = m(70);
  const single = {
    ...lineRow(ctx, [[m(0), 80, 0], [m(60), 76, 0], [m(65), 73, 0], [m(70), 70, 0]], [[m(0), m(30)]], now),
    name: "Claude", sub: "a", group: "claude:1:main", last: 70, reset: m(120),
  };
  const singleBox = render(single, m(0), now, m(120));
  const singleLines = quotaPaths(singleBox);
  const singleEst = singleLines.filter((p) => p.attrs["stroke-opacity"] === 0.7);
  const singleMeasured = singleLines.filter((p) => p.attrs["stroke-opacity"] == null);
  assert.equal(singleEst.length, 2);
  assert.equal(singleMeasured.length, 1);
  assert.ok(singleLines.every((p) => p.attrs["stroke-dasharray"] == null));
  assert.ok(singleEst.every((p) => !/C/.test(p.attrs.d)));
  assert.equal(nodes["legend-estimated"].hidden, false);

  const pacePaths = find(singleBox, (n) => n.tag === "path" && n.attrs.fill === "none" && n.attrs.stroke === "--text-tertiary" && n.attrs["stroke-width"] === 1.5);
  assert.deepEqual(pacePaths.map((p) => p.attrs["stroke-dasharray"]), ["6 4", "8 3 1.5 3"]);
  assert.ok(find(singleBox, (n) => n.tag === "line" && n.attrs.stroke === "--text-primary" && n.attrs["stroke-dasharray"] === "1 4").length === 1);
  assert.ok(find(singleBox, (n) => n.tag === "line" && n.attrs.stroke === "--text-tertiary" && n.attrs["stroke-dasharray"] === "3 3").length === 1);
  assert.ok(find(singleBox, (n) => n.tag === "line" && n.attrs.stroke === "--viz-failure" && n.attrs["stroke-dasharray"] === "4 4").length === 1);
  assert.ok(find(singleBox, (n) => n.tag === "line" && n.attrs.stroke === "--border-color" && n.attrs["stroke-dasharray"] === "2 4").length >= 2);

  // Single account with only measured readings: solid at full opacity and
  // the estimated legend stays hidden.
  const measuredOnly = {
    ...lineRow(ctx, [[m(60), 76, 0], [m(65), 73, 0], [m(70), 70, 0]], [], now),
    name: "Claude", sub: "a", group: "claude:1:main", last: 70, reset: m(120),
  };
  const measuredBox = render(measuredOnly, m(0), now, m(120));
  const measuredLines = quotaPaths(measuredBox);
  assert.equal(measuredLines.length, 1);
  assert.equal(measuredLines[0].attrs["stroke-dasharray"], undefined);
  assert.equal(measuredLines[0].attrs["stroke-opacity"], undefined);
  assert.equal(nodes["legend-estimated"].hidden, true);

  // Pooled (total) row where one account is idle (estimated) and the other
  // reports regularly: the total's estimated stretch is solid at 0.7 opacity
  // with straight geometry, and the legend is shown.
  const idle = lineRow(ctx, [[m(0), 60, 0]], [], now);
  const active = lineRow(ctx, [[m(0), 90, 0], [m(30), 80, 0], [m(35), 78, 0], [m(70), 70, 0]], [], now);
  const total = { ...totalRow(ctx, [idle, active]), name: "Claude", groups: ["claude:1:main", "claude:2:main"], last: 65, reset: m(120) };
  const totalBox = render(total, m(0), now, m(120));
  const totalLines = quotaPaths(totalBox);
  assert.ok(totalLines.length >= 1);
  assert.ok(totalLines.every((p) => p.attrs["stroke-dasharray"] == null));
  assert.ok(totalLines.some((p) => p.attrs["stroke-opacity"] === 0.7 && !/C/.test(p.attrs.d)));
  assert.ok(find(totalBox, (n) => n.tag === "path" && n.attrs.fill === "--text-secondary" && n.attrs["fill-opacity"] === 0.13).length >= 1);
  assert.equal(nodes["legend-estimated"].hidden, false);
});

test("the estimated legend swatch is a solid line at 0.7 opacity", () => {
  const { outside } = cssParts();
  const est = outside.match(/\.legend\s+\.swatch\.estimated\s*\{([^}]*)\}/);
  assert.ok(est);
  assert.match(est[1], /border-top:\s*2px solid var\(--text-primary\)/);
  assert.match(est[1], /opacity:\s*0\.7\b/);
  assert.doesNotMatch(est[1], /dashed/);
  const pace = outside.match(/\.legend\s+\.swatch\.pace\s*\{([^}]*)\}/);
  assert.ok(pace);
  assert.match(pace[1], /dashed/);
  const proj = outside.match(/\.legend\s+\.swatch\.projection\s*\{([^}]*)\}/);
  assert.ok(proj);
  assert.match(proj[1], /dotted/);
});

test("tooltips read the line as it is drawn, and the accounts add up to the total", () => {
  const ctx = lineContext();
  // 100% at E0 and 0% 30 minutes later: the tooltip follows the straight
  // line, without a step where the gap limit is passed.
  const row = lineRow(ctx, [[E0, 100, 0], [E0 + 1800, 0, 0]]);
  let previous = 100;
  for (let t = E0 + 30; t < E0 + 1800; t += 30) {
    const p = ctx.rowAt(row, t, E_LIMIT);
    assert.equal(p[5], 2);
    assert.ok(Math.abs(p[1] - (100 - 100 * (t - E0) / 1800)) < 1e-9, String(t - E0));
    assert.ok(previous - p[1] <= 100 * 30 / 1800 + 1e-9);
    previous = p[1];
  }
  assert.ok(Math.abs(ctx.rowAt(row, E0 + 1050, E_LIMIT)[1] - 41.666666666666664) < 1e-9);
  // The detail chart draws that stretch as one estimated run, straight
  // between its points, which lie on that line.
  const runs = ctx.drawnRuns(row.points, 1, (t, v) => [t, v]);
  assert.deepEqual(plain(runs.map((r) => [r.estimated, r.xy])), [[true, plain(row.points.map((p) => [p[0], p[1]]))]]);
  assert.equal(runs[0].d, ctx.straightPath(runs[0].xy));
  const detail = source.match(/  function renderDetail\([^]*?\n  \}\n/)[0];
  assert.match(detail, /drawnRuns\(part, 1, place\)/);

  // a falls from 80% to 20% in 30 minutes without a reading between, and
  // b reads 80% at E0 + 1100.
  const a = lineRow(ctx, [[E0, 80, 0], [E0 + 1800, 20, 0]]), b = lineRow(ctx, [[E0 + 1100, 80, 0]]);
  const total = totalRow(ctx, [a, b]);
  const t = E0 + 1100;
  const va = ctx.rowAt(a, t, E_LIMIT), vb = ctx.rowAt(b, t, E_LIMIT), vt = ctx.rowAt(total, t, E_LIMIT);
  assert.deepEqual(plain(va), [t, va[1], 0, va[1], va[1], 2]);
  assert.ok(Math.abs(va[1] - (80 - 60 * 1100 / 1800)) < 1e-9);
  assert.deepEqual(plain(vb), [t, 80, 0]);
  assert.ok(Math.abs(vt[1] - (va[1] + vb[1]) / 2) < 1e-9);
  assert.ok(Math.abs(vt[1] - total.points.find((p) => p[0] === t)[1]) < 1e-9);
  assert.equal(vt[5], 1);
  // a is estimated from its reading on; b's reading counts from its time
  // while recent.
  assert.ok(Math.abs(ctx.rowAt(a, E0 + 200, E_LIMIT)[1] - (80 - 60 * 200 / 1800)) < 1e-9);
  assert.deepEqual(plain(ctx.rowAt(b, t + 600, E_LIMIT)), [t, 80, 0]);
  assert.equal(ctx.rowAt(b, t - 1, E_LIMIT), null);
  assert.equal(ctx.rowAt(b, t + E_LIMIT + 1, E_LIMIT), null);
  assert.equal(ctx.rowAt(total, E0 - 1, E_LIMIT), null);
  // An inactive window has nothing after its last sample.
  assert.equal(ctx.rowAt({ ...b, inactive: true, lastAt: t }, t + 60, E_LIMIT), null);

  // A reads 20% at E0, due to reset at E0 + 600, the right end of the
  // history, where B reads 50%: A is 100% there, in its tooltip as in the
  // total.
  const end = E0 + 600;
  const A = lineRow(ctx, [[E0, 20, 0]], [[E0, end]], end), B = lineRow(ctx, [[end, 50, 0]], [], end);
  const sum = totalRow(ctx, [A, B]);
  assert.deepEqual(plain(ctx.rowAt(A, end, E_LIMIT)), [end, 100, 0, 100, 100, 2]);
  assert.deepEqual(plain(ctx.rowAt(A, end - 1, E_LIMIT)), [E0, 20, 0]);
  assert.deepEqual(plain(ctx.rowAt(sum, end, E_LIMIT)), [end, 75, 0, 50, 100, 1]);
  assert.deepEqual(plain(sum.points.at(-1)), [end, 75, 0, 50, 100, 1, end]);
  assert.equal(ctx.lineEnd({ ...sum, last: 35 }), 75);
});

test("the line ends at its estimate, such as full after a reset no reading has come in for", () => {
  const ctx = lineContext();
  const now = E0 + 7200;
  const points = ctx.estimateLine([[E0, 20, 0]], [[E0, E0 + 3600]], E_LIMIT, E_STEP, 0, now);
  assert.equal(ctx.lineEnd({ points, last: 20 }), 100);
  assert.equal(ctx.lineEnd({ points: [[E0, 20, 0]], last: 20 }), 20);
  // A total ends at its own last point where an account is estimated.
  assert.equal(ctx.lineEnd({ points: [[E0, 35, 0, 20, 50, 0], [now, 75, 0, 50, 100, 1]], last: 35 }), 75);
  assert.equal(ctx.lineEnd({ points: [], last: 57 }), 57);
});

test("the overview band looks the same where the row is estimated, and merges by level alone", () => {
  let rects = [];
  const ctx = lineContext(["drawBand", "dataEnd"], {
    quotaLevel: (v) => (v > 50 ? "high" : v > 0 ? "medium" : "empty"),
    hatchRect: () => {}, levelRect: (root, attrs, level, extra) => {
      assert.equal(attrs.height, 13);
      rects.push([attrs.x, attrs["fill-opacity"], level, extra]);
    },
  });
  const now = E0 + 3600, g = { from: E0, to: now, now, x: (t) => t - E0 };
  const every = (from, to, value) => { const out = []; for (let t = from; t <= to; t += 300) out.push([t, value, 0]); return out; };
  // 60% at E0 and 54% 30 minutes later, read every five minutes after:
  // the estimate from E0 to the reading after the gap and the readings
  // are one stretch of the same level, as opaque as a measured one.
  const row = lineRow(ctx, [[E0, 60, 0]].concat(every(E0 + 1800, now, 54)), [], now);
  assert.equal(ctx.rowAt(row, E0 + 900, E_LIMIT, "floor")[5], 2);
  ctx.drawBand({}, g, row, 0, E_LIMIT, 13);
  assert.deepEqual(plain(rects), [[0, 0.8, "high", null]]);
  // From 60% to 40% across the gap: the level changes within the
  // estimate, and the medium stretch runs on into the readings as one.
  rects = [];
  ctx.drawBand({}, g, lineRow(ctx, [[E0, 60, 0]].concat(every(E0 + 1800, now, 40)), [], now), 0, E_LIMIT, 13);
  assert.deepEqual(plain(rects.map((r) => [r[1], r[2]])), [[0.8, "high"], [0.8, "medium"]]);
  assert.ok(rects[1][0] > 0 && rects[1][0] < 1800, String(rects[1][0]));
  // An empty level estimated from its reading on keeps the opacity and
  // the stripes of an empty one (levelRect without a fourth argument).
  rects = [];
  ctx.drawBand({}, g, lineRow(ctx, [[E0, 0, 0]], [], now), 0, E_LIMIT, 13);
  assert.deepEqual(plain(rects), [[0, 0.95, "empty", null]]);
  // A total where both accounts are estimated looks the same as where
  // one is measured.
  rects = [];
  const pair = totalRow(ctx, [lineRow(ctx, every(E0, E0 + 1800, 60), [], now), lineRow(ctx, [[E0, 80, 0]], [], now)]);
  assert.equal(ctx.rowAt(pair, E0 + 2700, E_LIMIT, "floor")[5], 2);
  ctx.drawBand({}, g, pair, 0, E_LIMIT, 13);
  assert.deepEqual(plain(rects), [[0, 0.8, "high", null]]);
});

test("an empty level is striped, another level is not", () => {
  const rects = [];
  const ctx = context(["levelRect"], { cssVar: (name) => name, LEVEL_VARS: { empty: "--quota-empty-color", high: "--quota-high-color" }, svg: (tag, attrs) => attrs });
  const root = { appendChild: (attrs) => rects.push(attrs) };
  ctx.levelRect(root, { x: 0, "fill-opacity": 0.95 }, "empty");
  ctx.levelRect(root, { x: 10, "fill-opacity": 0.8 }, "high");
  assert.deepEqual(plain(rects), [
    { x: 0, "fill-opacity": 0.95, fill: "--quota-empty-color" }, { x: 0, fill: "url(#chart-hatch-empty)" },
    { x: 10, "fill-opacity": 0.8, fill: "--quota-high-color" },
  ]);
});

test("the rate of use takes the readings alone, of an account and of a total", () => {
  const ctx = lineContext(["currentRate", "recentSlope", "lineFit"], { HOLD_AFTER: 120, QUANTUM: 2, sampleStep: () => 300 });
  // 20% before a reset, then 21% and 20% after it: the estimated 100% at
  // the reset is no rise of the readings.
  const samples = [[E0, 20, 0], [E0 + 7200, 21, 0], [E0 + 7500, 20, 0]];
  const row = lineRow(ctx, samples, [[E0, E0 + 3600]], E0 + 7500);
  assert.ok(row.points.some((p) => ctx.isReset(p)));
  const current = ctx.currentRate(row, E0 + 7600);
  assert.ok(Math.abs(current.rate) < 1e-12, String(current.rate));
  assert.equal(current.held, false);

  // A reads 80% at 10:00, due to reset at 10:10, and 75% at 10:20; B falls
  // from 60% to 40% by 10:40, a reading every five minutes. The total's
  // rate is the same with A's reset as without it.
  const m = (minutes) => E0 + minutes * 60;
  const bSamples = Array.from({ length: 9 }, (_, i) => [m(5 * i), 60 - 2.5 * i, 0]);
  const pair = (resets) => totalRow(ctx, [lineRow(ctx, [[m(0), 80, 0], [m(20), 75, 0]], resets, m(40)), lineRow(ctx, bSamples, [], m(40))]);
  const reset = pair([[m(0), m(10)]]), none = pair([]);
  assert.ok(reset.points.some((p) => p[0] === m(10) && ctx.isReset(p) && p[5] === 1));
  assert.ok(reset.sampleFloor.every((p) => p.length === 3));
  assert.deepEqual(plain(reset.sampleFloor), plain(none.sampleFloor));
  const rate = ctx.currentRate(reset, m(40) + 60).rate;
  assert.equal(rate, ctx.currentRate(none, m(40) + 60).rate);
  assert.ok(rate < 0, String(rate));
});

test("weekly projections use the same rates as MCP and stop at exhaustion or reset", () => {
  const now = E0;
  const ctx = lineContext(["cycleRate", "projection"], { historyWindow: "7d", WINDOW_SECONDS: { "7d": WEEK } });
  for (const { elapsedHours, remaining, perHour } of require("../../testdata/weekly-forecast.json")) {
    const row = lineRow(ctx, [[now, remaining, 0]]);
    row.reset = now + WEEK - elapsedHours * HOUR;
    const ahead = ctx.projection(row, { now, to: row.reset }, { end: now }, E_LIMIT);
    assert.ok(Math.abs(-ctx.cycleRate(row, now) * HOUR - perHour) < 1e-12, `${elapsedHours}h, ${remaining}%`);
    assert.equal(ahead.at(now), remaining);
    const out = now + remaining / perHour * HOUR;
    if (out <= row.reset) {
      assert.ok(Math.abs(ahead.out - out) < 1e-6);
      assert.equal(ahead.left, 0);
    } else {
      assert.equal(ahead.out, null);
      assert.ok(Math.abs(ahead.left - (remaining - perHour * (168 - elapsedHours))) < 1e-9);
    }
  }
});

test("weekly rates use each account's latest reading and reset before pooling", () => {
  const now = E0;
  const ctx = lineContext(["cycleRate"], { historyWindow: "7d", WINDOW_SECONDS: { "7d": WEEK } });
  const fast = lineRow(ctx, [[now, 70, 0]], [], now, 2);
  fast.reset = now + WEEK - 12 * HOUR;
  // A rise of less than RESET_JUMP leaves the previous low in sampleFloor.
  const idle = lineRow(ctx, [[now - 600, 96, 0], [now, 100, 0]]);
  idle.reset = now + WEEK - 300;
  assert.equal(Math.abs(ctx.cycleRate(idle, now)), 0);
  const old = lineRow(ctx, [[now - 600, 50, 0]]);
  old.reset = idle.reset;
  assert.equal(ctx.cycleRate(old, now), null);
  const total = totalRow(ctx, [fast, idle, old]);
  assert.ok(Math.abs(-ctx.cycleRate(total, now) * HOUR - (2 / 3) * (40 / 28.8)) < 1e-12);
});

test("the pointer snaps to readings, and within an estimated stretch only to one close by", () => {
  const ctx = lineContext(["snapTime"], { gapLimit: () => E_LIMIT, sampleStep: () => E_STEP, SNAP_PX: 4 });
  const snap = (row, geom) => {
    Object.assign(ctx, { chartGeom: geom, snapRow: row, snapPoints: ctx.readingsOf(row) });
    return (t) => ctx.snapTime(t);
  };
  // Readings every five minutes, none for 30 minutes after E0, then
  // readings again; 10 seconds a pixel, so 40 seconds reach a reading
  // within the estimate.
  const row = lineRow(ctx, [[E0 - 600, 60, 0], [E0 - 300, 60, 0], [E0, 60, 0], [E0 + 1800, 40, 0], [E0 + 2100, 40, 0]]);
  const at = snap(row, { from: E0 - 3600, to: E0 + 7200, now: E0 + 3600, plotW: 1080 });
  assert.equal(at(E0 - 400), E0 - 300);
  assert.equal(at(E0 + 30), E0);
  assert.equal(at(E0 + 100), E0 + 100);
  assert.equal(at(E0 + 900), E0 + 900);
  assert.equal(at(E0 + 1700), E0 + 1700);
  assert.equal(at(E0 + 1780), E0 + 1800);
  assert.equal(at(E0 + 2000), E0 + 2100);
  assert.equal(at(E0 + 2500), E0 + 2100);
  // Long after the last reading, and after now, the pointer's own time.
  assert.equal(at(E0 + 3500), E0 + 3500);
  assert.equal(at(E0 + 4000), E0 + 4000);

  // 96% at E0, a reset two minutes later and 90% two minutes after it, in
  // a chart of an hour: the estimate between the reset and the reading can
  // be pointed at.
  const short = lineRow(ctx, [[E0, 96, 0], [E0 + 240, 90, 0]], [[E0, E0 + 120], [E0 + 240, E0 + 18000]]);
  const near = snap(short, { from: E0 - 3000, to: E0 + 600, now: E0 + 600, plotW: 600 });
  assert.equal(near(E0 + 60), E0);
  assert.equal(near(E0 + 150), E0 + 150);
  assert.deepEqual(plain(ctx.rowAt(short, E0 + 150, E_LIMIT)), [E0 + 150, 97.5, 0, 97.5, 97.5, 2]);
  assert.equal(near(E0 + 230), E0 + 240);

  // The same in 3 hours on 236 pixels: 4 pixels are 183 seconds, more
  // than the estimate between the reset and the reading lasts. Only a
  // quarter of the 2 minutes reaches a reading, so the middle can be
  // pointed at.
  const narrow = snap(short, { from: E0 + 600 - 10800, to: E0 + 600, now: E0 + 600, plotW: 236 });
  assert.equal(narrow(E0 + 60), E0);
  assert.equal(narrow(E0 + 125), E0 + 125);
  assert.equal(narrow(E0 + 180), E0 + 180);
  assert.equal(narrow(E0 + 215), E0 + 240);
  assert.equal(ctx.estimatedSpan(short, E0 + 180, E_LIMIT, Infinity), 120);
});

test("the end of a line has a dot only where every value is measured", () => {
  const detail = source.match(/  function renderDetail\([^]*?\n  \}\n/)[0];
  assert.match(detail, /if \(last && !last\[5\] && !ended\(row\)/);
  assert.match(source.match(/  function projection\([^]*?\n  \}\n/)[0], /if \(last\[5\]\) return null;/);
});

test("chart rows estimate their gaps up to now, an inactive window's only between its samples", () => {
  const now = 1795280100, H = 3600;
  const win = (remaining) => [{ id: "five-hour", kind: "5h", short: "5h", remaining, reset: "" }];
  const status = { accounts: [
    { auth_index: "1", provider: "claude", email: "a@example.com", groups: [{ key: "claude:1:main", label: "Claude#a", source_label: "Claude", windows: win(57) }] },
    { auth_index: "2", provider: "claude", email: "b@example.com", groups: [{ key: "claude:2:main", label: "Claude#b", source_label: "Claude", windows: win(80) }] },
    { auth_index: "3", provider: "codex", email: "c@example.com", groups: [{ key: "codex:3:main", label: "GPT", source_label: "GPT", windows: [] }] },
  ], group_order: [] };
  const ctx = context(["sharedGroups", "servicePrefix", "serviceShort", "shortPrefix", "groupName", "groupTitle", "chartRows", "estimateLine", "resetTimes", "lineAt", "pooledSamples",
    "valueAt", "pooled", "pooledAt", "hiddenGroups", "groupHidden", "windowKind", "cycleFloor", "isReset", "accountWeight", "pooledRow", "parseTime"], {
    status, providerTitle: (id) => id, rawConfig: {}, chartSort: "default", historyWindow: "5h", RESET_JUMP: 5,
    gapLimit: () => 1050, sampleStep: () => 300,
  });
  vm.runInContext(pageVar("SERVICE_SHORT"), ctx);
  const series = (group, label, source, provider, auth, points) => ({ group, label, source_label: source, provider, auth_index: auth,
    window: "five-hour", window_label: "5h", kind: "5h", points, resets: [] });
  ctx.history = { from: new Date((now - 6 * H) * 1000).toISOString(), to: new Date(now * 1000).toISOString(), series: [
    // Both Claude accounts idle for the last two hours, so the total is
    // estimated there too.
    series("claude:1:main", "Claude#a", "Claude", "claude", "1", [[now - 4 * H, 62, 0], [now - 2 * H, 57, 1]]),
    series("claude:2:main", "Claude#b", "Claude", "claude", "2", [[now - 3 * H, 80, 0], [now - 2 * H - 600, 80, 0]]),
    // GPT reports no window any more: inactive.
    series("codex:3:main", "GPT", "GPT", "codex", "3", [[now - 5 * H, 50, 0], [now - 4 * H, 40, 0]]),
  ] };
  const rows = ctx.chartRows();
  const total = rows.find((r) => r.children), gone = rows.find((r) => r.inactive);
  const a = total.children.find((c) => c.group === "claude:1:main");
  // The samples stay as they are; the points add estimates from the first
  // sample on, up to now.
  assert.deepEqual(plain(a.samples), [[now - 4 * H, 62, 0], [now - 2 * H, 57, 1]]);
  assert.equal(a.points[0][0], now - 4 * H);
  assert.deepEqual(plain(a.points.at(-1)), [now, 57, 0, 57, 57, 2]);
  assert.ok(a.points.filter((p) => p[0] > now - 4 * H && p[0] < now - 2 * H).every((p) => p[5] === 2));
  assert.equal(a.floor.length, a.points.length);
  assert.ok(a.floor.filter((p) => p[5] === 2).length > 20);
  assert.deepEqual(plain(a.sampleFloor), plain(a.samples));
  assert.equal(a.last, 57);
  // The total has estimated points where both accounts are idle, up to now.
  assert.deepEqual(plain(total.points.at(-1)), [now, (57 + 80) / 2, 0, 57, 80, 2]);
  assert.ok(total.points.some((p) => p[0] > now - 2 * H + 1050 && p[5] === 2));
  // The inactive window: estimates between its samples, nothing after.
  assert.equal(gone.points.at(-1)[0], now - 4 * H);
  assert.ok(gone.points.length > 2 && gone.points.slice(1, -1).every((p) => p[5] === 2));
  // The table counts the samples only.
  const cells = [];
  ctx.$ = () => ({ appendChild: (tr) => cells.push(tr.children.map((td) => td.text)) });
  Object.assign(ctx, { clear: () => {}, el: (tag, attrs = {}, children = []) => ({ tag, ...attrs, children }), maskedNodes: (t) => [t],
    pct: String, fmtCountdown: String, translate: (k) => k, SENSITIVE: "account-sensitive" });
  vm.runInContext(source.match(/  function renderChartTable\([^]*?\n  }/)[0], ctx);
  ctx.renderChartTable(rows);
  assert.deepEqual(plain(cells.map((c) => c[5])), ["2", "2", "2"]);
});

test("an account Magpie cannot read keeps its row in its label, out of the total", () => {
  const now = 1795280100, H = 3600;
  const win = (remaining) => [{ id: "five-hour", kind: "5h", short: "5h", remaining, reset: "" }];
  const accounts = (unread) => [
    { auth_index: "1", provider: "claude", email: "a@example.com", groups: [{ key: "claude:1:main", label: "Claude#a", source_label: "Claude", windows: win(57) }] },
    { auth_index: "2", provider: "claude", email: "b@example.com", unread,
      groups: [{ key: "claude:2:main", label: "Claude#b", source_label: "Claude", unread: true, windows: [] }] },
  ];
  const series = (group, label, auth, points) => ({ group, label, source_label: "Claude", provider: "claude", auth_index: auth,
    window: "five-hour", window_label: "5h", kind: "5h", points, resets: [] });
  const make = (status, list) => {
    const ctx = context(["sharedGroups", "servicePrefix", "serviceShort", "shortPrefix", "groupName", "groupTitle", "chartRows", "estimateLine", "resetTimes", "lineAt",
      "pooledSamples", "valueAt", "pooled", "pooledAt", "hiddenGroups", "groupHidden", "windowKind", "cycleFloor", "isReset", "accountWeight", "pooledRow", "parseTime",
      "counted", "ended", "rowAt"], {
      status, providerTitle: (id) => id, rawConfig: {}, chartSort: "default", historyWindow: "5h", RESET_JUMP: 5,
      gapLimit: () => 1050, sampleStep: () => 300,
    });
    vm.runInContext(pageVar("SERVICE_SHORT"), ctx);
    ctx.history = { from: new Date((now - 6 * H) * 1000).toISOString(), to: new Date(now * 1000).toISOString(), series: list };
    return ctx;
  };
  const both = [series("claude:1:main", "Claude#a", "1", [[now - 4 * H, 62, 0], [now - 600, 57, 0]]),
    series("claude:2:main", "Claude#b", "2", [[now - 5 * H, 80, 0], [now - 3 * H, 40, 0]])];
  const ctx = make({ accounts: accounts("sign_in"), group_order: [] }, both);
  const rows = ctx.chartRows();
  assert.equal(rows.length, 1);
  const total = rows[0], b = total.children.find((c) => c.group === "claude:2:main");
  // Both accounts are under the label, the unread one with its name; the
  // total is the readable account alone.
  assert.deepEqual(plain(total.children.map((c) => [c.group, !!c.inactive, c.unread])),
    [["claude:1:main", false, ""], ["claude:2:main", false, "sign_in"]]);
  assert.equal(b.name, "Claude#b");
  assert.deepEqual(plain(total.counted.map((c) => c.group)), ["claude:1:main"]);
  assert.equal(total.last, 57);
  assert.equal(ctx.ended(b), true);
  assert.equal(ctx.rowAt(b, now - 3 * H + 60, 1050), null);
  assert.equal(ctx.rowAt(total, now - 600, 1050)[1], 57);

  // Alone in its label, the account has its own row, still not inactive.
  const alone = make({ accounts: accounts("unreadable").slice(1), group_order: [] }, both.slice(1)).chartRows();
  assert.deepEqual(plain(alone.map((r) => [r.group, !!r.inactive, r.unread, !!r.children])), [["claude:2:main", false, "unreadable", false]]);
  // Without its history in the range it is still listed: the history
  // gives its series with the sample before the range within a day, or
  // without points.
  const lead = make({ accounts: accounts("unreadable").slice(1), group_order: [] },
    [series("claude:2:main", "Claude#b", "2", [[now - 20 * H, 80, 0]])]).chartRows();
  assert.deepEqual(plain(lead.map((r) => [r.group, r.unread, r.last])), [["claude:2:main", "unreadable", 80]]);
  const none = make({ accounts: accounts("unreadable").slice(1), group_order: [] }, [series("claude:2:main", "Claude#b", "2", [])]).chartRows();
  assert.deepEqual(plain(none.map((r) => [r.group, r.unread, r.last, r.lastAt])), [["claude:2:main", "unreadable", null, null]]);
  // An empty series of a readable window that no longer shows is not.
  assert.equal(make({ accounts: accounts("unreadable").slice(0, 1), group_order: [] },
    [both[0], series("claude:1:other", "Claude#a", "1", [])]).chartRows().length, 1);

  // With the other account, it stays in the total without samples.
  const pair = make({ accounts: accounts("sign_in"), group_order: [] }, [both[0], series("claude:2:main", "Claude#b", "2", [])]).chartRows();
  assert.equal(pair.length, 1);
  assert.deepEqual(plain(pair[0].children.map((c) => [c.group, c.unread])), [["claude:1:main", ""], ["claude:2:main", "sign_in"]]);
  assert.deepEqual(plain(pair[0].counted.map((c) => c.group)), ["claude:1:main"]);

  // Neither account can be read: one total of both, without a value.
  const unreadBoth = accounts("sign_in");
  unreadBoth[0].unread = "sign_in";
  Object.assign(unreadBoth[0].groups[0], { unread: true, windows: [] });
  const ctx2 = make({ accounts: unreadBoth, group_order: [] }, [series("claude:1:main", "Claude#a", "1", [[now - 20 * H, 62, 0]]), series("claude:2:main", "Claude#b", "2", [])]);
  const pooledBoth = ctx2.chartRows();
  assert.equal(pooledBoth.length, 1);
  const t = pooledBoth[0];
  assert.deepEqual(plain([t.unread, t.last, t.lastAt, t.counted.length, t.children.map((c) => c.group), t.name]),
    ["sign_in", null, now - 20 * H, 0, ["claude:1:main", "claude:2:main"], "Claude"]);
  assert.equal(ctx2.ended(t), true);
  assert.equal(ctx2.rowAt(t, now - 60, 1050), null);
});

// ---- Page state kept in the config ----

const STATE_RANGES = {
  "5h": [["1h"], ["3h"], ["6h"], ["12h"], ["24h"], ["26h"]],
  "7d": [["24h"], ["4d"], ["8d"], ["15d"], ["1mo"], ["36d"]],
};
const stateFunctions = ["writePageState", "sendPageState", "forgetStores", "readOldMask", "restorePageState", "rememberChart", "rememberExpanded",
  "currentChartView", "saveChartFilters", "expandedGroups", "saveChartExpanded", "saveChartSwitch", "rangeFor", "restoreChartState"];

// The page state functions with a settings form of two switches and a
// config endpoint that records each PATCH and answers when told to.
function pageStateContext(switches = {}, globals = {}) {
  const writes = [], results = [], pressed = {}, pending = [];
  const form = {
    remember_chart_filters: { name: "remember_chart_filters", checked: !!switches.filters },
    remember_chart_expanded: { name: "remember_chart_expanded", checked: !!switches.expanded },
  };
  const ctx = context(stateFunctions, {
    RANGES: STATE_RANGES, DEFAULT_RANGE: { "5h": "6h", "7d": "8d" },
    rawConfig: {}, chartWindow: "5h", range: "6h", chartSort: "default", chartExpanded: {}, chartView: null,
    pageStateReady: false, chartRestored: false, pageStateWrites: {}, pageStateFailed: {},
    masked: false, showFiveHourResets: false,
    $: (id) => { assert.equal(id, "settings"); return { elements: form }; },
    windowKinds: () => ["5h", "7d"],
    pressSegment: (id, value) => { pressed[id] = value; },
    renderRangeButtons: () => { pressed.ranges = ctx.range; },
    setMasked: (on) => { ctx.masked = on; },
    translate: (key) => key,
    saveHost: () => ({}),
    claimState: (host, input) => (state) => { results.push(input.name + ":" + state); return true; },
    pageStateSaved: (group, err, switched) => { if (err) results.push(group + ":" + err.message + (switched ? ":switch" : "")); },
    patchConfig: (patch) => {
      writes.push(plain(patch));
      if (!ctx.hold) return Promise.resolve("");
      return new Promise((resolve, reject) => pending.push({ resolve, reject }));
    },
    ...globals,
  });
  // As the script loads.
  vm.runInContext(pageVar("OLD_MASK_STORE") + pageVar("OLD_STORES") + pageVar("oldMask"), ctx);
  return { ctx, form, writes, results, pressed, pending };
}
const settle = () => new Promise(setImmediate);

test("a chart switch saves with its state in one patch, and turning it off deletes both", async () => {
  const { ctx, form, writes, results } = pageStateContext();
  ctx.restoreChartState({});
  // Off: changes are not saved.
  ctx.chartWindow = "7d"; ctx.range = "15d"; ctx.saveChartFilters();
  assert.equal(writes.length, 0);
  form.remember_chart_filters.checked = true;
  ctx.saveChartSwitch(form.remember_chart_filters);
  await settle();
  assert.deepEqual(writes, [{ remember_chart_filters: true, chart_view: { window: "7d", sort: "default", ranges: { "7d": "15d" } } }]);
  assert.deepEqual(results, ["remember_chart_filters:saved"]);
  ctx.chartSort = "low"; ctx.saveChartFilters();
  await settle();
  assert.deepEqual(writes.at(-1), { chart_view: { window: "7d", sort: "low", ranges: { "7d": "15d" } } });
  form.remember_chart_filters.checked = false;
  ctx.saveChartSwitch(form.remember_chart_filters);
  await settle();
  assert.deepEqual(writes.at(-1), { remember_chart_filters: null, chart_view: null });
  form.remember_chart_expanded.checked = true;
  ctx.chartExpanded["group:claude|Claude"] = true;
  ctx.saveChartSwitch(form.remember_chart_expanded);
  form.remember_chart_expanded.checked = false;
  ctx.hold = false;
  await settle();
  ctx.saveChartSwitch(form.remember_chart_expanded);
  await settle();
  assert.deepEqual(writes.slice(-2), [{ remember_chart_expanded: true, chart_expanded: ["claude|Claude"] }, { remember_chart_expanded: null, chart_expanded: null }]);
  // The settings save leaves the switches to saveChartSwitch.
  assert.match(source, /if \(!top \|\| top === "remember_chart_filters" \|\| top === "remember_chart_expanded"\) return;/);
});

test("switch and state changes queue in order: one write at a time, later values winning", async () => {
  const { ctx, form, writes, pending, results } = pageStateContext({ filters: true });
  ctx.restoreChartState({ remember_chart_filters: true });
  ctx.hold = true;
  for (const r of ["1h", "3h", "12h", "24h"]) { ctx.range = r; ctx.saveChartFilters(); }
  assert.equal(writes.length, 1, "one write is under way");
  pending.shift().resolve("");
  await settle();
  assert.equal(writes.length, 2, "the waiting values collapse into the last one");
  assert.equal(writes[1].chart_view.ranges["5h"], "24h");
  // Turning the switch off while a write is under way deletes both last,
  // and a change made after that is not saved.
  form.remember_chart_filters.checked = false;
  ctx.saveChartSwitch(form.remember_chart_filters);
  ctx.range = "1h"; ctx.saveChartFilters();
  pending.shift().reject(new Error("offline"));
  await settle();
  assert.deepEqual(writes.at(-1), { remember_chart_filters: null, chart_view: null });
  pending.shift().resolve("");
  await settle();
  assert.equal(writes.length, 3);
  assert.deepEqual(results, ["chart_view:offline", "remember_chart_filters:saved"]);
  assert.equal(ctx.pageStateWrites.chart_view.running, null);
  // On again while a state write waits: the switch and the newest state go
  // in one patch.
  form.remember_chart_filters.checked = true;
  ctx.saveChartSwitch(form.remember_chart_filters);
  ctx.chartSort = "low"; ctx.saveChartFilters();
  ctx.range = "3h"; ctx.saveChartFilters();
  pending.shift().resolve("");
  await settle();
  assert.deepEqual(writes.at(-1), { chart_view: { window: "5h", sort: "low", ranges: { "5h": "3h" } } });
  assert.deepEqual(writes.at(-2), { remember_chart_filters: true, chart_view: { window: "5h", sort: "default", ranges: { "5h": "1h" } } });
});

test("the chart state is restored from the first valid config, switches included", () => {
  const view = { window: "7d", sort: "low", ranges: { "5h": "12h", "7d": "15d" } };
  const { ctx, form, pressed, writes } = pageStateContext();
  // The form was filled from a newer config; the restore follows its own.
  ctx.rawConfig = { remember_chart_filters: false };
  ctx.restoreChartState({ remember_chart_filters: true, chart_view: view, remember_chart_expanded: true, chart_expanded: ["claude|Claude"] });
  assert.equal(form.remember_chart_filters.checked, true);
  assert.equal(form.remember_chart_expanded.checked, true);
  assert.equal(ctx.chartWindow, "7d");
  assert.equal(ctx.chartSort, "low");
  assert.equal(ctx.range, "15d");
  assert.equal(ctx.rangeFor("5h"), "12h");
  assert.deepEqual(pressed, { "window-buttons": "7d", "sort-buttons": "low", ranges: "15d" });
  assert.deepEqual(plain(ctx.chartExpanded), { "group:claude|Claude": true });
  assert.equal(writes.length, 0, "restoring writes nothing");
  // Only once.
  ctx.restoreChartState({ remember_chart_filters: true, chart_view: { window: "5h" } });
  assert.equal(ctx.chartWindow, "7d");
});

test("a saved chart choice that is not offered falls back to the defaults", () => {
  const { ctx } = pageStateContext();
  ctx.restoreChartState({ remember_chart_filters: true, chart_view: { window: "30d", sort: "random", ranges: { "5h": "8d", "7d": 3 } } });
  assert.equal(ctx.chartWindow, "5h");
  assert.equal(ctx.chartSort, "default");
  assert.equal(ctx.range, "6h");
  assert.equal(ctx.rangeFor("7d"), "8d");
  // With the switch off the saved choice is ignored.
  const off = pageStateContext();
  off.ctx.restoreChartState({ chart_view: { window: "7d", sort: "low", ranges: { "7d": "15d" } }, chart_expanded: ["claude|Claude"] });
  assert.equal(off.ctx.chartWindow, "5h");
  assert.equal(off.ctx.rangeFor("7d"), "8d");
  assert.deepEqual(plain(off.ctx.chartExpanded), {});
});

test("a saved window that only the history still has is restored once its history is read, or falls back", async () => {
  const now = Date.now() / 1000;
  // With samples in the range, without, and when the history cannot be read
  // in LOAD_TIMEOUT; for 7d with accounts that report 5h, and for 5h, the
  // window the chart starts with, with accounts that report 7d.
  for (const [saved, answer, want, wantRange] of [["7d", "samples", "7d", "15d"], ["7d", "empty", "5h", "12h"], ["7d", "failed", "5h", "12h"],
    ["5h", "samples", "5h", "12h"], ["5h", "empty", "7d", "15d"], ["5h", "failed", "7d", "15d"]]) {
    const other = saved === "7d" ? "5h" : "7d";
    const requested = [], timeouts = [];
    const { ctx, pressed } = pageStateContext({ filters: true }, {
      status: { accounts: [{ groups: [{ windows: [{ kind: other }] }] }] },
      historyCache: {}, historyPending: {}, historySeq: 0, historyGen: 0, API: "api", pendingOrder: null, LOAD_TIMEOUT: 15000,
      $: (id) => id === "settings" ? { elements: { remember_chart_filters: { checked: true }, remember_chart_expanded: { checked: false } } }
        : { querySelectorAll: () => [] },
      api: async (method, p, body, timeout) => {
        requested.push(p);
        timeouts.push(timeout);
        if (answer === "failed") throw new Error("request_timed_out");
        const from = new Date((now - 15 * 86400) * 1000).toISOString();
        return { from, series: answer === "samples" ? [{ kind: saved, points: [[now - 600, 50]] }] : [] };
      },
    });
    for (const name of ["windowKinds", "bareGroups", "recentSamples", "hiddenGroups", "groupHidden", "windowKind", "historyKey", "fetchHistory", "renderWindowButtons"]) {
      vm.runInContext(source.match(new RegExp("  function " + name + "\\([^]*?\\n  }"))[0], ctx);
    }
    const restored = ctx.restoreChartState({ remember_chart_filters: true, chart_view: { window: saved, sort: "low", ranges: { "7d": "15d", "5h": "12h" } } });
    // Nothing is drawn until the window is chosen; the sort is restored at once.
    assert.ok(restored && typeof restored.then === "function");
    assert.equal(ctx.chartSort, "low");
    assert.equal(ctx.chartWindow, "5h");
    await restored;
    assert.deepEqual(requested, ["api/history?range=" + (saved === "7d" ? "15d" : "12h") + "&window=" + saved]);
    assert.deepEqual(timeouts, [15000]);
    // The page then shows the window buttons (renderStatus).
    ctx.renderWindowButtons();
    assert.equal(ctx.chartWindow, want, saved + " " + answer);
    assert.equal(ctx.range, wantRange, saved + " " + answer);
    assert.equal(pressed["window-buttons"], want);
  }
  // The app stays hidden until then: preparePage waits for the restore.
  assert.match(source.match(/  function preparePage\([^]*?\n  }/)[0], /return Promise\.resolve\(restoreChartState\(cfg\)\);/);
});

// Pooled rows from the real chartRows: two Antigravity accounts share
// "Claude / GPT".
function pooledChartRows() {
  const now = 1795280000;
  const win = (remaining) => [{ id: "five-hour", kind: "5h", short: "5h", remaining, reset: "" }];
  const status = { accounts: [
    { auth_index: "4", provider: "antigravity", groups: [{ key: "antigravity:4:cg", label: "Claude / GPT", source_label: "Claude / GPT", windows: win(65) }] },
    { auth_index: "5", provider: "antigravity", groups: [{ key: "antigravity:5:cg", label: "Claude / GPT#b", source_label: "Claude / GPT", windows: win(20) }] },
    { auth_index: "3", provider: "claude", groups: [{ key: "claude:3:claude", label: "Claude", source_label: "Claude", windows: win(40) }] },
  ], group_order: [] };
  const ctx = context(["sharedGroups", "servicePrefix", "serviceShort", "shortPrefix", "groupName", "groupTitle", "chartRows", "estimateLine", "resetTimes", "lineAt", "pooledSamples", "valueAt", "hiddenGroups", "groupHidden", "windowKind", "cycleFloor", "isReset", "accountWeight", "pooledRow", "parseTime"], {
    status, providerTitle: (id) => ({ antigravity: "Antigravity" })[id] || id, rawConfig: {}, chartSort: "default", historyWindow: "5h", RESET_JUMP: 5,
    gapLimit: () => 900, sampleStep: () => 300, pooled: () => [],
  });
  vm.runInContext(pageVar("SERVICE_SHORT"), ctx);
  const series = (s, value) => ({ ...s, window: "five-hour", window_label: "5h", kind: "5h", points: [[now - 600, value], [now, value]], resets: [] });
  ctx.history = { from: new Date((now - 6 * 3600) * 1000).toISOString(), series: [
    series({ group: "antigravity:4:cg", label: "Claude / GPT", source_label: "Claude / GPT", provider: "antigravity", auth_index: "4" }, 65),
    series({ group: "antigravity:5:cg", label: "Claude / GPT#b", source_label: "Claude / GPT", provider: "antigravity", auth_index: "5" }, 20),
    series({ group: "claude:3:claude", label: "Claude", source_label: "Claude", provider: "claude", auth_index: "3" }, 40),
  ] };
  return ctx.chartRows();
}

test("expanded groups are saved by row id without group:, and ids the chart lacks are kept", async () => {
  const rows = pooledChartRows();
  const pooled = rows.filter((r) => r.children);
  assert.deepEqual(plain(pooled.map((r) => r.id)), ["group:antigravity|Claude / GPT"]);
  const { ctx, form, writes } = pageStateContext({ expanded: true });
  ctx.restoreChartState({ remember_chart_expanded: true, chart_expanded: ["antigravity|Claude / GPT", "codex|Gone", 7] });
  // The saved id expands the real row; an id without a row stays.
  assert.equal(ctx.chartExpanded[pooled[0].id], true);
  assert.deepEqual(plain(ctx.chartExpanded), { "group:antigravity|Claude / GPT": true, "group:codex|Gone": true });
  // Collapsing the row, as a click on it does, saves the rest.
  ctx.chartExpanded[pooled[0].id] = false; ctx.saveChartExpanded();
  await settle();
  assert.deepEqual(writes.at(-1), { chart_expanded: ["codex|Gone"] });
  ctx.chartExpanded[pooled[0].id] = true; ctx.saveChartExpanded();
  await settle();
  assert.deepEqual(writes.at(-1), { chart_expanded: ["antigravity|Claude / GPT", "codex|Gone"] });
  ["group:codex|Gone", pooled[0].id].forEach((id) => { ctx.chartExpanded[id] = false; });
  ctx.saveChartExpanded();
  await settle();
  assert.deepEqual(writes.at(-1), { chart_expanded: null });
  // Off: nothing is saved.
  form.remember_chart_expanded.checked = false;
  ctx.chartExpanded[pooled[0].id] = true; ctx.saveChartExpanded();
  await settle();
  assert.equal(writes.length, 3);
  // The click on an expanded row saves.
  assert.match(source.match(/  function renderOverview\([^]*?\n  }/)[0], /chartExpanded\[r\.id\] = !chartExpanded\[r\.id\];\n\s*saveChartExpanded\(\);/);
});

// Stubs every name fn reads but globals lack with an object that answers
// any use, so the real drawing code runs.
function universal() {
  const p = new Proxy(function () {}, {
    get: (t, k) => k === Symbol.toPrimitive ? () => 0 : k === "length" ? 0 : (k === "then" || k === Symbol.iterator) ? undefined : p,
    set: () => true, apply: () => p, construct: () => p,
  });
  return p;
}
function runStubbed(ctx, call) {
  for (let i = 0; i < 200; i++) {
    try { return call(); } catch (err) {
      const m = /^(\w+) is not defined/.exec(err.message);
      if (!m) throw err;
      ctx[m[1]] = universal();
    }
  }
  throw new Error("too many names");
}

test("drawing the chart keeps the remembered range of each window", async () => {
  const { ctx, writes } = pageStateContext({ filters: true }, { chartSelected: "", hoverListeners: [] });
  vm.runInContext(source.match(/  function renderOverview\([^]*?\n  }/)[0], ctx);
  const draw = () => runStubbed(ctx, () => ctx.renderOverview(pooledChartRows(), { clientWidth: 900, appendChild() {} }, 0));
  ctx.restoreChartState({ remember_chart_filters: true });
  // As the range and window buttons do, drawing after each pick.
  const pickWindow = (value) => { ctx.chartWindow = value; ctx.range = ctx.rangeFor(value); ctx.saveChartFilters(); draw(); };
  ctx.range = "12h"; ctx.saveChartFilters(); draw();
  pickWindow("7d");
  assert.equal(ctx.range, "8d");
  pickWindow("5h");
  assert.equal(ctx.range, "12h");
  await settle();
  assert.deepEqual(writes.at(-1), { chart_view: { window: "5h", sort: "default", ranges: { "5h": "12h", "7d": "8d" } } });
  assert.ok(ctx.chartGeom, "the overview keeps its geometry apart");
  // The page's functions share one scope, so no two may declare one name.
  const names = [...source.matchAll(/\n  var (\w+)/g)].map((m) => m[1]);
  assert.deepEqual(names.filter((n, i) => names.indexOf(n) !== i), []);
});

test("masking and the 5-hour resets come from the first config only", async () => {
  const { ctx, writes } = pageStateContext();
  ctx.restorePageState({ mask_accounts: true, events_show_5h_resets: true });
  assert.equal(ctx.masked, true);
  assert.equal(ctx.showFiveHourResets, true);
  assert.equal(writes.length, 0);
  ctx.writePageState("mask_accounts", { mask_accounts: null });
  await settle();
  assert.deepEqual(writes, [{ mask_accounts: null }]);
  ctx.restorePageState({ mask_accounts: true, events_show_5h_resets: false });
  assert.equal(ctx.showFiveHourResets, true);
  assert.match(source, /writePageState\("mask_accounts", \{ mask_accounts: masked \|\| null \}\);/);
  assert.match(source, /writePageState\("events_show_5h_resets", \{ events_show_5h_resets: showFiveHourResets \|\| null \}\);/);
  assert.doesNotMatch(source, /\bMASK_STORE|EVENTS_STORE|MCP_URL_STORE|CHART_STORE|pageStateTouched/);
});

test("the masking switch of an earlier version moves to the config once, and the other old keys go", async () => {
  const OLD = { "lamplighter-mask-accounts": "1", "lamplighter-events-5h": "1", "lamplighter-chart-filters": "{}", "lamplighter-mcp-url": "x", "lamplighter-view": "settings" };
  const setup = (old, globals) => {
    const stored = { ...old };
    const state = pageStateContext({}, {
      localStorage: { getItem: (k) => k in stored ? stored[k] : null, removeItem: (k) => { delete stored[k]; } },
      ...globals,
    });
    return { ...state, stored };
  };
  // No mask_accounts in the config and the old switch on: masked at once,
  // saved quietly, and the old key goes once saved.
  let { ctx, writes, results, pending, stored } = setup(OLD, { hold: true });
  ctx.restorePageState({});
  assert.equal(ctx.masked, true);
  assert.deepEqual(writes, [{ mask_accounts: true }]);
  assert.deepEqual(Object.keys(stored).sort(), ["lamplighter-mask-accounts", "lamplighter-view"]);
  pending.shift().resolve("");
  await settle();
  assert.deepEqual(Object.keys(stored), ["lamplighter-view"], "the view stays in the browser");
  assert.deepEqual(results, []);
  // A failed save keeps the old key, so the next opening moves it again.
  ({ ctx, writes, pending, stored } = setup(OLD, { hold: true, pageStateSaved: () => {} }));
  ctx.restorePageState({});
  pending.shift().reject(new Error("down"));
  await settle();
  assert.equal(ctx.masked, true);
  assert.equal(stored["lamplighter-mask-accounts"], "1");
  // The config wins when it has mask_accounts; the old switch goes either way.
  for (const [cfg, old, want] of [[{ mask_accounts: false }, "1", false], [{ mask_accounts: true }, "0", true], [{}, "0", false], [{}, null, false]]) {
    ({ ctx, writes, stored } = setup(old === null ? {} : { "lamplighter-mask-accounts": old }));
    ctx.restorePageState(cfg);
    assert.equal(ctx.masked, want, JSON.stringify([cfg, old]));
    assert.deepEqual(writes, []);
    assert.deepEqual(stored, {});
  }
  // Without localStorage, as in Magpie, only the config counts.
  ({ ctx, writes } = setup({}, { localStorage: undefined }));
  ctx.restorePageState({});
  assert.equal(ctx.masked, false);
  assert.deepEqual(writes, []);
});

test("a second tab opened before the masking moves still masks with the config it read before", async () => {
  // Two tabs of one browser share the old key; both load before either
  // has its config.
  const stored = { "lamplighter-mask-accounts": "1" };
  const localStorage = { getItem: (k) => k in stored ? stored[k] : null, removeItem: (k) => { delete stored[k]; } };
  const first = pageStateContext({}, { localStorage });
  const second = pageStateContext({}, { localStorage });
  // The first tab moves the masking and deletes the key.
  first.ctx.restorePageState({});
  await settle();
  assert.equal(first.ctx.masked, true);
  assert.deepEqual(stored, {});
  // The second tab read its config before that save: still masked.
  second.ctx.restorePageState({});
  assert.equal(second.ctx.masked, true);
  assert.deepEqual(second.writes, [{ mask_accounts: true }]);
});

// loadPage with its real gate and the real api: the app, the loading
// card and the key form are plain objects, and each request waits until
// the test answers it.
function loadPageContext(globals = {}) {
  const nodes = {}, calls = [], timers = [], requests = [], stored = {};
  const node = (id) => nodes[id] || (nodes[id] = { id, hidden: true, textContent: "", value: "" });
  const ctx = context(["loadPage", "preparePage", "showPage", "hideContent", "showContent", "setLoadState", "renderLoadCard", "keyAsked",
    "askForKey", "cancelLoad", "submitKey", "validKey", "begin", "forgetStores", "readOldMask", "restorePageState", "api", "fetchStatus", "fetchConfig"], {
    pageLoad: null, pagePrepared: false, pageStateReady: false, contentReady: false,
    loadState: { state: "", message: "" }, loadCardTimer: null, LOAD_TIMEOUT: 15000, LOAD_CARD_DELAY: 300,
    key: "", KEY_STORE: "k", history: null, masked: false, showFiveHourResets: false, reloads: 0,
    localStorage: { getItem: (k) => k in stored ? stored[k] : null, setItem: (k, v) => { stored[k] = v; }, removeItem: (k) => { delete stored[k]; } },
    writePageState: (group, patch, say) => { calls.push("write:" + JSON.stringify(patch)); say("saved"); },
    location: { reload: () => { ctx.reloads++; } },
    API: "api", CONFIG_API: "api/config", PAGE_TOKEN: "", window: { AbortController }, AbortController, rawConfig: {},
    $: node, translate: (k, a) => a ? k + ":" + a : k,
    setTimeout: (fn, ms) => { timers.push([fn, ms]); return timers.length; }, clearTimeout: () => {},
    // A request ends when the test answers it or, unless it holds on, when
    // it is aborted.
    fetch: (url, opts) => new Promise((resolve, reject) => {
      const request = { url, opts, key: opts.headers.Authorization || "", holdOn: ctx.holdOn,
        answer: (body, code = 200) => resolve({ status: code, ok: code < 300, json: typeof body === "function" ? body : async () => body }),
        fail: reject };
      requests.push(request);
      if (opts.signal) opts.signal.addEventListener("abort", () => { if (!request.holdOn) reject(new Error("aborted")); });
    }),
    start: () => { nodes["key-section"].hidden = true; ctx.loadPage(); },
    useStatus: (data) => { ctx.status = data; calls.push("useStatus"); },
    useConfig: (data) => { ctx.rawConfig = data; calls.push("useConfig"); },
    setMasked: (on) => { ctx.masked = on; calls.push("mask:" + on); },
    renderStatus: () => calls.push("renderStatus:" + (nodes.app.hidden ? "hidden" : "shown") + ":" + ctx.masked),
    fillSettings: () => calls.push("fill"), checkUpdate: () => {},
    restoreChartState: (cfg) => { calls.push("restoreChart:" + JSON.stringify(cfg)); return null; },
    loadHistory: async () => { calls.push("history"); return false; }, prefetchHistory: () => {},
    ...globals,
  });
  vm.runInContext(pageVar("OLD_MASK_STORE") + pageVar("OLD_STORES") + pageVar("oldMask"), ctx);
  for (const id of ["app", "key-section", "key-input", "key-error", "load-section", "load-text", "load-retry"]) node(id);
  // The requests of the latest load: [status, config].
  const last = () => [requests.findLast((r) => r.url === "api/status"), requests.findLast((r) => r.url === "api/config")];
  // A key entered in the form; resolves as the load it starts on this
  // page, if any.
  const enterKey = (secret) => {
    nodes["key-input"].value = " " + secret + " ";
    ctx.submitKey({ preventDefault: () => {} });
    return ctx.pageLoad && ctx.pageLoad.promise;
  };
  return { ctx, nodes, calls, timers, requests, stored, last, enterKey };
}

test("the app shows only once a valid config has set the masking and the chart state is restored", async () => {
  let restored;
  const { ctx, nodes, calls, timers, requests, last } = loadPageContext();
  ctx.restoreChartState = (cfg) => {
    calls.push("restoreChart:" + JSON.stringify(cfg));
    return new Promise((resolve) => { restored = resolve; });
  };
  const load = ctx.loadPage();
  assert.equal(ctx.loadPage(), load, "one load runs at a time");
  assert.deepEqual(requests.map((r) => r.url), ["api/status", "api/config"]);
  assert.deepEqual(timers.filter((t) => t[1] === 15000).length, 2, "each request gives up after LOAD_TIMEOUT");
  // The loading card waits, so a quick start does not flash it.
  assert.equal(nodes["load-section"].hidden, true);
  timers.find((t) => t[1] === 300)[0]();
  assert.equal(nodes["load-section"].hidden, false);
  assert.equal(nodes["load-text"].textContent, "loading");
  const first = { mask_accounts: true, remember_chart_filters: true, chart_view: { window: "7d" } };
  last()[1].answer(first);
  await settle();
  assert.deepEqual(calls, [], "nothing is taken before both answer");
  last()[0].answer({});
  await settle();
  // The chart state, with the history it may read, is restored while the
  // app is hidden and the load holds its lock.
  assert.deepEqual(calls, ["useStatus", "useConfig", "mask:true", "restoreChart:" + JSON.stringify(first)]);
  assert.equal(nodes.app.hidden, true);
  assert.equal(nodes["load-section"].hidden, false);
  assert.equal(ctx.loadPage(), load);
  assert.equal(requests.length, 2);
  restored();
  assert.equal(await load, true);
  assert.equal(nodes.app.hidden, false);
  assert.equal(nodes["load-section"].hidden, true);
  assert.equal(ctx.pagePrepared, true);
  assert.equal(ctx.pageLoad, null);
  await settle();
  assert.deepEqual(calls.slice(4), ["renderStatus:shown:true", "fill", "history"], "the first chart loads after the page shows");
});

test("a load holds its lock until both requests end, and the first failure cancels the other", async () => {
  const { ctx, nodes, requests, last, timers } = loadPageContext();
  // A config request that does not stop at once when cancelled.
  ctx.holdOn = true;
  const load = ctx.loadPage();
  ctx.holdOn = false;
  const [status, config] = last();
  status.answer({ error: "down" }, 500);
  await settle();
  assert.equal(config.opts.signal.aborted, true, "the failure cancels the config request");
  // Until it ends, a retry joins the load instead of sending more requests.
  assert.equal(ctx.loadPage(), load);
  assert.equal(requests.length, 2);
  assert.notEqual(ctx.pageLoad, null);
  config.answer({});
  assert.equal(await load, false);
  assert.equal(ctx.pageLoad, null);
  assert.equal(nodes.app.hidden, true, "a config without its status shows nothing");
  assert.equal(nodes["load-text"].textContent, "load_failed:down");
  assert.equal(nodes["load-retry"].hidden, false);
  // A request that hangs gives up at LOAD_TIMEOUT and cancels the other.
  const retry = ctx.loadPage();
  assert.equal(requests.length, 4);
  timers.filter((t) => t[1] === 15000).at(-2)[0]();
  assert.equal(await retry, false);
  assert.equal(last()[1].opts.signal.aborted, true);
  assert.equal(nodes["load-text"].textContent, "load_failed:request_timed_out");
  // The history is not part of the load: a history that never answers
  // leaves the lock free.
  ctx.loadHistory = () => new Promise(() => {});
  const shown = ctx.loadPage();
  last()[0].answer({});
  last()[1].answer({});
  assert.equal(await shown, true);
  assert.equal(ctx.pageLoad, null);
});

test("a config that is not an object, such as a proxy's page, keeps the app hidden until a retry reads one", async () => {
  const bodies = [async () => { throw new SyntaxError("Unexpected token <"); }, null, ["a"]];
  for (const body of bodies) {
    const { ctx, nodes, last } = loadPageContext();
    const load = ctx.loadPage();
    last()[0].answer({});
    last()[1].answer(body);
    assert.equal(await load, false);
    assert.equal(ctx.contentReady, false);
    assert.equal(nodes.app.hidden, true);
    assert.equal(ctx.pageStateReady, false);
    assert.deepEqual(plain(ctx.rawConfig), {});
    assert.equal(nodes["load-section"].hidden, false);
    assert.equal(nodes["load-text"].textContent, "load_failed:bad_response");
    assert.equal(nodes["load-retry"].hidden, false);
    // Retry, as the button does.
    const retry = ctx.loadPage();
    last()[0].answer({});
    last()[1].answer({});
    await retry;
    assert.equal(nodes.app.hidden, false);
    assert.equal(nodes["load-section"].hidden, true);
  }
  assert.match(source, /\$\("load-retry"\)\.addEventListener\("click", function \(\) \{ loadPage\(\); \}\);/);
  assert.match(pageHtml(), /<div id="load-section" class="card" hidden>/);
  assert.match(pageHtml(), /<button id="load-retry"[^>]*data-i18n="retry"/);
});

test("a 401 before any answers asks for the key, and the key entered is stored and loads the page anew", async () => {
  const { ctx, nodes, calls, requests, stored, last, enterKey } = loadPageContext();
  // Opened without a key: the status answers 401, the config is still on
  // its way and will not stop when cancelled.
  ctx.holdOn = true;
  const keyless = ctx.loadPage();
  ctx.holdOn = false;
  const [status, config] = last();
  status.answer({ error: "unauthorized" }, 401);
  await settle();
  assert.equal(nodes["key-section"].hidden, false);
  assert.equal(nodes["key-error"].hidden, true);
  assert.equal(nodes["load-section"].hidden, true, "the key form shows without a failure");
  assert.equal(ctx.pageLoad, null);
  assert.equal(config.opts.signal.aborted, true, "the load is cancelled");
  assert.equal(ctx.reloads, 0);
  // The key entered is stored and the page loads anew with it.
  assert.equal(enterKey("right"), null);
  assert.equal(stored.k, "right");
  assert.equal(ctx.reloads, 1);
  assert.equal(requests.length, 2, "this page sends nothing with the key");
  config.answer({ mask_accounts: false });
  assert.equal(await keyless, false);
  assert.deepEqual(calls, []);
  // The reloaded page sends the stored key; a wrong one asks again, with
  // the reason, and does not reload.
  const other = loadPageContext();
  other.ctx.key = other.stored.k = "wrong";
  const wrong = other.ctx.loadPage();
  other.last()[0].answer({}, 401);
  assert.equal(await wrong, false);
  assert.equal(other.nodes["key-error"].textContent, "key_invalid");
  assert.equal(other.nodes["key-error"].hidden, false);
  assert.equal(other.nodes.app.hidden, true);
  assert.equal(other.stored.k, undefined);
  assert.equal(other.ctx.reloads, 0);
});

test("without localStorage the key entered loads on the page, which has taken nothing", async () => {
  const { ctx, nodes, calls, last, enterKey } = loadPageContext();
  ctx.localStorage = { getItem: () => { throw new Error("denied"); }, setItem: () => { throw new Error("denied"); }, removeItem: () => { throw new Error("denied"); } };
  ctx.holdOn = true;
  const keyless = ctx.loadPage();
  ctx.holdOn = false;
  const [status, config] = last();
  status.answer({}, 401);
  await settle();
  assert.equal(nodes["key-section"].hidden, false);
  const load = enterKey("right");
  assert.equal(ctx.reloads, 0);
  assert.equal(nodes["key-section"].hidden, true);
  assert.deepEqual(last().map((r) => r.key), ["Bearer right", "Bearer right"]);
  // The old config arriving then changes nothing.
  config.answer({ mask_accounts: false });
  assert.equal(await keyless, false);
  assert.deepEqual(calls, []);
  last()[1].answer({ mask_accounts: true });
  last()[0].answer({});
  assert.equal(await load, true);
  assert.equal(nodes.app.hidden, false);
  assert.equal(ctx.masked, true);
});

test("once the page has taken the answers of a key, a 401 reloads it and keeps the stored key, so it asks with the reason", async () => {
  // Before it shows: the chart state is still being restored when a
  // request of the page, such as the language report, answers 401.
  let restored;
  const early = loadPageContext({ restoreChartState: () => new Promise((resolve) => { restored = resolve; }) });
  early.ctx.key = early.stored.k = "old";
  const loading = early.ctx.loadPage();
  early.last()[0].answer({});
  early.last()[1].answer({ mask_accounts: false });
  await settle();
  const report = early.ctx.api("POST", "api/language", {});
  early.requests.at(-1).answer({ error: "unauthorized" }, 401);
  await assert.rejects(report, /unauthorized/);
  assert.equal(early.ctx.reloads, 1);
  assert.equal(early.stored.k, "old");
  assert.equal(early.nodes["key-section"].hidden, true, "the reloaded page asks for the key");
  // The load is dropped: it does not show the page while it reloads.
  restored();
  assert.equal(await loading, false);
  assert.equal(early.nodes.app.hidden, true);
  assert.equal(early.calls.some((c) => c.startsWith("renderStatus")), false);

  // After it has shown.
  const { ctx, nodes, requests, stored, last } = loadPageContext();
  ctx.key = stored.k = "old";
  const load = ctx.loadPage();
  last()[0].answer({});
  last()[1].answer({ mask_accounts: false });
  assert.equal(await load, true);
  const again = ctx.api("POST", "api/language", {});
  requests.at(-1).answer({ error: "unauthorized" }, 401);
  await assert.rejects(again, /unauthorized/);
  assert.equal(ctx.reloads, 1);
  assert.equal(nodes.app.hidden, true);
  assert.equal(nodes["key-section"].hidden, true);
  assert.equal(stored.k, "old");
  // After the reload the stored key answers 401 before any answers, which
  // asks with the reason (see the tests above).
});

test("a key a header cannot carry is not taken, and a stored one is asked for again at once", async () => {
  const { ctx, nodes, requests, stored, enterKey } = loadPageContext();
  ctx.askForKey("");
  for (const bad of ["密钥abc", "abc😀", "ab\tc", "abcé", "ab\x7fc"]) {
    assert.equal(enterKey(bad), null);
    assert.equal(stored.k, undefined, bad);
    assert.equal(ctx.reloads, 0);
    assert.equal(nodes["key-error"].hidden, false);
    assert.equal(nodes["key-error"].textContent, "key_format");
    assert.equal(nodes["key-section"].hidden, false);
  }
  assert.equal(requests.length, 0);
  // Spaces inside a key, as in a hand-written admin_key, are kept.
  enterKey("llad_A-z0~! b");
  assert.equal(stored.k, "llad_A-z0~! b");
  assert.equal(ctx.reloads, 1);
  // A bad key stored earlier, such as by an older page: asked for with
  // the reason, without a request, a failure card or a retry.
  const other = loadPageContext();
  other.stored.k = "坏的key";
  other.ctx.begin();
  assert.equal(other.requests.length, 0);
  assert.equal(other.stored.k, undefined);
  assert.equal(other.ctx.key, "");
  assert.equal(other.nodes["key-section"].hidden, false);
  assert.equal(other.nodes["key-error"].textContent, "key_invalid");
  assert.equal(other.nodes["load-section"].hidden, true);
  // A good stored key starts the load with it.
  for (const stored of ["good", "my admin key"]) {
    const good = loadPageContext();
    good.stored.k = stored;
    good.ctx.begin();
    assert.deepEqual(good.requests.map((r) => r.key), ["Bearer " + stored, "Bearer " + stored]);
    assert.equal(good.nodes["key-section"].hidden, true);
  }
  assert.match(source, /\n  begin\(\);\n\}\)\(\);\s*$/);
});

test("the old masking switch masks before the page shows", async () => {
  const { ctx, calls, stored, last } = loadPageContext();
  stored["lamplighter-mask-accounts"] = "1";
  ctx.oldMask = ctx.readOldMask();
  const load = ctx.loadPage();
  last()[0].answer({});
  last()[1].answer({});
  assert.equal(await load, true);
  await settle();
  assert.deepEqual(calls.slice(0, 6), ["useStatus", "useConfig", "mask:true", 'write:{"mask_accounts":true}', "restoreChart:{}", "renderStatus:shown:true"]);
  assert.equal(stored["lamplighter-mask-accounts"], undefined);
});

test("nothing that names an account is drawn while the content is not ready", () => {
  for (const name of ["renderStatus", "renderChart"]) {
    const body = source.match(new RegExp("  function " + name + "\\(\\) \\{\\n([^]*?)\\n  }"))[1];
    assert.match(body.split("\n").filter((l) => !/^\s*\/\//.test(l))[0], /^\s*if \(!contentReady\) return;$/, name);
  }
  let drawn = 0;
  const ctx = context(["renderStatus"], { contentReady: false, sortAccounts: () => { drawn++; } });
  ctx.renderStatus();
  assert.equal(drawn, 0);
  assert.match(source, /if \(status && contentReady\) renderEvents\(\);/);
  // The timer and a return to the page retry while the content is not ready.
  assert.match(source, /if \(document\.hidden \|\| !magpie\.visible \|\| keyAsked\(\)\) return;\n\s*if \(!contentReady\) loadPage\(\);/);
  assert.match(pageHtml(), /<main id="app" hidden>/);
});

test("a failed page state shows once in a toast and stays at the chart switch until it saves", () => {
  const toasts = [];
  const heading = saveNode("LEGEND");
  const input = saveNode("INPUT", { name: "remember_chart_filters" });
  const ctx = stateContext(["pageStateSaved"], {
    PAGE_STATE_SWITCH: { chart_view: "remember_chart_filters" }, pageStateFailed: {},
    $: () => ({ elements: { remember_chart_filters: input } }),
    toast: (text) => toasts.push(text),
  });
  ctx.saveHost = () => heading;
  ctx.translate = ((base) => (key, ...args) => key === "state_save_failed" ? "not saved: " + args[0] : base(key, ...args))(ctx.translate);
  // The switch's own save succeeded; the state then fails twice.
  ctx.setSaveState(heading, "saved", "saved", input);
  ctx.pageStateSaved("chart_view", new Error("offline"));
  ctx.pageStateSaved("chart_view", new Error("offline"));
  assert.deepEqual(toasts, ["not saved: offline"]);
  assert.match(heading.textContent, /remember_chart_filters save failed: offline/);
  assert.equal(input.getAttribute("aria-invalid"), "true");
  // A later save of the switch keeps the failure; a saved state clears it.
  ctx.setSaveState(heading, "saved", "saved", input);
  assert.equal(input.getAttribute("aria-invalid"), "true");
  ctx.pageStateSaved("chart_view", null);
  assert.equal(input.getAttribute("aria-invalid"), null);
  assert.equal(heading.textContent, "saved");
  // A write that carries the switch shows at the switch only.
  ctx.pageStateSaved("chart_view", new Error("down"), true);
  assert.equal(toasts.length, 1);
  assert.equal(input.getAttribute("aria-invalid"), null);
  // Masking and the resets have no switch: a toast only.
  ctx.pageStateSaved("mask_accounts", new Error("offline"));
  assert.equal(toasts.length, 2);
  ctx.pageStateSaved("mask_accounts", new Error("unauthorized"));
  assert.equal(toasts.length, 2);
});

test("a patch of page state only goes without a config token and needs no applying", async () => {
  const sent = [];
  let answer = (body) => body;
  const ctx = context(["patchConfig", "keepSaved"], {
    CONFIG_API: "api/config", savedTokens: [], newConfigToken: () => "t1", pendingOrder: null,
    rawConfig: { mask_accounts: true, chart_view: { window: "7d" }, bark_url: "a" },
    api: async (method, p, body) => { sent.push(plain(body)); return answer(body); },
  });
  vm.runInContext(pageVar("PAGE_STATE_KEYS"), ctx);
  // The plugin answers with the saved config: rawConfig takes the patched
  // keys from it, as saved, and keeps the others.
  answer = () => ({ mcp_public_url: "x.com", remember_chart_filters: true });
  assert.equal(await ctx.patchConfig({ mask_accounts: null, mcp_public_url: " x.com ", chart_view: { window: "5h" } }), "");
  assert.deepEqual(plain(ctx.rawConfig), { mcp_public_url: "x.com", bark_url: "a" });
  answer = () => null;
  assert.equal(await ctx.patchConfig({ mask_accounts: true, bark_url: "b" }), "t1");
  assert.deepEqual(sent, [{ mask_accounts: null, mcp_public_url: " x.com ", chart_view: { window: "5h" } }, { mask_accounts: true, bark_url: "b", config_token: "t1" }]);
  assert.deepEqual(plain(ctx.savedTokens), ["t1"]);
  assert.deepEqual(plain(ctx.rawConfig), { mcp_public_url: "x.com", bark_url: "b", mask_accounts: true }, "without a config in the answer, the sent values");
  // The same keys as config.IsPageState.
  const goKeys = [...fs.readFileSync(path.join(__dirname, "..", "config", "config.go"), "utf8")
    .match(/var pageStateKeys = map\[string\]bool\{([^}]*)\}/)[1].matchAll(/"(\w+)"/g)].map((m) => m[1]);
  assert.deepEqual([...ctx.PAGE_STATE_KEYS].sort(), goKeys.sort());
  const said = [];
  const applied = context(["showApplied"], { translate: (k) => k });
  assert.equal(await applied.showApplied((state, text) => said.push(state + ":" + text), ""), true);
  assert.deepEqual(said, ["saved:save_saved"]);
});

// publicUrl with the expressions it uses, and the functions names.
function publicUrlContext(names = [], globals = {}) {
  const ctx = context(["publicUrl", ...names], globals);
  for (const name of ["PUBLIC_URL_TRIM", "PUBLIC_URL_FORM"]) vm.runInContext(pageVar(name), ctx);
  return ctx;
}

test("the public MCP address is a setting that accepts only http and https addresses", async () => {
  const url = publicUrlContext();
  // The cases config.MCPPublicURLValid is tested with: both accept the
  // same addresses.
  const cases = JSON.parse(fs.readFileSync(path.join(__dirname, "..", "config", "testdata", "public_urls.json"), "utf8"));
  assert.ok(cases.length > 30);
  for (const [value, want] of cases) assert.equal(url.publicUrl(value), want, JSON.stringify(value));
  // The expressions are those of the Go check.
  const go = fs.readFileSync(path.join(__dirname, "..", "config", "config.go"), "utf8");
  assert.equal(url.PUBLIC_URL_FORM.source.replace(/\\\//g, "/"), go.match(/publicURLForm += regexp\.MustCompile\(`([^`]*)`\)/)[1]);
  const ctx = context(["topKey", "setPath", "buildPatch", "mcpKey"], {
    rawConfig: { mcp_public_url: "https://old.example.com" }, status: { config: {} },
    $: () => ({ elements: [{ name: "mcp_public_url", value: "  ", getAttribute: () => null, type: "text" }] }),
  });
  assert.deepEqual(plain(ctx.buildPatch("mcp_public_url")), { mcp_public_url: null });
  const field = { name: "mcp_public_url", value: "mcp.example.com/mcp/", getAttribute: () => null, type: "text" };
  const base = publicUrlContext(["mcpBaseUrl"], {
    $: () => ({ elements: { mcp_public_url: field, public_listen: { value: "0.0.0.0:8318" } } }),
    status: null, publicState: () => null, MCP_LISTEN: "127.0.0.1:8318", location: { hostname: "nas" },
  });
  assert.equal(base.mcpBaseUrl(), "https://mcp.example.com");
  field.value = "";
  assert.equal(base.mcpBaseUrl(), "http://nas:8318");
  field.value = "ftp://x.com";
  assert.equal(base.mcpBaseUrl(), "http://nas:8318", "an invalid address is not offered to clients");
  // /mcp comes off the path only, never off a host named mcp.
  for (const [value, want] of [["mcp", "https://mcp"], ["mcp/", "https://mcp"], ["mcp/mcp", "https://mcp"], ["http://mcp:8318/mcp/", "http://mcp:8318"],
    ["https://x.com/a/mcp//", "https://x.com/a"], ["https://x.com/mcpx", "https://x.com/mcpx"], ["https://x.com/a/", "https://x.com/a"]]) {
    field.value = value;
    assert.equal(base.mcpBaseUrl(), want, value);
  }
  assert.match(pageHtml(), /<input id="mcp-public-url" name="mcp_public_url"/);
  const effective = context(["effectiveConfig"], { status: { config: {} }, rawConfig: { mcp_public_url: "https://mcp.example.com" }, MCP_LISTEN: "x" });
  assert.equal(effective.effectiveConfig().mcp_public_url, "https://mcp.example.com");

  // Saving refuses an invalid address before any request.
  const heading = saveNode("LEGEND");
  const input = saveNode("INPUT", { name: "mcp_public_url" });
  input.type = "text";
  input.value = "ftp://x.com";
  input.checkValidity = () => true;
  const sent = [];
  const save = stateContext(["saveField", "captureIntent", "buildPatch", "inputTop", "topKey", "setPath", "getPath", "noteEdit", "rereadConfig"], {
    rawConfig: {}, status: { config: {} }, saveQueue: Promise.resolve(), THRESHOLDS: [],
    $: () => ({ elements: [input] }), renderIgnitionOff: () => {}, renderIgnitionSlots: () => {}, autofilled: () => false,
    patchConfig: async (patch) => { sent.push(plain(patch)); return ""; },
    showApplied: async (say) => { say("saved", "save_saved"); return true; }, refillSaved: () => {}, loadConfig: async () => {},
  });
  for (const name of ["PUBLIC_URL_TRIM", "PUBLIC_URL_FORM"]) vm.runInContext(pageVar(name), save);
  vm.runInContext(source.match(/  function publicUrl\([^]*?\n  }/)[0], save);
  save.saveHost = () => heading;
  save.translate = ((base) => (key, ...args) => key === "mcp_public_url_invalid" ? "not an http address" : base(key, ...args))(save.translate);
  save.saveField({ target: input });
  await save.saveQueue;
  assert.deepEqual(sent, []);
  assert.match(heading.textContent, /mcp_public_url save failed: not an http address/);
  input.value = "mcp.example.com";
  save.saveField({ target: input });
  await save.saveQueue;
  assert.deepEqual(sent, [{ mcp_public_url: "mcp.example.com" }]);
});

test("a saved public address stays in the field while the config is read again", async () => {
  const heading = saveNode("LEGEND");
  const input = saveNode("INPUT", { name: "mcp_public_url" });
  input.type = "text";
  input.value = "https://old.example.com";
  const sent = [], gets = [];
  let answer = null;
  const ctx = publicUrlContext(["saveField", "captureIntent", "buildPatch", "inputTop", "topKey", "setPath", "getPath", "noteEdit", "rereadConfig",
    "patchConfig", "keepSaved", "showApplied", "refillSaved", "fillSettings", "fillInput", "effectiveConfig", ...saveFunctions], {
    rawConfig: { mcp_public_url: "https://old.example.com" }, status: { config: {} }, saveQueue: Promise.resolve(), THRESHOLDS: [],
    savedTokens: [], pendingOrder: null, CONFIG_API: "api/config", MCP_LISTEN: "127.0.0.1:8318", newConfigToken: () => "t",
    saveSerial: 0, translate: (k) => k, saveText: (t) => t, saveItemLabel: (i) => i.name, el: (tag, attrs) => saveNode(tag.toUpperCase(), attrs),
    clear: (n) => { n.textContent = ""; }, maskedNodes: (t) => [{ textContent: t }],
    $: (id) => ({ settings: { elements: [input] }, "timezone-note": {} })[id], document: { activeElement: null, querySelectorAll: () => [] },
    PAGE_STATE_KEYS: [], renderIgnitionOff: () => {}, renderIgnitionSlots: () => {}, autofilled: () => false, providersWithGroups: () => [], renderTimezone: () => {},
    timezoneText: () => "", renderMcp: () => {},
    // The plugin answers with the saved config, trimmed; the GET after the
    // save answers only when the test says so.
    api: (method, p, body) => { sent.push(plain(body)); return answer || Promise.resolve(Object.assign({}, body.mcp_public_url ? { mcp_public_url: body.mcp_public_url.trim() } : {})); },
    loadConfig: () => new Promise((resolve, reject) => gets.push({ resolve, reject })),
  });
  vm.runInContext(pageVar("PAGE_STATE_KEYS"), ctx);
  ctx.saveHost = () => heading;
  const save = async (value) => {
    input.value = value;
    ctx.noteEdit(input);
    input.settingsDirty = true;
    ctx.saveField({ target: input });
    await settle();
  };
  await save("  new.example.com ");
  assert.deepEqual(sent.at(-1), { mcp_public_url: "new.example.com" });
  assert.equal(gets.length, 1, "the GET is still on its way");
  assert.equal(input.value, "new.example.com", "the field shows the saved value, not the one before");
  assert.equal(ctx.rawConfig.mcp_public_url, "new.example.com");
  assert.match(heading.textContent, /save_saved/);
  // The save queue goes on once the GET answers.
  gets.shift().resolve();
  await save("");
  assert.deepEqual(sent.at(-1), { mcp_public_url: null });
  assert.equal(input.value, "");
  assert.equal("mcp_public_url" in ctx.rawConfig, false);
  gets.shift().resolve();
  // Typing again while the save is under way: the new text stays.
  let reply;
  answer = new Promise((resolve) => { reply = resolve; });
  await save("a.example.com");
  input.value = "b.example.com";
  ctx.noteEdit(input);
  reply({ mcp_public_url: "a.example.com" });
  await settle();
  assert.equal(input.value, "b.example.com");
  assert.equal(input.settingsDirty, true);
  gets.shift().resolve();
  // A save stands when the config cannot be read again after it.
  answer = null;
  await save("c.example.com");
  gets.shift().reject(new Error("down"));
  await settle();
  assert.match(heading.textContent, /save_saved/);
  assert.doesNotMatch(heading.textContent, /fail/);
  assert.equal(ctx.rawConfig.mcp_public_url, "c.example.com");
  // So do the other saves: none waits on loadConfig for its result.
  assert.doesNotMatch(source, /return loadConfig\(\);/);
  assert.match(source, /function rereadConfig\(\) \{\n\s*return loadConfig\(\)\.catch\(function \(\) \{\}\);/);
});

test("the chart switches are not refilled after the first restore", () => {
  const filters = { name: "remember_chart_filters", type: "checkbox", checked: true, getAttribute: () => null, hasAttribute: () => false };
  const other = { name: "mask_accounts_note", type: "checkbox", checked: false, getAttribute: () => null, hasAttribute: () => false };
  const ctx = context(["fillSettings", "fillInput", "getPath"], {
    effectiveConfig: () => ({ remember_chart_filters: false, mask_accounts_note: true }), status: {}, rawConfig: {},
    document: { activeElement: null, querySelectorAll: () => [] }, providersWithGroups: () => [],
    $: (id) => id === "settings" ? { elements: [filters, other] } : {}, saveControls: () => [],
    renderTimezone: () => {}, timezoneText: () => "", renderIgnitionOff: () => {}, renderIgnitionSlots: () => {}, renderMcp: () => {}, renderAllShownGroups: () => {},
  });
  // Signed in again with a config whose switch is off: the switch keeps the
  // state this page restored and saves.
  ctx.fillSettings();
  assert.equal(filters.checked, true);
  assert.equal(other.checked, true);
});

test("the client commands quote the address and the key for the shell, and the JSON is built by JSON.stringify", () => {
  const { execFileSync } = require("node:child_process");
  const ctx = context(["mcpSnippets", "shellQuote"]);
  const url = "https://x.com/'$(touch /tmp/pwned)'`id`/mcp", secret = "k'ey";
  const snippets = Object.fromEntries(ctx.mcpSnippets(url, secret));
  assert.equal(ctx.shellQuote("a'b"), "'a'\\''b'");
  // The shell reads each command back as the words it was built from.
  const words = (command) => execFileSync("sh", ["-c", "for w in " + command.replace(/^\S+ /, "") + "; do printf '%s\\n' \"$w\"; done"], { encoding: "utf8" }).trim().split("\n");
  assert.deepEqual(words(snippets.mcp_claude), ["mcp", "add", "--transport", "http", "lamplighter", url, "--header", "Authorization: Bearer k'ey"]);
  assert.deepEqual(words(snippets.mcp_stdio), ["mcp-remote", url, "--header", "Authorization: Bearer k'ey"]);
  assert.deepEqual(JSON.parse(snippets.mcp_json), { mcpServers: { lamplighter: { type: "http", url, headers: { Authorization: "Bearer k'ey" } } } });
});

// ---- Hidden quota groups ----

const HIDDEN = { config: { hidden_groups: ["antigravity|Claude / GPT"] } };

test("a hidden quota group leaves its card block, and an account with only hidden groups its card", () => {
  const cards = saveNode("DIV");
  const element = (tag, attrs = {}, children = []) => {
    const node = saveNode(tag.toUpperCase(), attrs);
    if (attrs.text) node.textContent = attrs.text;
    children.filter(Boolean).forEach(child => node.appendChild(child));
    return node;
  };
  const win = [{ id: "five-hour", kind: "5h" }];
  const ctx = context(["renderAccounts", "agyQuotaHint", "groupLimits", "accountLimited", "watchLimits", "hiddenGroups", "groupHidden"], {
    actions: {},
    accountDrag: null, accountsBehind: false, SENSITIVE: "account-sensitive",
    status: { ...HIDDEN, accounts: [
      { name: "ag", provider: "antigravity", title: "Antigravity", groups: [
        { key: "antigravity:4:gemini", source_label: "Gemini", windows: win },
        { key: "antigravity:4:cg", source_label: "Claude / GPT", windows: win },
      ] },
      { name: "ag-cg", provider: "antigravity", title: "Antigravity#b", groups: [{ key: "antigravity:5:cg", source_label: "Claude / GPT", windows: win }] },
      { name: "broken", provider: "codex", title: "GPT", error: "invalid", groups: [] },
    ] },
    rawConfig: {}, masked: false, renderAccountSettings: () => {}, accountWeight: () => 1,
    fmtWeight: String, parseTime: () => null, $: () => cards, providerTitle: (id) => ({ antigravity: "Antigravity", codex: "GPT" })[id],
    clear: node => { node.textContent = ""; }, el: element, translate: (key) => key,
    maskedNodes: text => [element("span", { text })], snapshotButton: () => element("button"),
    quotaRow: (group, w) => element("div", { class: "quota-row", text: group.source_label }), freshness: () => null,
  });
  ctx.renderAccounts();
  assert.deepEqual(cards.children.map(card => card.attrs["data-account"]), ["ag", "broken"]);
  const blocks = cards.children[0].children.filter(node => node.attrs.class === "quota-group");
  assert.equal(blocks.length, 1);
  // The one group left has no title: its windows follow the card's head.
  assert.deepEqual(blocks[0].children.map(node => [node.attrs.class, node.textContent]), [["quota-row", "Gemini"]]);
  assert.equal(cards.children[0].children[1], blocks[0]);
  ctx.status.config = {};
  ctx.renderAccounts();
  assert.deepEqual(cards.children.map(card => card.attrs["data-account"]), ["ag", "ag-cg", "broken"]);
  // Titles tell several groups apart, counted for each card on its own.
  const titles = card => card.children.filter(node => node.attrs.class === "quota-group")
    .map(block => block.children.filter(node => node.attrs.class === "group-title").map(node => node.textContent));
  assert.deepEqual(cards.children.map(titles), [[["Gemini"], ["Claude / GPT"]], [[]], []]);
});

test("a hidden quota group has no chart rows, total or table rows, also from history alone", () => {
  const now = 1795280000;
  const win = (remaining) => [{ id: "five-hour", kind: "5h", short: "5h", remaining, reset: "" }];
  const status = { ...HIDDEN, accounts: [
    { auth_index: "4", provider: "antigravity", groups: [
      { key: "antigravity:4:gemini", label: "Gemini", source_label: "Gemini", windows: win(90) },
      { key: "antigravity:4:cg", label: "Claude / GPT", source_label: "Claude / GPT", windows: win(5) },
    ] },
    { auth_index: "5", provider: "antigravity", groups: [{ key: "antigravity:5:cg", label: "Claude / GPT#b", source_label: "Claude / GPT", windows: win(1) }] },
    { auth_index: "3", provider: "claude", groups: [{ key: "claude:3:claude", label: "Claude", source_label: "Claude", windows: win(40) }] },
  ], group_order: [] };
  const ctx = context(["sharedGroups", "servicePrefix", "serviceShort", "shortPrefix", "groupName", "groupTitle", "chartRows", "estimateLine", "resetTimes", "lineAt", "pooledSamples", "valueAt", "hiddenGroups", "groupHidden",
    "windowKind", "cycleFloor", "isReset", "accountWeight", "pooledRow", "parseTime", "findRow", "windowKinds", "recentSamples", "historyKey", "bareGroups", "groupStates", "noteGroups"], {
    status, providerTitle: (id) => ({ antigravity: "Antigravity" })[id] || id, rawConfig: {}, chartSort: "low", historyWindow: "5h", RESET_JUMP: 5,
    gapLimit: () => 900, sampleStep: () => 300, pooled: () => [], historyCache: {}, chartWindow: "5h", range: "6h", rangeFor: () => "6h", lastGroups: null,
  });
  vm.runInContext(pageVar("SERVICE_SHORT"), ctx);
  const series = (s, value) => ({ ...s, window: "five-hour", window_label: "5h", kind: "5h", points: [[now - 600, value], [now, value]], resets: [] });
  ctx.history = { from: new Date((now - 6 * 3600) * 1000).toISOString(), series: [
    series({ group: "antigravity:4:gemini", label: "Gemini", source_label: "Gemini", provider: "antigravity", auth_index: "4" }, 90),
    series({ group: "antigravity:4:cg", label: "Claude / GPT", source_label: "Claude / GPT", provider: "antigravity", auth_index: "4" }, 5),
    series({ group: "antigravity:5:cg", label: "Claude / GPT#b", source_label: "Claude / GPT", provider: "antigravity", auth_index: "5" }, 1),
    // An account the status does not list yet, whose group the history
    // already names with its provider and source label.
    series({ group: "antigravity:9:cg", label: "Claude / GPT#old", source_label: "Claude / GPT", provider: "antigravity", auth_index: "9" }, 0),
    series({ group: "claude:3:claude", label: "Claude", source_label: "Claude", provider: "claude", auth_index: "3" }, 40),
  ] };
  // "Lowest first" orders the rows left, unaffected by the hidden 0% to 5%.
  const rows = ctx.chartRows();
  assert.deepEqual(plain(rows.map((r) => r.id)), ["claude:3:claude|five-hour", "antigravity:4:gemini|five-hour"]);
  assert.equal(rows.some((r) => r.children), false);
  // The detail of a hidden row is not found; hiddenChartContext draws it.
  assert.equal(ctx.findRow(rows, "group:antigravity|Claude / GPT"), null);
  // Shown again, the rows come back with their history.
  ctx.status.config = {};
  ctx.chartSort = "default";
  assert.deepEqual(plain(ctx.chartRows().map((r) => r.id)),
    ["antigravity:4:gemini|five-hour", "group:antigravity|Claude / GPT", "antigravity:9:cg|five-hour", "claude:3:claude|five-hour"]);

  // A window kind only hidden groups report is not offered.
  ctx.status = { config: { hidden_groups: ["antigravity|Claude / GPT"] }, accounts: [{ provider: "antigravity", groups: [
    { source_label: "Gemini", windows: [{ kind: "5h" }] },
    { source_label: "Claude / GPT", windows: [{ kind: "5h" }, { kind: "7d" }] },
  ] }] };
  assert.deepEqual(plain(ctx.windowKinds()), ["5h"]);
  ctx.status.config = {};
  assert.deepEqual(plain(ctx.windowKinds()), ["5h", "7d"]);
  // Every window known is of a hidden group: no window is offered, also
  // with history of hidden groups alone.
  ctx.status = { config: { hidden_groups: ["antigravity|Claude / GPT"] }, accounts: [{ provider: "antigravity", groups: [
    { source_label: "Claude / GPT", windows: [{ kind: "5h" }, { kind: "7d" }] },
  ] }] };
  assert.deepEqual(plain(ctx.windowKinds()), []);
  ctx.status.accounts = [];
  const cg = { ...ctx.history, series: ctx.history.series.filter((x) => x.source_label === "Claude / GPT") };
  ctx.historyCache[ctx.historyKey("5h", "6h")] = { data: cg };
  assert.deepEqual(plain(ctx.windowKinds()), []);
  // History of a group shown offers its kind.
  ctx.status.config = {};
  assert.deepEqual(plain(ctx.windowKinds()), ["5h"]);
  // None known: both.
  ctx.historyCache = {};
  assert.deepEqual(plain(ctx.windowKinds()), ["5h", "7d"]);
  // A group kept without windows while Magpie cannot read the account
  // keeps both tabs: with only a 7-day window reported and its 5-hour
  // samples before the range, 5h is still offered, before its history is
  // loaded and once it is, whatever the history cached, also an empty one
  // prefetched while the group could be read.
  ctx.status = { config: {}, accounts: [
    { provider: "claude", groups: [
      { key: "claude:3:claude:main", source_label: "Claude", unread: true, windows: [] },
      { key: "claude:3:claude:seven-day-opus", source_label: "Claude", windows: [{ kind: "7d" }] },
    ] },
    { provider: "antigravity", usage_withheld: true, groups: [{ key: "antigravity:7:gemini", source_label: "Gemini", windows: [] }] },
  ] };
  ctx.historyCache = {};
  assert.deepEqual(plain(ctx.windowKinds()), ["5h", "7d"]);
  const from = new Date((now - 6 * 3600) * 1000).toISOString();
  ctx.historyCache[ctx.historyKey("5h", "6h")] = { data: { from, series: [
    { group: "claude:3:claude:main", kind: "5h", points: [[now - 7 * 3600, 40]] },
  ] } };
  assert.deepEqual(plain(ctx.windowKinds()), ["5h", "7d"]);
  ctx.historyCache[ctx.historyKey("5h", "6h")] = { data: { from, series: [] } };
  assert.deepEqual(plain(ctx.windowKinds()), ["5h", "7d"]);
  ctx.historyCache[ctx.historyKey("7d", "6h")] = { data: { from, series: [] } };
  assert.deepEqual(plain(ctx.windowKinds()), ["5h", "7d"]);
  // A group of an account whose usage Magpie withholds is none of them.
  ctx.status.accounts = ctx.status.accounts.slice(1);
  ctx.historyCache = {};
  assert.deepEqual(plain(ctx.windowKinds()), ["5h", "7d"]);
  ctx.historyCache[ctx.historyKey("5h", "6h")] = { data: { from, series: [] } };
  ctx.status.accounts.push({ provider: "claude", groups: [{ key: "claude:4:claude:main", source_label: "Claude", windows: [{ kind: "7d" }] }] });
  assert.deepEqual(plain(ctx.windowKinds()), ["7d"]);
  // Without a window to offer, the buttons hide and the chosen one stays.
  const buttons = ["5h", "7d"].map((value) => ({ hidden: false, getAttribute: () => value }));
  const bar = context(["renderWindowButtons"], { windowKinds: () => [], chartWindow: "7d", $: () => ({ querySelectorAll: () => buttons }) });
  assert.equal(bar.renderWindowButtons(), false);
  assert.equal(bar.chartWindow, "7d");
  assert.deepEqual(buttons.map((b) => b.hidden), [true, true]);
});

test("the chart is drawn again when hidden_groups changes", () => {
  let drawn = 0;
  const ctx = context(["renderHiddenChange", "hiddenGroups"], {
    status: { config: {} }, history: { series: [] }, shownHidden: null,
    chartPointer: false, chartBehind: false, chartCard: { contains: () => false }, document: { activeElement: null },
    renderChart: () => drawn++,
  });
  ctx.renderHiddenChange();
  ctx.renderHiddenChange();
  assert.equal(drawn, 0);
  ctx.status = HIDDEN;
  ctx.renderHiddenChange();
  assert.equal(drawn, 1);
  ctx.renderHiddenChange();
  assert.equal(drawn, 1);
  ctx.chartPointer = true;
  ctx.status = { config: {} };
  ctx.renderHiddenChange();
  assert.equal(drawn, 1);
  assert.equal(ctx.chartBehind, true);
  assert.match(source.match(/  function renderStatus\(\) \{[^]*?\n  \}/)[0], /renderHiddenChange\(\);/);
});

// The chart drawn by drawChart into recording nodes, masked and with both
// remember switches on, over the rows of two Antigravity accounts.
function hiddenChartContext() {
  const now = 1795280000;
  const node = (tag, attrs = {}) => ({
    tag, attrs: { ...attrs }, children: [], text: attrs.text || "", style: {}, hidden: false, clientWidth: 900,
    classList: { toggle() {}, add() {}, remove() {} },
    setAttribute(name, value) { this.attrs[name] = value; }, getAttribute(name) { return this.attrs[name] ?? null; },
    appendChild(child) { this.children.push(child); return child; },
    get textContent() { return this.text + this.children.map((c) => c.textContent).join(""); },
    set textContent(value) { this.text = String(value); this.children = []; },
    addEventListener() {}, querySelector() { return null; }, querySelectorAll() { return []; },
  });
  const nodes = {};
  ["chart", "chart-detail-head", "chart-detail", "legend-estimated", "chart-table", "chart-detail-wrap", "legend-projection"].forEach((id) => { nodes[id] = node("div", { id }); });
  const win = (remaining) => [{ id: "five-hour", kind: "5h", short: "5h", remaining, reset: "" }];
  const status = { accounts: [
    { auth_index: "4", provider: "antigravity", title: "Antigravity#am", email: "am@example.com", groups: [
      { key: "antigravity:4:gemini", label: "Gemini#am", source_label: "Gemini", windows: win(90) },
      { key: "antigravity:4:cg", label: "Claude / GPT#am", source_label: "Claude / GPT", windows: win(65) },
    ] },
    { auth_index: "5", provider: "antigravity", title: "Antigravity#b2", email: "b2@example.com", groups: [{ key: "antigravity:5:cg", label: "Claude / GPT#b2", source_label: "Claude / GPT", windows: win(20) }] },
  ], group_order: [], config: {} };
  const series = (s, value) => ({ ...s, provider: "antigravity", window: "five-hour", window_label: "5h", kind: "5h", points: [[now - 600, value], [now, value]], resets: [] });
  const history = { from: new Date((now - 6 * 3600) * 1000).toISOString(), to: new Date(now * 1000).toISOString(), events: [], series: [
    series({ group: "antigravity:4:gemini", label: "Gemini#am", source_label: "Gemini", auth_index: "4" }, 90),
    series({ group: "antigravity:4:cg", label: "Claude / GPT#am", source_label: "Claude / GPT", auth_index: "4" }, 65),
    series({ group: "antigravity:5:cg", label: "Claude / GPT#b2", source_label: "Claude / GPT", auth_index: "5" }, 20),
  ] };
  const state = pageStateContext({ filters: true, expanded: true }, {
    status, history, chartSelected: "", touchReading: null, hoverListeners: [], snapPoints: [], historyLoading: "", historyFailed: "",
    historyWindow: "5h", historyRange: "6h", RESET_JUMP: 5, SENSITIVE: "account-sensitive", historyCache: {},
    gapLimit: () => 900, sampleStep: () => 300, pooled: () => [], fitName: (name) => name,
    providerTitle: (id) => ({ antigravity: "Antigravity" })[id] || id, providerList: () => [{ id: "antigravity", title: "Antigravity" }],
    translate: (key, ...args) => [key, ...args].join(" "),
    el: (tag, attrs = {}, children = []) => {
      const n = node(tag, attrs);
      children.filter((c) => c != null).forEach((c) => n.appendChild(typeof c === "string" ? { textContent: c } : c));
      return n;
    },
    svg: (tag, attrs) => node(tag, attrs),
    document: { createTextNode: (text) => ({ textContent: text }), activeElement: null },
    clear: (n) => { n.textContent = ""; },
  });
  const { ctx } = state;
  ctx.$ = (id) => id === "settings" ? { elements: state.form } : (nodes[id] = nodes[id] || node("div", { id }));
  for (const name of ["drawChart", "renderOverview", "renderDetail", "renderChartTable", "svgText", "svgSensitive", "maskedNodes", "hasSecret", "accountSecrets",
    "accountAlias", "findRow", "chartRows", "estimateLine", "resetTimes", "lineAt", "pooledSamples", "valueAt", "hiddenGroups", "groupHidden", "sharedGroups", "servicePrefix", "serviceShort", "shortPrefix", "groupName",
    "groupTitle", "windowKind", "historyKey", "recentSamples", "cycleFloor", "isReset", "accountWeight", "pooledRow", "parseTime", "counted", "ended", "bareGroups"]) {
    vm.runInContext(source.match(new RegExp("  function " + name + "\\([^]*?\\n  }"))[0], ctx);
  }
  vm.runInContext(pageVar("SERVICE_SHORT"), ctx);
  const texts = (n, out = []) => { if (n.tag === "text") out.push(n); (n.children || []).forEach((c) => texts(c, out)); return out; };
  const find = (n, pred, out = []) => { if (pred(n)) out.push(n); (n.children || []).forEach((c) => find(c, pred, out)); return out; };
  return { ...state, nodes, texts, find, draw: () => runStubbed(ctx, () => ctx.drawChart()) };
}

test("hiding the detail row while masked and remembering selects the first row shown, still masked", async () => {
  const { ctx, nodes, texts, find, draw, writes } = hiddenChartContext();
  ctx.restorePageState({ mask_accounts: true });
  ctx.restoreChartState({ remember_chart_filters: true, remember_chart_expanded: true,
    chart_view: { window: "5h", sort: "default", ranges: { "5h": "6h" } }, chart_expanded: ["antigravity|Claude / GPT"] });
  ctx.chartSelected = "group:antigravity|Claude / GPT";
  draw();
  assert.equal(ctx.chartSelected, "group:antigravity|Claude / GPT");
  assert.match(nodes["chart-detail-head"].textContent, /Claude \/ GPT · quota_5h/);
  // A total names its accounts in the heading and explains its band in the
  // legend.
  assert.match(nodes["chart-detail-head"].textContent, /pooled_note 2/);
  assert.equal(nodes["legend-band"].hidden, false);

  ctx.status.config = { hidden_groups: ["antigravity|Claude / GPT"] };
  draw();
  assert.equal(ctx.chartSelected, "antigravity:4:gemini|five-hour");
  assert.equal(nodes["legend-band"].hidden, true);
  assert.equal(ctx.masked, true);
  // The detail of the first row shown names it with the account suffix in
  // a masked span, and the chart's label speaks of the account by number.
  const head = nodes["chart-detail-head"];
  assert.match(head.textContent, /^Antigravity · Gemini#am · quota_5h/);
  assert.deepEqual(find(head, (n) => n.attrs && n.attrs.class === "account-sensitive").map((n) => n.textContent), ["#am"]);
  const detail = find(nodes["chart-detail"], (n) => n.tag === "svg")[0];
  assert.doesNotMatch(detail.attrs["aria-label"], /#am/);
  // The overview has no Claude / GPT row; its name is blurred.
  const names = texts(nodes.chart).filter((t) => t.attrs.class === "row-name" && t.textContent !== "ignition_lane");
  assert.deepEqual(names.map((t) => [t.textContent, t.attrs.filter]), [["Antigravity · Gemini#am", "url(#mask-blur)"]]);
  assert.doesNotMatch(nodes["chart-table"].textContent, /Claude \/ GPT/);
  // The hidden group stays expanded in the remembered state, unsaved.
  await settle();
  assert.equal(ctx.chartExpanded["group:antigravity|Claude / GPT"], true);
  assert.deepEqual(writes, []);
});

test("the row of an account the status does not list yet is masked in the overview and the detail", () => {
  const { ctx, nodes, texts, find, draw } = hiddenChartContext();
  const now = 1795280000;
  ctx.providerList = () => [{ id: "antigravity", title: "Antigravity" }, { id: "claude", title: "Claude" }];
  // The history names the new account's group; the status has no account
  // for it yet.
  ctx.history.series.push({ group: "claude:9:claude:main", label: "Claude#zz", source_label: "Claude", provider: "claude", auth_index: "9",
    window: "five-hour", window_label: "5h", kind: "5h", points: [[now - 600, 30], [now, 30]], resets: [] });
  ctx.restorePageState({ mask_accounts: true });
  ctx.chartSelected = "claude:9:claude:main|five-hour";
  draw();
  assert.equal(ctx.chartSelected, "claude:9:claude:main|five-hour");
  // The overview blurs its name.
  const names = texts(nodes.chart).filter((t) => t.attrs.class === "row-name" && /#zz/.test(t.textContent));
  assert.equal(names.length, 1);
  assert.equal(names[0].attrs.filter, "url(#mask-blur)");
  // The detail heading blurs the suffix, and the chart's label speaks of
  // the account by number.
  const head = nodes["chart-detail-head"];
  assert.match(head.textContent, /Claude#zz · quota_5h/);
  assert.ok(find(head, (n) => n.attrs && n.attrs.class === "account-sensitive").some((n) => n.textContent === "#zz"));
  const detail = find(nodes["chart-detail"], (n) => n.tag === "svg")[0];
  assert.doesNotMatch(detail.attrs["aria-label"], /#zz|Claude/);
  assert.match(detail.attrs["aria-label"], /account_n/);
});

test("a total counts only the accounts Magpie can read, and one of accounts it cannot read has no count", () => {
  const { ctx, nodes, texts, draw } = hiddenChartContext();
  const unread = (account) => {
    account.unread = "unreadable";
    account.groups.filter((g) => g.source_label === "Claude / GPT").forEach((g) => { g.unread = true; g.windows = []; });
  };
  const counts = () => texts(nodes.chart).filter((t) => /^×/.test(t.textContent)).map((t) => t.textContent);
  unread(ctx.status.accounts[1]);
  ctx.chartSelected = "group:antigravity|Claude / GPT";
  draw();
  assert.deepEqual(counts(), ["×1"]);
  assert.match(nodes["chart-detail-head"].textContent, /pooled_note 1/);

  // Neither account can be read: one total without a value or a count.
  unread(ctx.status.accounts[0]);
  draw();
  assert.equal(ctx.chartSelected, "group:antigravity|Claude / GPT");
  assert.deepEqual(counts(), []);
  assert.match(nodes["chart-detail-head"].textContent, /pooled_unread_note 2/);
  // It shows as its accounts do: its last value, no pace.
  assert.match(nodes["chart-detail-head"].textContent, /stat_last/);
  assert.doesNotMatch(nodes["chart-detail-head"].textContent, /stat_pace/);
});

test("a remembered expanded total shown again is drawn expanded", async () => {
  const { ctx, nodes, texts, draw, writes } = hiddenChartContext();
  ctx.status.config = { hidden_groups: ["antigravity|Claude / GPT"] };
  ctx.restorePageState({ mask_accounts: true });
  ctx.restoreChartState({ remember_chart_filters: true, remember_chart_expanded: true, chart_expanded: ["antigravity|Claude / GPT"] });
  draw();
  const rowNames = () => texts(nodes.chart).filter((t) => t.attrs.class === "row-name" && t.textContent !== "ignition_lane").map((t) => t.textContent);
  assert.deepEqual(rowNames(), ["Antigravity · Gemini#am"]);
  ctx.status.config = {};
  draw();
  // The total comes back with the rows of its accounts below it.
  assert.deepEqual(rowNames(), ["Antigravity · Gemini#am", "Antigravity · Claude / GPT", "am@example.com", "b2@example.com"]);
  assert.ok(texts(nodes.chart).some((t) => t.textContent === "▾"));
  // Still masked: the account rows are blurred.
  assert.deepEqual(texts(nodes.chart).filter((t) => /@example\.com$/.test(t.textContent)).map((t) => t.attrs.filter), ["url(#mask-blur)", "url(#mask-blur)"]);
  assert.equal(ctx.chartSelected, "antigravity:4:gemini|five-hour");
  await settle();
  assert.deepEqual(writes, []);
});

test("touch keeps the detail reading on release but cancels it on vertical scroll", () => {
  const { ctx, nodes, find, draw } = hiddenChartContext();
  const svg = ctx.svg;
  ctx.svg = (tag, attrs) => {
    const n = svg(tag, attrs);
    n.on = {};
    n.addEventListener = (type, fn) => { n.on[type] = fn; };
    return n;
  };
  draw();
  const root = nodes["chart-detail"].children[0];
  const hit = find(root, n => n.attrs.tabindex === "0")[0];
  let shown = null, prevented = false;
  ctx.hoverAt = (e, svg, id, source) => { shown = [e.clientX, id, source]; };
  ctx.setHover = value => { shown = value; };
  const touch = { pointerType: "touch", clientX: 100, preventDefault: () => { prevented = true; } };
  hit.on.pointerdown(touch);
  assert.equal(prevented, true);
  assert.deepEqual(shown, [100, ctx.chartSelected, "detail"]);
  hit.on.pointermove({ ...touch, clientX: 156 });
  root.on.pointerleave(touch);
  assert.deepEqual(shown, [156, ctx.chartSelected, "detail"]);
  hit.on.pointercancel(touch);
  assert.equal(shown, null);
  hit.on.pointermove({ pointerType: "mouse", clientX: 140 });
  root.on.pointerleave({ pointerType: "mouse" });
  assert.equal(shown, null);
});

test("a touch reading stays on the axis and follows redraws only for the same row, window, range and time", () => {
  const { ctx, draw } = hiddenChartContext();
  for (const name of ["hoverAt", "setHover"]) {
    vm.runInContext(source.match(new RegExp("  function " + name + "\\([^]*?\\n  }"))[0], ctx);
  }
  const root = { getBoundingClientRect: () => ({ left: 0, width: 500 }) };
  ctx.geometry = () => ({ width: 500, from: 100, to: 500, t: x => x + 50, x: t => t - 50 });
  ctx.snapTime = t => t;
  draw();
  const move = (x, pointerType = "touch") => ctx.hoverAt({ clientX: x, pointerType }, root, ctx.chartSelected, "detail");
  // A captured touch may move into either margin. A mouse leaves the plot.
  ctx.hoverListeners = [];
  move(48);
  assert.equal(ctx.touchReading.t, 100);
  move(476);
  assert.equal(ctx.touchReading.t, 500);
  move(476, "mouse");
  assert.equal(ctx.touchReading, null);
  move(200);
  const saved = ctx.touchReading;
  assert.equal(saved.t, 250);
  // Record redraws without running the DOM tooltip code.
  const calls = [];
  ctx.setHover = (...args) => calls.push(args);
  draw();
  assert.deepEqual(calls, [[250, ctx.chartSelected, true]]);
  for (const change of [{ row: "other" }, { window: "7d" }, { range: "1h" }, { t: 99 }, { t: 501 }]) {
    ctx.touchReading = { ...saved, ...change };
    draw();
    assert.equal(ctx.touchReading, null);
  }
  assert.equal(calls.length, 1);
});

test("overview names line up after the triangle, and the triangle expands its total in one click", () => {
  const { ctx, nodes, texts, find, draw } = hiddenChartContext();
  vm.runInContext(pageVar("LANE") + pageVar("NAME_X") + source.match(/  function geometry\([^]*?\n  }/)[0], ctx);
  const svg = ctx.svg;
  ctx.svg = (tag, attrs) => { const n = svg(tag, attrs); n.on = {}; n.addEventListener = (type, fn) => { n.on[type] = fn; }; return n; };
  let saved = 0;
  ctx.saveChartExpanded = () => { saved++; };
  ctx.renderChart = () => draw();
  const rooms = [];
  ctx.fitName = (name, prefix, room) => { rooms.push([name, room]); return name; };
  const TOTAL = "group:antigravity|Claude / GPT";
  const names = () => texts(nodes.chart).filter((t) => t.attrs.class === "row-name" && t.textContent !== "ignition_lane").map((t) => [t.textContent, t.attrs.x]);
  const toggles = () => find(nodes.chart, (n) => n.tag === "rect" && n.on && n.on.click && n.attrs.width === 22);
  const rowHit = () => find(nodes.chart, (n) => n.tag === "rect" && n.on && n.on.click && n.attrs.width !== 22 && n.attrs.y === toggles()[0].attrs.y)[0];
  draw();
  // A plain row and a pooled row start their names at the same place, after
  // the pooled row's triangle at the left edge.
  assert.deepEqual(names(), [["Antigravity · Gemini#am", 18], ["Antigravity · Claude / GPT", 18]]);
  assert.deepEqual(texts(nodes.chart).filter((t) => t.textContent === "▸").map((t) => t.attrs.x), [4]);
  assert.equal(toggles().length, 1);
  assert.equal(toggles()[0].attrs.height, 28);
  assert.match(toggles()[0].attrs.style, /cursor:pointer/);
  assert.equal(typeof toggles()[0].on.pointermove, "function");
  // A click on the row selects it without expanding it.
  rowHit().on.click();
  assert.equal(ctx.chartSelected, TOTAL);
  assert.ok(!ctx.chartExpanded[TOTAL]);
  assert.equal(saved, 0);
  // A click on the triangle of a row not selected selects and expands it.
  ctx.chartSelected = "antigravity:4:gemini|five-hour";
  draw();
  toggles()[0].on.click();
  assert.equal(ctx.chartSelected, TOTAL);
  assert.equal(ctx.chartExpanded[TOTAL], true);
  assert.equal(saved, 1);
  // The accounts sit one step further in.
  assert.deepEqual(names(), [["Antigravity · Gemini#am", 18], ["Antigravity · Claude / GPT", 18], ["am@example.com", 34], ["b2@example.com", 34]]);
  assert.ok(texts(nodes.chart).some((t) => t.textContent === "▾"));
  // Clicked again, it collapses and stays selected.
  toggles()[0].on.click();
  assert.equal(ctx.chartSelected, TOTAL);
  assert.equal(ctx.chartExpanded[TOTAL], false);
  assert.equal(saved, 2);
  // Stacked bands share the detail plot axis; names use the space above it.
  ctx.chartExpanded[TOTAL] = true;
  nodes.chart.clientWidth = 500;
  rooms.length = 0;
  draw();
  const room = Object.fromEntries(rooms);
  assert.equal(room["Antigravity · Gemini#am"], 500 - 124 - 18 - 6);
  assert.equal(room["am@example.com"], 500 - 124 - 34 - 6);
  assert.ok(room["Antigravity · Claude / GPT"] > 0 && room["Antigravity · Claude / GPT"] < room["Antigravity · Gemini#am"]);
  const bands = find(nodes.chart, n => n.tag === "rect" && n.attrs.width === 402 && n.attrs.height === 13);
  assert.equal(bands.length, 4);
  assert.equal(bands[0].attrs.x, 46);
  const detail = find(nodes["chart-detail"], n => n.tag === "rect" && n.attrs.tabindex === "0")[0];
  assert.equal(detail.attrs.x, bands[0].attrs.x);
  assert.equal(detail.attrs.width, bands[0].attrs.width);
  assert.ok(bands[0].attrs.y > texts(nodes.chart).find(t => t.attrs.class === "row-name").attrs.y);
  const triangle = find(nodes.chart, n => n.tag === "rect" && n.attrs.width === 36 && n.on.click)[0];
  assert.equal(triangle.attrs.height, 44);
  triangle.on.click();
  assert.equal(ctx.chartExpanded[TOTAL], false);
});

// A box of "Quota groups shown" with the inputs it holds.
function shownGroupsDom(ids) {
  const boxes = {};
  const element = (tag, attrs = {}, children = []) => {
    const node = { tag, attrs: { ...attrs }, children: [], settingsDirty: false,
      getAttribute(name) { return this.attrs[name] ?? null; },
      hasAttribute(name) { return name in this.attrs; } };
    children.forEach((child) => node.children.push(child));
    return node;
  };
  ids.forEach((id) => {
    const list = { inputs: [], querySelectorAll: () => list.inputs };
    boxes[id] = { hidden: true, list, querySelector: () => list, contains: () => false };
  });
  return {
    boxes,
    globals: {
      document: { querySelector: (selector) => boxes[/data-shown-groups='([^']+)'/.exec(selector)[1]] || null, createTextNode: (text) => ({ text }) },
      el: element,
      clear: (list) => { list.inputs = []; },
    },
  };
}

function shownGroupsContext(accounts) {
  const dom = shownGroupsDom(["antigravity", "claude", "codex"]);
  const ctx = context(["shownGroupChoices", "renderShownGroups", "renderAllShownGroups"], {
    ...dom.globals, status: { accounts }, shownEdits: {},
    providerList: () => [{ id: "antigravity", groups: ["Gemini", "Claude / GPT"] }, { id: "claude" }, { id: "codex" }],
  });
  // Labels keep their inputs in the list for the next render.
  const append = (box) => (label) => box.list.inputs.push(label.children[0]);
  Object.values(dom.boxes).forEach((box) => { box.list.appendChild = append(box); });
  return { ctx, boxes: dom.boxes };
}

test("Services lists the quota groups of each service to show, checked unless hidden", () => {
  const { ctx, boxes } = shownGroupsContext([
    { provider: "claude", groups: [{ source_label: "Claude" }, { source_label: "Fable" }] },
    { provider: "codex", groups: [{ source_label: "GPT" }] },
  ]);
  const shown = (id) => boxes[id].list.inputs.map((input) => [input.getAttribute("data-shown-group"), input.checked]);
  ctx.renderAllShownGroups({ hidden_groups: ["antigravity|Claude / GPT"] }, null);
  // The provider's groups, before any account reports them.
  assert.deepEqual(shown("antigravity"), [["antigravity|Gemini", true], ["antigravity|Claude / GPT", false]]);
  assert.deepEqual(shown("claude"), [["claude|Claude", true], ["claude|Fable", true]]);
  assert.deepEqual([boxes.antigravity.hidden, boxes.claude.hidden, boxes.codex.hidden], [false, false, true]);
  // The service with the focus is left alone.
  boxes.antigravity.contains = (node) => node === "focused";
  ctx.renderAllShownGroups({}, "focused");
  assert.deepEqual(shown("antigravity"), [["antigravity|Gemini", true], ["antigravity|Claude / GPT", false]]);
  assert.deepEqual(shown("claude"), [["claude|Claude", true], ["claude|Fable", true]]);
  // A single group shows no checkboxes unless it is hidden.
  ctx.renderAllShownGroups({ hidden_groups: ["codex|GPT", "codex|Gone"] }, null);
  assert.deepEqual(shown("codex"), [["codex|GPT", false], ["codex|Gone", false]]);
  assert.equal(boxes.codex.hidden, false);
  // A checkbox with an edit not yet applied shows the edit.
  const fable = boxes.claude.list.inputs[1];
  ctx.shownEdits["claude|Fable"] = { shown: false };
  ctx.renderAllShownGroups({}, null);
  assert.equal(boxes.claude.list.inputs[1], fable);
  assert.equal(fable.checked, false);
  assert.deepEqual(shown("antigravity"), [["antigravity|Gemini", true], ["antigravity|Claude / GPT", true]]);
});

// Magpie reads no quota of a service with usage_withheld, so it has no
// windows to hide: Services shows no quota groups for it, even with
// entries in hidden_groups, which stay there without effect.
test("a service whose usage Magpie withholds lists no quota groups to show", () => {
  const accounts = [{ provider: "antigravity", usage_withheld: true, groups: [{ source_label: "Gemini" }, { source_label: "Claude / GPT" }] }];
  const { ctx, boxes } = shownGroupsContext(accounts);
  const hidden = { hidden_groups: ["antigravity|Claude / GPT", "antigravity|Gemini"] };
  ctx.renderAllShownGroups(hidden, null);
  assert.equal(boxes.antigravity.hidden, false);
  ctx.providerList = () => [{ id: "antigravity", usage_withheld: true, groups: ["Gemini", "Claude / GPT"] }, { id: "claude" }, { id: "codex" }];
  ctx.renderAllShownGroups(hidden, null);
  assert.equal(boxes.antigravity.hidden, true);
  assert.deepEqual(boxes.antigravity.list.inputs, []);
});

test("the shown groups save as hidden_groups, keeping hidden groups the page does not list", async () => {
  const box = (id, checked) => ({ type: "checkbox", name: "", checked, value: "on", attrs: { "data-shown-group": id },
    getAttribute(name) { return this.attrs[name] ?? null; }, hasAttribute(name) { return name in this.attrs; },
    closest: () => null, checkValidity: () => true });
  const inputs = [box("antigravity|Gemini", true), box("antigravity|Claude / GPT", false), box("claude|Fable", false)];
  const writes = [], refilled = [];
  const ctx = context(["saveField", "captureIntent", "buildPatch", "refillSaved", "settleShown", "noteEdit", "inputTop", "topKey", "setPath", "saveControls", "rereadConfig", "hiddenList"], {
    $: () => ({ elements: inputs }), THRESHOLDS: [], saveQueue: Promise.resolve(),
    rawConfig: { hidden_groups: ["codex|Gone", "claude|Fable"] }, status: { config: {} }, shownEdits: {},
    saveHost: () => ({}), claimState: () => () => true,
    patchConfig: async (patch) => { writes.push(plain(patch)); Object.assign(ctx.rawConfig, patch); return "token"; },
    loadConfig: async () => {}, showApplied: async () => true,
    fillSettings: (keys) => refilled.push(plain(keys)), renderIgnitionOff: () => {}, renderIgnitionSlots: () => {},
  });
  vm.runInContext(pageVar("PUBLIC_URL_TRIM"), ctx);
  assert.equal(ctx.inputTop(inputs[1]), "hidden_groups");
  inputs[1].settingsDirty = true;
  ctx.saveField({ target: inputs[1] });
  await ctx.saveQueue;
  await settle();
  assert.deepEqual(writes.at(-1), { hidden_groups: ["codex|Gone", "claude|Fable", "antigravity|Claude / GPT"] });
  assert.deepEqual(refilled.at(-1), { hidden_groups: true });
  assert.equal(inputs[1].settingsDirty, false);
  // Applied, the edit is done with; the checkboxes follow the config again.
  assert.deepEqual(plain(ctx.shownEdits), {});
  // Showing every group deletes the key.
  ctx.rawConfig.hidden_groups = ["antigravity|Claude / GPT"];
  inputs[1].checked = true;
  ctx.saveField({ target: inputs[1] });
  await ctx.saveQueue;
  assert.deepEqual(writes.at(-1), { hidden_groups: null });
});

function shownSaveContext(inputs, rawConfig) {
  const writes = [];
  const ctx = context(["saveField", "captureIntent", "buildPatch", "refillSaved", "settleShown", "noteEdit", "inputTop", "topKey", "setPath", "saveControls", "rereadConfig", "hiddenList"], {
    $: () => ({ elements: inputs }), THRESHOLDS: [], saveQueue: Promise.resolve(),
    rawConfig, status: { config: {} }, shownEdits: {},
    saveHost: () => ({}), claimState: () => () => true,
    patchConfig: async (patch) => { writes.push(plain(patch)); Object.assign(ctx.rawConfig, patch); return "token"; },
    loadConfig: async () => {}, showApplied: async () => true,
    fillSettings: () => {}, renderIgnitionOff: () => {}, renderIgnitionSlots: () => {},
  });
  vm.runInContext(pageVar("PUBLIC_URL_TRIM"), ctx);
  return { ctx, writes };
}
const shownBox = (id, checked) => ({ type: "checkbox", name: "", checked, value: "on", attrs: { "data-shown-group": id },
  getAttribute(name) { return this.attrs[name] ?? null; }, hasAttribute(name) { return name in this.attrs; },
  closest: () => null, checkValidity: () => true });

test("a hidden group written by hand with spaces or twice is shown again by its checkbox", async () => {
  // The checkbox shows the applied list, where " claude|Fable" is "claude|Fable".
  const inputs = [shownBox("claude|Claude", true), shownBox("claude|Fable", true)];
  const { ctx, writes } = shownSaveContext(inputs, { hidden_groups: [" claude|Fable", "claude|Fable\u3000", "", 7, "antigravity|Gemini", "antigravity|Gemini"] });
  ctx.saveField({ target: inputs[1] });
  await ctx.saveQueue;
  assert.deepEqual(writes.at(-1), { hidden_groups: ["antigravity|Gemini"] });
  assert.deepEqual(plain(ctx.hiddenList([" a|b ", "a|b", "", "  ", null, "c|d"])), ["a|b", "c|d"]);
});

test("a queued save of hidden_groups keeps a checkbox that left the form meanwhile", async () => {
  const inputs = [shownBox("claude|Claude", true), shownBox("claude|Fable", false)];
  const { ctx, writes } = shownSaveContext(inputs, {});
  let release;
  ctx.saveQueue = new Promise((resolve) => { release = resolve; });
  inputs[1].settingsDirty = true;
  ctx.saveField({ target: inputs[1] });
  // While the save waits, the only account reporting Fable goes and the
  // refill drops its checkbox.
  inputs.splice(1, 1);
  release();
  await ctx.saveQueue;
  assert.deepEqual(writes, [{ hidden_groups: ["claude|Fable"] }]);
});

test("an edit waiting to be saved survives its checkbox going and coming back, and the next edit keeps it", async () => {
  const dom = shownGroupsDom(["claude"]);
  const list = dom.boxes.claude.list;
  list.appendChild = (label) => list.inputs.push(label.children[0]);
  const both = [{ provider: "claude", groups: [{ source_label: "Claude" }, { source_label: "Fable" }] }];
  const writes = [];
  const ctx = context(["shownGroupChoices", "renderShownGroups", "renderAllShownGroups", "saveField", "captureIntent", "buildPatch", "refillSaved", "settleShown",
    "noteEdit", "inputTop", "topKey", "setPath", "saveControls", "rereadConfig", "hiddenList"], {
    ...dom.globals, status: { accounts: both, config: {} }, shownEdits: {},
    providerList: () => [{ id: "claude" }],
    $: () => ({ elements: list.inputs }), THRESHOLDS: [], saveQueue: Promise.resolve(), rawConfig: {},
    saveHost: () => ({}), claimState: () => () => true,
    patchConfig: async (patch) => { writes.push(plain(patch)); Object.assign(ctx.rawConfig, patch); return "token"; },
    loadConfig: async () => {}, showApplied: async () => true, fillSettings: () => {}, renderIgnitionOff: () => {}, renderIgnitionSlots: () => {},
  });
  vm.runInContext(pageVar("PUBLIC_URL_TRIM"), ctx);
  const input = (id) => list.inputs.find((i) => i.getAttribute("data-shown-group") === id);
  ctx.renderAllShownGroups({}, null);
  let release;
  ctx.saveQueue = new Promise((resolve) => { release = resolve; });
  const fable = input("claude|Fable");
  fable.checked = false;
  ctx.saveField({ target: fable });
  // While the save waits, the config still shows Fable: its account stops
  // reporting it and reports it again, and the boxes are made anew.
  ctx.status.accounts = [{ provider: "claude", groups: [{ source_label: "Claude" }] }];
  ctx.renderAllShownGroups({}, null);
  list.inputs = [];
  ctx.status.accounts = both;
  ctx.renderAllShownGroups({}, null);
  assert.notEqual(input("claude|Fable"), fable);
  assert.equal(input("claude|Fable").checked, false);
  // An edit of another group saves Fable's edit with it.
  const claude = input("claude|Claude");
  claude.checked = false;
  ctx.saveField({ target: claude });
  release();
  await ctx.saveQueue;
  await settle();
  assert.deepEqual(writes, [{ hidden_groups: ["claude|Fable"] }, { hidden_groups: ["claude|Fable", "claude|Claude"] }]);
  assert.deepEqual(plain(ctx.shownEdits), {});
});

test("a failed edit of a shown group that a later save applies leaves the heading", async () => {
  const heading = saveNode("H2");
  const section = { tagName: "SECTION", querySelector: () => heading };
  const box = (id) => {
    const input = saveNode("INPUT", { "data-shown-group": id });
    Object.assign(input, { type: "checkbox", checked: true, closest: (selector) => selector === ".settings-section" ? section : null });
    return input;
  };
  const inputs = [box("claude|Claude"), box("claude|Fable")];
  const writes = [];
  const ctx = stateContext(["saveField", "captureIntent", "buildPatch", "refillSaved", "settleShown", "noteEdit", "inputTop", "topKey", "setPath", "rereadConfig", "hiddenList"], {
    $: () => ({ elements: inputs }), THRESHOLDS: [], saveQueue: Promise.resolve(), rawConfig: {}, status: { config: {} }, shownEdits: {},
    saveItemLabel: (input) => input.getAttribute("data-shown-group"),
    patchConfig: async (patch) => {
      writes.push(plain(patch));
      if (writes.length === 1) throw new Error("offline");
      Object.assign(ctx.rawConfig, patch);
      return "token";
    },
    showApplied: async (say) => { say("saved", "applied"); return true; },
    loadConfig: async () => {}, fillSettings: () => {}, renderIgnitionOff: () => {}, renderIgnitionSlots: () => {},
  });
  vm.runInContext(pageVar("PUBLIC_URL_TRIM"), ctx);
  const state = () => heading.children[0].getAttribute("data-state");
  const fable = inputs[1];
  fable.checked = false;
  ctx.saveField({ target: fable });
  await ctx.saveQueue;
  assert.equal(state(), "failed");
  assert.match(heading.textContent, /claude\|Fable save failed: offline/);
  // Fable's checkbox leaves the form; hiding Claude saves Fable's draft too.
  inputs.splice(1, 1);
  inputs[0].checked = false;
  ctx.saveField({ target: inputs[0] });
  await ctx.saveQueue;
  await settle();
  assert.deepEqual(writes.at(-1), { hidden_groups: ["claude|Fable", "claude|Claude"] });
  assert.equal(state(), "saved");
  assert.doesNotMatch(heading.textContent, /failed/);
  assert.equal(fable.hasAttribute("aria-invalid"), false);
});

test("the shown groups have their text in both languages", () => {
  const ctx = vm.createContext({});
  vm.runInContext(pageVar("I18N"), ctx);
  for (const lang of ["zh", "en"]) {
    assert.ok(vm.runInContext("I18N." + lang + ".shown_groups", ctx), lang);
    assert.match(vm.runInContext("I18N." + lang + ".monitor_hint", ctx), lang === "zh" ? /额度组/ : /quota groups/, lang);
  }
});

test("target dates follow local midnights, including short days and New Year", () => {
  const ctx = context(["targetTime", "parseTime", "shifted", "offsetSeconds", "zoneSet", "fmtClock", "fmtDay", "fmtDateTimeDay"], {
    status: { timezone: "America/New_York" }, el: (_, attrs) => attrs,
    translate: key => key === "weekdays" ? "Sun,Mon,Tue,Wed,Thu,Fri,Sat" : key,
  });
  ctx.pad = n => String(n).padStart(2, "0");
  const label = (now, time) => ctx.targetTime("col_reset", time, Math.floor(ctx.shifted(new Date(now)).getTime() / 86400000));
  const now = "2026-03-08T04:30Z"; // March 7, 23:30
  assert.equal(label(now, now).text, "today 23:30");
  assert.equal(label(now, "2026-03-08T07:00Z").text, "tomorrow 03:00");
  assert.equal(label(now, "2026-03-09T04:00Z").text, "03/09 00:00");
  const jan = label("2027-01-01T04:30Z", "2027-01-01T05:00Z");
  assert.equal(jan.text, "tomorrow 00:00");
  assert.equal(jan.title, "01/01 Fri 00:00");
  assert.equal(label(now, null).text, "—");
});

test("a target of an account whose usage Magpie withholds shows how it is scheduled and can be ignited", () => {
  const rows = saveNode("TBODY"), card = saveNode("DIV"), note = saveNode("P"), slots = saveNode("P");
  const asked = [];
  const element = (tag, attrs = {}, children = []) => {
    const node = saveNode(tag.toUpperCase(), attrs);
    if (attrs.text) node.textContent = attrs.text;
    children.filter(Boolean).forEach(child => node.appendChild(child));
    return node;
  };
  const ctx = context(["targetStatus", "renderTargets", "ignitionSlots", "ignitionSlotsText", "targetTime"], {
    actions: {},
    status: { config: { ignition: { enabled: true, start_hour: 7, end_hour: 23 } }, targets: [
      { key: "antigravity:4:gemini", label: "Gemini", usage_withheld: true, next_due: "2026-11-21T12:00:00Z", consecutive_failures: 0 },
      { key: "antigravity:5:gemini", label: "Gemini", next_due: "2026-11-21T10:00:00Z", consecutive_failures: 0 },
    ] },
    $: id => ({ targets: rows, "ignition-card": card, "ignition-note": note, "target-slots": slots })[id],
    clear: node => { node.textContent = ""; }, el: element, pad: String, lang: "zh",
    translate: (key, value) => value === undefined ? key : key + ": " + value,
    shifted: d => d, zoneSet: () => true, groupTitle: (key, label) => label, parseTime: () => null, badge: (kind, text) => element("span", { class: kind, text }),
    maskedNodes: text => [element("span", { text })], fmtDateTime: String, fmtDateTimeDay: String,
    confirmed: (button, message) => { asked.push(message); return false; },
  });
  ctx.renderTargets();
  // The slots are visible even with the rules collapsed.
  assert.equal(slots.textContent, "ignition_slots: 7:00 · 12:00 · 17:00 · 22:00");
  assert.equal(rows.children[0].children[1].attrs["data-label"], "col_next");
  const buttons = rows.children.map(row => row.children[6].children[0]);
  assert.ok(buttons.every(button => !button.attrs.disabled));
  // Its confirmation does not promise a new 5-hour window.
  buttons.forEach(button => button.attrs.onclick());
  assert.deepEqual(asked, ["ignite_confirm_withheld: Gemini", "ignite_confirm: Gemini"]);
  assert.equal(rows.children[0].children[5].textContent, "normalwithheld_due");
  // No reading gives the window's reset.
  assert.equal(rows.children[0].children[2].textContent, "—");
  assert.equal(rows.children[1].children[5].textContent, "normal");
});

test("saving an account name refreshes it only to update the page", async () => {
  const calls = [];
  const ctx = context(["saveAccountName", "rereadConfig"], {
    rawConfig: {}, status: { accounts: [{ auth_index: "claude/a" }] }, API: "api",
    patchConfig: async () => "token", loadConfig: async () => {},
    api: async (method, path, body) => { calls.push([method, path, plain(body)]); return {}; },
    renderStatus: () => {}, loadHistory: () => {},
  });
  await ctx.saveAccountName({ auth_index: "claude/a" }, "A");
  // view: the refresh has Magpie refresh no account, so a Claude account
  // does not start Claude Code.
  assert.deepEqual(calls, [["POST", "api/refresh", { auth_index: "claude/a", view: true }]]);
});

test("a target whose ignition waits for Magpie says why", () => {
  const ctx = context(["targetStatus"], { translate: (key) => key, parseTime: () => null, fmtDateTime: String });
  assert.deepEqual(plain(ctx.targetStatus({ held: "unread", consecutive_failures: 0 })),
    { kind: "muted", text: "held_unread", title: "held_unread_note" });
  // A reset that is not known holds nothing back: every slot ignites.
  assert.equal(ctx.targetStatus({ held: "reset_unknown", consecutive_failures: 0 }).text, "normal");
  assert.equal(ctx.targetStatus({ consecutive_failures: 0 }).text, "normal");
});

test("a target paused while Magpie cannot read the account says so over earlier failures", () => {
  const ctx = context(["targetStatus"], { translate: (key) => key, parseTime: (v) => (v ? new Date(v) : null), fmtDateTime: String });
  assert.deepEqual(plain(ctx.targetStatus({ unread: "sign_in", unread_reason: "sign in again in magpie", consecutive_failures: 1, last_error: "HTTP 500" })),
    { kind: "muted", text: "paused_sign_in", title: "sign in again in magpie · paused_sign_in_note" });
  assert.equal(ctx.targetStatus({ unread: "unreadable", consecutive_failures: 3, circuit_until: "2026-12-01T12:00:00Z" }).text, "paused_unreadable");
  // Readable again: the failures show.
  assert.equal(ctx.targetStatus({ consecutive_failures: 1, last_error: "HTTP 500" }).text, "failures");
});

test("a target that waits for Magpie to read its account says so over earlier failures", () => {
  const ctx = context(["targetStatus"], { translate: (key) => key, parseTime: (v) => (v ? new Date(v) : null), fmtDateTime: String });
  // Magpie has no card of the account, which failed twice before: the
  // engine holds its ignition (held: unread) without an unread mark.
  assert.deepEqual(plain(ctx.targetStatus({ held: "unread", consecutive_failures: 2, last_error: "HTTP 500" })),
    { kind: "muted", text: "held_unread", title: "held_unread_note" });
  // An open circuit still shows with its end.
  assert.equal(ctx.targetStatus({ held: "unread", consecutive_failures: 3, circuit_until: "2026-12-01T12:00:00Z" }).kind, "failure");
});

test("an agy-cli account Magpie reads only when asked shows its reading, says when it has none, and its refresh says what it costs", () => {
  const cards = saveNode("DIV"), refreshAll = saveNode("BUTTON");
  const element = (tag, attrs = {}, children = []) => {
    const node = saveNode(tag.toUpperCase(), attrs);
    if (attrs.text) node.textContent = attrs.text;
    children.filter(Boolean).forEach(child => node.appendChild(child));
    return node;
  };
  const gemini = (pin, windows) => ({ key: "antigravity:" + pin + ":antigravity:gemini-models", label: "Gemini", source_label: "Gemini", windows });
  const ctx = context(["renderAccounts", "agyQuotaHint", "groupLimits", "accountLimited", "watchLimits", "hiddenGroups", "groupHidden"], {
    actions: {},
    accountDrag: null, accountsBehind: false, SENSITIVE: "account-sensitive",
    status: { accounts: [
      { name: "a", auth_index: "agy-cli/1", provider: "antigravity", title: "Antigravity", plan: "Pro", read_when_asked: true, groups: [
        gemini("agy-cli/1", [{ id: "gemini-5h", remaining: 40, read_at: "2026-12-14T08:00:00Z" }]),
      ] },
      { name: "b", auth_index: "agy-cli/2", provider: "antigravity", title: "Antigravity", plan: "Pro", read_when_asked: true, usage_not_read: true, groups: [
        gemini("agy-cli/2", []),
      ] },
    ] },
    rawConfig: {}, masked: false, renderAccountSettings: () => {}, accountWeight: () => 1,
    fmtWeight: String, parseTime: () => null, $: id => id === "refresh-all" ? refreshAll : cards,
    clear: node => { node.textContent = ""; }, el: element,
    translate: (key, value) => value === undefined ? key : key + ": " + value,
    maskedNodes: text => [element("span", { text })], providerTitle: () => "Antigravity",
    quotaRow: (group, w) => element("div", { class: "quota-row", text: w.id }), freshness: () => null,
    snapshotButton: label => element("button", { "aria-label": label }),
  });
  ctx.renderAccounts();
  const [read, unread] = cards.children;
  const blocks = card => card.children.filter(node => node.attrs.class === "quota-group").map(block => block.children.map(node => node.textContent));
  assert.deepEqual(blocks(read), [["gemini-5h"]]);
  assert.deepEqual(blocks(unread), [["usage_not_read", "usage_not_read_note"]]);
  for (const card of [read, unread]) {
    const refresh = card.children.at(-1).children.at(-1).children[0];
    assert.equal(refresh.textContent, "refresh");
    assert.equal(refresh.attrs.title, "refresh_asked");
  }
  // Refreshing all accounts does not read them, and its title says so.
  assert.equal(refreshAll.title, "refresh_all_asked");
});

test("an agy usage refusal with an ACP tier has one localized explanation on the card and on refresh", async () => {
  const reason = "agy's usage command reports that this account is not eligible for Antigravity, while agy acp names a tier for it (Google AI Pro).";
  const previous = "Magpie 上次读取这个账号的额度失败：" + reason.slice(0, 120) + "…";
  const refresh = "Magpie 这次没有读到新额度：" + ("读取失败：" + reason).slice(0, 120) + "；" + previous;
  const cards = saveNode("DIV"), toasts = [];
  const account = { name: "a", auth_index: "agy-cli/1", provider: "antigravity", title: "Antigravity", error: refresh,
    groups: [{ source_label: "Gemini", windows: [{ id: "gemini-5h" }, { id: "gemini-weekly" }] }] };
  const ctx = context(["renderAccounts", "agyQuotaHint", "groupLimits", "accountLimited", "watchLimits", "translate", "runAction"], {
    status: { accounts: [account] }, actions: {}, API: "api", lang: "zh", masked: false, SENSITIVE: "sensitive",
    accountDrag: null, renderAccountSettings: () => {}, accountWeight: () => 1, hiddenGroups: () => [], groupHidden: () => false,
    $: () => cards, clear: node => { node.textContent = ""; }, maskedNodes: text => [{ textContent: text }],
    el: (tag, attrs = {}, children = []) => {
      const node = saveNode(tag, attrs);
      node.textContent = attrs.text || "";
      children.filter(Boolean).forEach(child => node.appendChild(child));
      return node;
    },
    quotaRow: (_, w) => ({ textContent: w.id }), freshness: () => null, snapshotButton: () => null,
    api: async () => ({ ok: false, error: refresh }), loadHistory: () => {}, toast: text => toasts.push(text),
  });
  vm.runInContext(pageVar("I18N"), ctx);
  const error = () => cards.children[0].children.find(node => node.attrs.class === "error-text");
  const hint = "额度查询被拒绝，不代表无法聊天";
  ctx.renderAccounts();
  assert.equal(error().textContent, hint);
  assert.equal(error().attrs.title, refresh);
  assert.match(cards.textContent, /gemini-5hgemini-weekly/);
  ctx.actions["refresh:agy-cli/1"].button.attrs.onclick();
  await new Promise(setImmediate);
  assert.deepEqual(toasts, [hint]);

  ctx.masked = true;
  ctx.lang = "en";
  account.error = previous;
  account.groups = [];
  ctx.renderAccounts();
  assert.equal(error().textContent, "Quota check denied. Chat may still work.");
  assert.equal(error().attrs.title, null);
  assert.doesNotMatch(cards.textContent, /gemini-|agy's/);
  account.error = "Magpie 刷新额度失败：这个账号刚刷新过，请稍后再试；" + previous;
  ctx.renderAccounts();
  assert.match(error().textContent, /请稍后再试；Quota check denied/);
  account.error = "Magpie 上次读取这个账号的额度失败：agy reports that this account is not eligible for Antigravity.";
  ctx.renderAccounts();
  assert.equal(error().textContent, account.error);
});

// ---- Limit records of Magpie in place of a refused quota query ----

const AGY_REFUSAL = "Magpie 上次读取这个账号的额度失败：agy's usage command reports that this account is not eligible for Antigravity, while agy acp names a tier for it (Google AI Pro).";

// An agy-cli account whose query was refused, as the status gives it: its
// declared groups without windows, and the error.
function refusedAccount(notices, fields = {}) {
  const group = (key, label, limit_notices) => ({ key: "antigravity:agy-cli/1:antigravity:" + key, label: label + "#me", source_label: label, windows: null, ...(limit_notices ? { limit_notices } : {}) });
  return { name: "a", auth_index: "agy-cli/1", provider: "antigravity", title: "Antigravity#me", email: "me@example.com", plan: "Google AI Pro",
    read_when_asked: true, error: AGY_REFUSAL,
    groups: [group("gemini-models", "Gemini", notices), group("claude-and-gpt-models", "Claude / GPT")], ...fields };
}

// The cards drawn by the page's own functions, at a clock the test sets.
function limitContext(accounts, globals = {}) {
  const cards = saveNode("DIV"), timers = [], toasts = [], clock = { now: Date.parse("2027-02-01T12:00:00Z") };
  class FakeDate extends Date {
    constructor(...args) { if (args.length) super(...args); else super(clock.now); }
    static now() { return clock.now; }
  }
  const element = (tag, attrs = {}, children = []) => {
    const node = saveNode(tag.toUpperCase(), attrs);
    if (attrs.text) node.textContent = attrs.text;
    children.filter(Boolean).forEach(child => node.appendChild(typeof child === "string" ? { textContent: child, attrs: {}, children: [] } : child));
    return node;
  };
  const ctx = context(["renderAccounts", "agyQuotaHint", "groupLimits", "accountLimited", "watchLimits", "hiddenGroups", "hiddenList", "groupHidden", "quotaRow",
    "quotaLevel", "quotaThresholds", "windowName", "freshness", "unreadNote", "accountAlias", "translate", "runAction", "parseTime", "pad", "shifted",
    "offsetSeconds", "zoneSet", "fmtDateTimeDay", "fmtCountdown"], {
    Date: FakeDate, LEVEL_EPSILON: 1e-6, lang: "zh", masked: false, SENSITIVE: "account-sensitive", API: "api", actions: {},
    status: { timezone: "Asia/Shanghai", utc_offset_seconds: 28800, config: {}, accounts }, accountDrag: null, accountsBehind: false,
    renderAccountSettings: () => {}, accountWeight: () => 1, fmtWeight: String, fmtAgo: () => "ago", fmtDateTime: String,
    $: () => cards, clear: node => { node.textContent = ""; }, el: element, badge: (_, text) => element("span", { text }),
    maskedNodes: text => [element("span", { text })], providerTitle: () => "Antigravity",
    snapshotButton: label => element("button", { "aria-label": label }),
    setTimeout: (fn, ms) => timers.push({ fn, ms }), clearTimeout: id => { timers[id - 1].cleared = true; },
    loadHistory: () => {}, toast: text => toasts.push(text), ...globals,
  });
  vm.runInContext(pageVar("I18N"), ctx);
  const all = (node, cls) => [...((node.attrs?.class || "").split(" ").includes(cls) ? [node] : []), ...(node.children || []).flatMap(n => all(n, cls))];
  const texts = cls => all(cards, cls).map(node => node.textContent);
  return { ctx, cards, timers, toasts, clock, all: cls => all(cards, cls), texts };
}

const NEON = { model: "gemini-4-neon", until: "2027-02-03T14:48:17.123456Z" };

test("a limit record stands in for a refused quota query, naming its model, estimated recovery and source", () => {
  const accounts = [refusedAccount([NEON])], before = JSON.stringify(accounts);
  const { ctx, all, texts } = limitContext(accounts);
  ctx.renderAccounts();
  assert.deepEqual(texts("quota-name"), ["gemini-4-neon"]);
  assert.deepEqual(texts("quota-percent"), ["0%"]);
  assert.deepEqual(texts("quota-reset"), ["预计恢复 02/03 周三 22:48"]);
  assert.deepEqual(texts("quota-countdown"), ["2d 2h"]);
  const bar = all("quota-bar")[0];
  assert.equal(bar.attrs.class, "quota-bar bar-empty bar-limited");
  assert.equal(bar.attrs["aria-valuenow"], "0");
  assert.equal(bar.attrs["aria-label"], "Gemini#me gemini-4-neon 剩余");
  // Neither a reading's source nor the time of one.
  assert.deepEqual(texts("group-foot"), ["来自 Magpie 限额记录，仅限所列模型"]);
  assert.deepEqual(texts("source"), []);
  // The refusal stays, without saying that chat may still work.
  assert.deepEqual(texts("error-text"), ["额度查询被拒绝"]);
  assert.equal(all("error-text")[0].attrs.title, AGY_REFUSAL);
  assert.equal(all("account-tools")[0].children[0].textContent, "刷新");
  // The status stays as it was: no window the chart or totals could take.
  assert.equal(JSON.stringify(accounts), before);

  ctx.lang = "en";
  ctx.masked = true;
  ctx.renderAccounts();
  assert.deepEqual(texts("quota-name"), ["gemini-4-neon"]);
  assert.deepEqual(texts("quota-reset"), ["est. 02/03 Wed 22:48"]);
  assert.deepEqual(texts("group-foot"), ["From Magpie's limit records, listed models only"]);
  assert.deepEqual(texts("error-text"), ["Quota check denied."]);
  assert.equal(all("error-text")[0].attrs.title, null);
  assert.equal(all("quota-bar")[0].attrs["aria-label"], "Account 1 gemini-4-neon remaining");
});

test("limit records list each model once, the earliest recovery first, and leave out malformed ones", () => {
  const long = "gemini-" + "very-long-name-".repeat(8) + "preview";
  const { ctx, texts } = limitContext([refusedAccount([
    { model: long, until: "2027-02-05T00:00:00Z" }, NEON, { model: "gemini-4-neon", until: "2027-02-02T00:00:00Z" },
    { model: "gemini-4-pro", until: "2027-02-01T12:30:00Z" },
    null, {}, { model: "", until: NEON.until }, { model: "a", until: "soon" }, { model: "b" }, { model: "c", until: 1900000000000 }, { model: 5, until: NEON.until },
  ])]);
  ctx.renderAccounts();
  assert.deepEqual(texts("quota-name"), ["gemini-4-pro", "gemini-4-neon", long]);
  assert.deepEqual(texts("quota-countdown"), ["30m", "2d 2h", "3d 12h"]);
  assert.equal(texts("group-foot").length, 1);
  // Two groups with records each name themselves and their source.
  const account = refusedAccount([NEON]);
  account.groups[1].limit_notices = [{ model: "claude-x", until: NEON.until }];
  ctx.status.accounts = [account];
  ctx.renderAccounts();
  assert.deepEqual(texts("group-title"), ["Gemini", "Claude / GPT"]);
  assert.deepEqual(texts("quota-name"), ["gemini-4-neon", "claude-x"]);
  assert.equal(texts("group-foot").length, 2);
  // A name too long for the card wraps.
  const css = fs.readFileSync(path.join(__dirname, "page.css"), "utf8");
  assert.match(css, /\.card\.account \{[^}]*overflow-wrap: anywhere;/);
  assert.match(css, /\.quota-row-head \{[^}]*flex-wrap: wrap;/);
});

test("a limit record ends at its time without a new status, and the plain hint comes back", () => {
  const { ctx, timers, clock, texts } = limitContext([refusedAccount([NEON, { model: "gemini-4-pro", until: "2027-02-01T12:30:00Z" }])]);
  ctx.renderAccounts();
  assert.equal(timers.at(-1).ms, 30 * 60000);
  clock.now = Date.parse("2027-02-01T12:30:00Z");
  timers.at(-1).fn();
  assert.deepEqual(texts("quota-name"), ["gemini-4-neon"]);
  assert.equal(timers.length, 2);
  // A later status with another time moves the row and the timer.
  ctx.status.accounts = [refusedAccount([{ model: "gemini-4-neon", until: "2027-03-20T00:00:00Z" }])];
  ctx.renderAccounts();
  assert.equal(timers[1].cleared, true);
  assert.deepEqual(texts("quota-reset"), ["预计恢复 03/20 周六 08:00"]);
  // setTimeout fires at once for a longer time.
  assert.equal(timers.at(-1).ms, 2147483647);
  clock.now = Date.parse("2027-03-20T00:00:00Z");
  timers.at(-1).fn();
  assert.deepEqual(texts("quota-row"), []);
  assert.deepEqual(texts("group-foot"), []);
  assert.deepEqual(texts("error-text"), ["额度查询被拒绝，不代表无法聊天"]);
  assert.equal(timers.length, 3);
});

test("readings, hidden groups and other account states leave limit records out", () => {
  const { ctx, cards, timers, texts } = limitContext([]);
  const draw = (account, config = {}) => {
    ctx.status = { ...ctx.status, config, accounts: [account] };
    ctx.renderAccounts();
  };
  const plainHint = ["额度查询被拒绝，不代表无法聊天"];
  // Without a record the card is as before.
  for (const notices of [undefined, null, [], "gemini-4-neon"]) {
    draw(refusedAccount(notices));
    assert.deepEqual([texts("quota-row"), texts("error-text")], [[], plainHint]);
  }
  // A reading kept from before wins.
  const read = refusedAccount([NEON]);
  read.groups[0].windows = [{ id: "gemini-weekly", short: "7d", kind: "7d", remaining: 40, reset: "2027-02-03T14:48:17Z", source: "active", read_at: "2027-02-01T08:00:00Z" }];
  draw(read);
  assert.deepEqual([texts("quota-name"), texts("quota-percent"), texts("error-text")], [["7 天窗口"], ["40%"], plainHint]);
  assert.deepEqual(texts("bar-limited"), []);
  assert.deepEqual(texts("quota-reset"), ["02/03 周三 22:48"]);
  // A hidden group: the card stays, with the plain hint.
  draw(refusedAccount([NEON]), { hidden_groups: ["antigravity|Gemini"] });
  assert.equal(cards.children.length, 1);
  assert.deepEqual([texts("quota-row"), texts("error-text")], [[], plainHint]);
  draw(refusedAccount([NEON]), { hidden_groups: ["antigravity|Claude / GPT"] });
  assert.deepEqual(texts("quota-name"), ["gemini-4-neon"]);
  // Not read yet, withheld, signed out, suspended, another service.
  for (const fields of [{ usage_not_read: true }, { usage_withheld: true }, { credential_problem: "auth" },
    { credential_problem: "suspended", credential_blocked: true }, { provider: "codex" }]) {
    draw(refusedAccount([NEON], fields));
    assert.deepEqual(texts("quota-row"), [], JSON.stringify(fields));
  }
  assert.equal(timers.filter(t => !t.cleared).length, 0);
});

test("a refresh whose card shows a limit record keeps its other errors and does not say chat may still work", async () => {
  const busy = "Magpie 刷新额度失败：这个账号刚刷新过，请稍后再试";
  const { ctx, toasts, all, texts } = limitContext([refusedAccount([NEON], { error: busy + "；" + AGY_REFUSAL })]);
  const requests = [];
  let next = null;
  ctx.api = async (...args) => { requests.push(args.slice(0, 2)); return { ok: false, error: busy + "；" + AGY_REFUSAL, status: next }; };
  ctx.useStatus = data => { ctx.status = data; ctx.renderAccounts(); };
  const refresh = async () => { all("account-tools")[0].children[0].attrs.onclick(); await new Promise(setImmediate); };
  ctx.renderAccounts();
  assert.deepEqual(texts("error-text"), [busy + "；额度查询被拒绝"]);
  assert.deepEqual(requests, []);
  await refresh();
  assert.equal(toasts.pop(), busy + "；额度查询被拒绝");
  // The toast goes by the status that came with the result.
  next = { ...ctx.status, accounts: [refusedAccount()] };
  await refresh();
  assert.equal(toasts.pop(), busy + "；额度查询被拒绝，不代表无法聊天");
  next = { ...ctx.status, accounts: [refusedAccount([NEON], { error: "network down" })] };
  await refresh();
  assert.equal(toasts.pop(), busy + "；额度查询被拒绝");
  assert.deepEqual(texts("error-text"), ["network down"]);
  assert.deepEqual(texts("quota-name"), ["gemini-4-neon"]);
  assert.deepEqual(requests, Array(3).fill(["POST", "api/refresh"]));
});

test("the foot of a group gives the source and who read its latest reading when", () => {
  const ctx = context(["freshness", "parseTime"], {
    el: (tag, attrs = {}, children = []) => { const node = saveNode(tag.toUpperCase(), attrs); if (attrs.text) node.textContent = attrs.text; children.forEach(c => node.appendChild(c)); return node; },
    fmtAgo: date => date.toISOString(), fmtDateTime: date => "at " + date.toISOString(),
    translate: (key, value) => value === undefined ? key : key + ": " + value,
  });
  // A reading from Magpie gives the time Magpie read it, with its source.
  let foot = ctx.freshness({ windows: [
    { observed_at: "2026-12-14T10:00:00Z", read_at: "2026-12-14T08:00:00Z", source: "active" },
    { observed_at: "2026-12-14T10:00:00Z", read_at: "2026-12-14T07:00:00Z", source: "active" },
  ] });
  assert.equal(foot.textContent, "source_activeread_by_magpie: 2026-12-14T08:00:00.000Z");
  assert.equal(foot.children[0].attrs.class, "source source-active");
  assert.equal(foot.children[1].attrs.title, "at 2026-12-14T08:00:00.000Z");
  foot = ctx.freshness({ windows: [{ observed_at: "2026-12-14T10:00:00Z", read_at: "2026-12-14T09:40:00Z", source: "passive" }] });
  assert.equal(foot.textContent, "source_passiveread_by_magpie: 2026-12-14T09:40:00.000Z");
  assert.equal(foot.children[0].attrs.class, "source source-passive");
  // Lamplighter's own query, and another passive reading.
  assert.equal(ctx.freshness({ windows: [{ observed_at: "2026-12-14T10:00:00Z", source: "active" }] }).textContent,
    "source_activequeried_by_lamplighter: 2026-12-14T10:00:00.000Z");
  assert.equal(ctx.freshness({ windows: [{ observed_at: "2026-12-14T10:00:00Z", source: "passive" }] }).textContent,
    "source_passiveread_passive: 2026-12-14T10:00:00.000Z");
  // A zero read_at is no reading from Magpie.
  assert.equal(ctx.freshness({ windows: [{ observed_at: "2026-12-14T10:00:00Z", read_at: "0001-01-01T00:00:00Z", source: "active" }] }).textContent,
    "source_activequeried_by_lamplighter: 2026-12-14T10:00:00.000Z");
  // The label and the time are of the latest reading's window.
  foot = ctx.freshness({ windows: [
    { observed_at: "2026-12-14T10:00:00Z", read_at: "2026-12-14T08:00:00Z", source: "active" },
    { observed_at: "2026-12-14T09:00:00Z", source: "passive" },
  ] });
  assert.equal(foot.textContent, "source_passiveread_passive: 2026-12-14T09:00:00.000Z");
  assert.equal(ctx.freshness({ windows: [] }), null);
  const vmCtx = vm.createContext({});
  vm.runInContext(pageVar("I18N"), vmCtx);
  const want = {
    zh: { read_by_magpie: "Magpie 读取于 {0}", queried_by_lamplighter: "Lamplighter 查询于 {0}", read_passive: "读取于 {0}" },
    en: { read_by_magpie: "read by Magpie {0}", queried_by_lamplighter: "queried by Lamplighter {0}", read_passive: "read {0}" },
  };
  for (const lang of ["zh", "en"]) {
    for (const [key, text] of Object.entries(want[lang])) assert.equal(vm.runInContext("I18N." + lang + "." + key, vmCtx), text, lang + " " + key);
    for (const key of ["updated", "read_at"]) assert.equal(vm.runInContext("I18N." + lang + "." + key, vmCtx), undefined, lang + " " + key);
  }
});

test("a reading from Magpie that repeats the drawn value does not load the chart again", () => {
  const now = Date.now() / 1000;
  const ctx = context(["historyBehind", "parseTime"], {
    sampleStep: () => 60, historyWindow: "5h",
    history: { to: new Date(now * 1000).toISOString(), series: [{ group: "g", window: "w", points: [[now - 7200, 40, 0]] }] },
    status: { accounts: [{ groups: [{ key: "g", windows: [] }] }] },
  });
  const windows = ctx.status.accounts[0].groups[0].windows;
  const observed = new Date((now - 60) * 1000).toISOString();
  windows[0] = { id: "w", kind: "5h", remaining: 40, source: "active", observed_at: observed, read_at: new Date((now - 7200) * 1000).toISOString() };
  assert.equal(ctx.historyBehind(), false);
  windows[0].remaining = 30;
  assert.equal(ctx.historyBehind(), true);
  // Lamplighter's own query after the last sample does.
  windows[0] = { id: "w", kind: "5h", remaining: 40, source: "active", observed_at: observed };
  assert.equal(ctx.historyBehind(), true);
  // A zero read_at is no reading from Magpie: the query loads the chart.
  windows[0].read_at = "0001-01-01T00:00:00Z";
  assert.equal(ctx.historyBehind(), true);
  delete windows[0].read_at;
  windows[0].source = "passive";
  assert.equal(ctx.historyBehind(), false);
});

test("a target of an account Magpie reads only when asked is normal, and its confirmation promises no new window", () => {
  const ctx = context(["targetStatus"], { translate: (key) => key, parseTime: () => null, fmtDateTime: String });
  assert.deepEqual(plain(ctx.targetStatus({ read_when_asked: true, consecutive_failures: 0 })),
    { kind: "success", text: "normal" });
  const vmCtx = vm.createContext({});
  vm.runInContext(pageVar("I18N"), vmCtx);
  for (const lang of ["zh", "en"]) {
    for (const key of ["read_by_magpie", "usage_not_read", "usage_not_read_note", "refresh_asked", "refresh_all_asked"]) {
      assert.ok(vm.runInContext("I18N." + lang + "." + key, vmCtx), lang + " " + key);
    }
    const confirm = vm.runInContext("I18N." + lang + ".ignite_confirm_unread", vmCtx);
    assert.ok(confirm.includes("{0}"), lang);
    assert.doesNotMatch(confirm, lang === "zh" ? /会开始一个新的/ : /This starts/, lang);
  }
});

test("account rows have no refresh button, and their name and weight fields line up", () => {
  const element = (tag, attrs = {}, children = []) => {
    const node = saveNode(tag.toUpperCase(), attrs);
    if (attrs.text) node.textContent = attrs.text;
    node.addEventListener = () => {};
    children.filter(Boolean).forEach(child => node.appendChild(child));
    return node;
  };
  const ctx = context(["makeAccountSetting"], {
    el: element, SENSITIVE: "account-sensitive", API: "api", translate: (key) => key,
    startAccountDrag: () => {}, saveAccountField: () => {},
  });
  const row = ctx.makeAccountSetting({ name: "a", provider: "antigravity", read_when_asked: true });
  // The handle, the service, the account, and the name and weight fields:
  // one grid track each, the same in every row.
  assert.deepEqual(row.children.map((n) => n.tagName), ["SPAN", "SPAN", "DIV", "LABEL", "LABEL"]);
  assert.equal(row.children.some((n) => n.tagName === "BUTTON"), false);
  assert.doesNotMatch(source, /account-refresh|showAccountRefresh/);
  const css = fs.readFileSync(path.join(__dirname, "page.css"), "utf8");
  const columns = css.match(/\.account-setting \{[^}]*grid-template-columns: ([^;]+);/)[1];
  assert.equal(columns, "10px 112px minmax(140px, 1fr) minmax(140px, 1fr) 148px");
  assert.doesNotMatch(css, /account-refresh/);
  // A single account keeps the weight field's track (visibility: hidden).
  assert.match(css, /\.account-weight-empty \{ visibility: hidden; \}/);
});

test("a group that loses its windows drops the cached histories", () => {
  const ctx = context(["bareGroups", "groupStates", "noteGroups", "hiddenGroups", "groupHidden"], { rawConfig: {}, historyCache: {}, historyPending: {}, historyGen: 0, lastGroups: null });
  const claude = (unread) => ({ provider: "claude", groups: [{ key: "claude:3:claude:main", source_label: "Claude", unread, windows: unread ? [] : [{ kind: "5h" }, { kind: "7d" }] }] });
  ctx.status = { config: {}, accounts: [claude(false)] };
  assert.equal(ctx.noteGroups(), false);
  ctx.historyCache["5h|12h"] = { data: { series: [] } };
  ctx.status = { config: {}, accounts: [claude(false)] };
  assert.equal(ctx.noteGroups(), false);
  assert.equal(Object.keys(ctx.historyCache).length, 1);
  // Magpie can no longer read the account.
  ctx.status = { config: {}, accounts: [claude(true)] };
  assert.equal(ctx.noteGroups(), true);
  assert.deepEqual(Object.keys(ctx.historyCache), []);
  // Still unread: kept.
  ctx.historyCache["5h|12h"] = { data: { series: [] } };
  assert.equal(ctx.noteGroups(), false);
  assert.equal(Object.keys(ctx.historyCache).length, 1);
  // The renders load the chart again with the cache dropped.
});

test("the day ticks of the chart follow the local calendar across a daylight saving change", () => {
  const ctx = context(["chartTicks", "offsetSeconds", "zoneSet", "unixDate", "fmtDay", "fmtClock", "shifted", "pad"], { status: { timezone: "America/New_York", utc_offset_seconds: -4 * 3600 } });
  vm.runInContext("var CHAR_W = 6.6;" + pageVar("TICK_STEPS") + pageVar("TICK_LABEL_W"), ctx);
  // A 4-day chart up to 2026-03-10 12:00 EDT; the clocks moved on 03/08.
  const to = Date.UTC(2026, 2, 10, 16) / 1000;
  const g = { from: to - 4 * 86400, to, plotW: 900 };
  const ticks = ctx.chartTicks(g);
  assert.deepEqual(plain(ticks.list.map(ticks.label)), ["03/07", "03/08", "03/09", "03/10"]);
  assert.deepEqual(plain(ticks.list.map((t) => ctx.fmtClock(ctx.unixDate(t)))), ["00:00", "00:00", "00:00", "00:00"]);
  // Hour ticks across the change: 02:00 does not exist that night.
  const night = { from: Date.UTC(2026, 2, 8, 5) / 1000, to: Date.UTC(2026, 2, 8, 9) / 1000, plotW: 900 };
  const hours = ctx.chartTicks(night);
  assert.deepEqual(plain(hours.list.map(hours.label)), ["00:00", "01:00", "03:00", "04:00", "05:00"]);
});

test("the ticks of the chart cover the hour a change back repeats", () => {
  const ctx = context(["chartTicks", "offsetSeconds", "zoneSet", "unixDate", "fmtDay", "fmtClock", "shifted", "pad"], { status: { timezone: "America/New_York", utc_offset_seconds: -4 * 3600 } });
  vm.runInContext("var CHAR_W = 6.6;" + pageVar("TICK_STEPS") + pageVar("TICK_LABEL_W"), ctx);
  // New York on 2026-11-01: 01:59:59 EDT is followed by 01:00 EST
  // (06:00Z). From the first 01:55 to the second.
  let ticks = ctx.chartTicks({ from: Date.UTC(2026, 10, 1, 5, 55) / 1000, to: Date.UTC(2026, 10, 1, 6, 55) / 1000, plotW: 950 });
  assert.deepEqual(plain(ticks.list.map(ticks.label)), ["01:00", "01:10", "01:20", "01:30", "01:40", "01:50"]);
  assert.equal(ticks.list[0], Date.UTC(2026, 10, 1, 6, 0) / 1000);
  // Ten minutes earlier: the first 01:50, then the hour again.
  ticks = ctx.chartTicks({ from: Date.UTC(2026, 10, 1, 5, 45) / 1000, to: Date.UTC(2026, 10, 1, 6, 45) / 1000, plotW: 950 });
  assert.deepEqual(plain(ticks.list.map(ticks.label)), ["01:50", "01:00", "01:10", "01:20", "01:30", "01:40"]);
  assert.deepEqual(plain(ticks.list.map((t) => t - ticks.list[0])), [0, 600, 1200, 1800, 2400, 3000]);
  // Hour ticks across the night: 01:00 twice.
  ticks = ctx.chartTicks({ from: Date.UTC(2026, 10, 1, 4) / 1000, to: Date.UTC(2026, 10, 1, 9) / 1000, plotW: 950 });
  assert.deepEqual(plain(ticks.list.map(ticks.label)), ["00:00", "01:00", "01:00", "02:00", "03:00", "04:00"]);
  // The 4-day chart over the change keeps one tick each midnight.
  const to = Date.UTC(2026, 10, 3, 17) / 1000;
  ticks = ctx.chartTicks({ from: to - 4 * 86400, to, plotW: 900 });
  assert.deepEqual(plain(ticks.list.map(ticks.label)), ["10/31", "11/01", "11/02", "11/03"]);
});

test("a history request sent before the cache is dropped stays out of it", async () => {
  const calls = [];
  const api = (method, url) => new Promise((resolve) => calls.push({ url, resolve }));
  const ctx = context(["fetchHistory", "historyKey", "bareGroups", "groupStates", "noteGroups", "hiddenGroups", "groupHidden"], {
    rawConfig: {}, historyCache: {}, historyPending: {}, historySeq: 0, historyGen: 0, lastGroups: null, API: "/api", api, HISTORY_TIMEOUT: 30000,
  });
  const claude = (unread) => ({ provider: "claude", groups: [{ key: "claude:3:claude:main", source_label: "Claude", unread, windows: unread ? [] : [{ kind: "5h" }, { kind: "7d" }] }] });
  ctx.status = { config: {}, accounts: [claude(false)] };
  ctx.noteGroups();
  // The 5h prefetch goes out while the account can be read.
  const old = ctx.fetchHistory("5h", "12h");
  // Magpie can no longer read the account: the cache is dropped.
  ctx.status = { config: {}, accounts: [claude(true)] };
  assert.equal(ctx.noteGroups(), true);
  // Switching to 5h does not join the old request.
  const fresh = ctx.fetchHistory("5h", "12h");
  assert.equal(calls.length, 2);
  calls[0].resolve({ series: [] });
  await old;
  assert.deepEqual(Object.keys(ctx.historyCache), []);
  calls[1].resolve({ series: [{ group: "claude:3:claude:main" }] });
  assert.equal((await fresh).series.length, 1);
  assert.equal(ctx.historyCache["5h|12h"].data.series.length, 1);
});

// ---- Connection, masking, key, actions and settings checks ----

test("status refreshes that fail twice in a row show since when the data stands, with a button to reload", async () => {
  const nodes = {}, header = [];
  let reloads = 0, answer = null;
  const element = (tag, attrs = {}, children = []) => {
    const node = saveNode(tag.toUpperCase(), attrs);
    if (attrs.text) node.textContent = attrs.text;
    node.onclick = attrs.onclick;
    children.filter(Boolean).forEach(child => node.appendChild(child));
    return node;
  };
  const ctx = context(["loadStatus", "renderStale", "parseTime"], {
    statusFailures: 0, STATUS_FAILURES_STALE: 2, contentReady: true,
    status: { now: "2026-12-16T06:30:00Z" },
    $: (id) => nodes[id] || (nodes[id] = Object.assign(saveNode("DIV", { id }), { hidden: true })),
    el: element, clear: node => { node.textContent = ""; }, translate: (key, value) => value === undefined ? key : key + ": " + value,
    fmtClock: (t) => t.toISOString().slice(11, 16), renderHeader: () => header.push(ctx.statusFailures),
    location: { reload: () => { reloads++; } },
    fetchStatus: () => answer ? Promise.resolve(answer) : Promise.reject(new TypeError("Failed to fetch")),
    useStatus: (data) => { ctx.status = data; },
  });
  await assert.rejects(ctx.loadStatus(), /Failed to fetch/);
  assert.equal(nodes["stale-notice"].hidden, true);
  await assert.rejects(ctx.loadStatus(), /Failed to fetch/);
  const box = nodes["stale-notice"];
  assert.equal(box.hidden, false);
  assert.match(box.textContent, /stale_notice: 06:30/);
  // The relative times of the header move on with each failure.
  assert.deepEqual(header, [1, 2]);
  const button = box.children.find((n) => n.tagName === "BUTTON");
  assert.equal(button.textContent, "reload");
  button.onclick();
  assert.equal(reloads, 1);
  // A 401 is the key's business, not the connection's.
  ctx.statusFailures = 0;
  ctx.fetchStatus = () => Promise.reject(new Error("unauthorized"));
  await assert.rejects(ctx.loadStatus(), /unauthorized/);
  await assert.rejects(ctx.loadStatus(), /unauthorized/);
  assert.equal(ctx.statusFailures, 0);
  // A status read again hides the notice; the page never reloads itself.
  ctx.statusFailures = 2;
  ctx.fetchStatus = () => Promise.resolve({ now: "2026-12-16T06:40:00Z" });
  await ctx.loadStatus();
  assert.equal(ctx.statusFailures, 0);
  assert.equal(box.hidden, true);
  assert.equal(reloads, 1);
  assert.doesNotMatch(source.match(/  function loadStatus\([^]*?\n  }/)[0], /reload/);
  // The notice has its place and its text in both languages.
  assert.match(pageHtml(), /<div id="stale-notice" class="notice notice-stale" role="alert" hidden><\/div>/);
  const vmCtx = vm.createContext({});
  vm.runInContext(pageVar("I18N"), vmCtx);
  for (const lang of ["zh", "en"]) {
    assert.match(vm.runInContext("I18N." + lang + ".stale_notice", vmCtx), /\{0\}/, lang);
    assert.ok(vm.runInContext("I18N." + lang + ".reload", vmCtx), lang);
  }
  // A stale header leaves out the next query, which would stay "soon".
  assert.match(source.match(/  function renderHeader\([^]*?\n  }/)[0], /if \(next && statusFailures < STATUS_FAILURES_STALE\)/);
  assert.match(source.match(/  function renderStatus\([^]*?\n  }/)[0], /renderStale\(\);/);
});

test("a status taken from any answer ends the connection notice, and the poll after a save does not count its failures", async () => {
  const nodes = {};
  const ctx = context(["loadStatus", "useStatus", "statusNewer", "renderStale", "parseTime"], {
    statusFailures: 0, STATUS_FAILURES_STALE: 2, contentReady: true,
    status: { now: "2026-12-16T06:30:00Z" },
    $: (id) => nodes[id] || (nodes[id] = Object.assign(saveNode("DIV", { id }), { hidden: true })),
    el: (tag, attrs = {}) => Object.assign(saveNode(tag.toUpperCase(), attrs), { text: attrs.text || "" }),
    clear: node => { node.textContent = ""; }, translate: (key, value) => value === undefined ? key : key + ": " + value,
    fmtClock: (t) => t.toISOString().slice(11, 16), renderHeader: () => {}, reportLanguage: () => {},
    renderStatus: () => ctx.renderStale(),
    fetchStatus: () => Promise.reject(new TypeError("Failed to fetch")),
  });
  // The poll after a save gives up after 4 seconds; a slow plugin is no
  // broken connection.
  await assert.rejects(ctx.loadStatus(4000, true), /Failed to fetch/);
  await assert.rejects(ctx.loadStatus(4000, true), /Failed to fetch/);
  assert.equal(ctx.statusFailures, 0);
  assert.equal(nodes["stale-notice"].hidden, true);
  assert.match(source.match(/  function pollApplied\([^]*?\n  }/)[0], /loadStatus\(POLL_TIMEOUT, true\)/);
  // Periodic refreshes count.
  await assert.rejects(ctx.loadStatus(), /Failed to fetch/);
  await assert.rejects(ctx.loadStatus(), /Failed to fetch/);
  assert.equal(nodes["stale-notice"].hidden, false);
  // The status of an action's answer ends the notice at once.
  assert.equal(ctx.useStatus({ now: "2026-12-16T06:35:00Z" }), true);
  assert.equal(ctx.statusFailures, 0);
  assert.equal(nodes["stale-notice"].hidden, true);
});

test("masking covers the names of Magpie's warm-up notice, account names and the pins of history series", () => {
  const element = (tag, attrs = {}, children = []) => ({ tag, ...attrs, children: (children || []).filter(Boolean) });
  const ctx = context(["accountSecrets", "maskedNodes", "warmupAccounts", "warmupNotice", "providerList", "providerTitle"], {
    SENSITIVE: "account-sensitive", el: element, document: { createTextNode: (text) => ({ text }) }, lang: "zh",
    translate: (key, value) => key === "warmup_notice" ? "预热：" + value + "。" : key,
    status: { providers: [{ id: "claude", title: "Claude" }], events: [], accounts: [
      { auth_index: "claude/1", provider: "claude", title: "Claude#averyveryverylongname…", email: "a@example.com", name: "claude-a.json",
        note: "averyveryverylongname-of-25\nsecond line", groups: [{ key: "claude:1:main", label: "Claude#averyveryverylongname…", source_label: "Claude" }] },
      { auth_index: "claude/2", provider: "claude", title: "Claude#work", email: "b@example.com", note: "work", groups: [] },
    ] },
    history: { events: [], series: [{ group: "claude:9:main", label: "Claude", source_label: "Claude", provider: "claude", auth_index: "claude/acct-secret-9" }] },
  });
  const secrets = ctx.accountSecrets();
  for (const name of ["averyveryverylongname-of-25", "work", "claude/acct-secret-9"]) assert.ok(secrets.includes(name), name + " in " + secrets.join(" "));
  assert.ok(!secrets.includes("second line"));
  // The tooltip of a row of a series whose account the status lacks.
  const tip = ctx.maskedNodes("　claude/acct-secret-9");
  assert.deepEqual(plain(tip.map((n) => [n.text, n.class === "account-sensitive"])), [["　", false], ["claude/acct-secret-9", true]]);
  // Each account name of the warm-up notice is in a span of its own, also
  // the saved name or the pin of an account the status does not list.
  const list = ctx.warmupAccounts(["claude/1", "claude/off", "claude/gone"], ctx.status.accounts, { "claude/off": "Spare" }, ctx.providerTitle);
  assert.deepEqual(plain(list), [
    { service: "Claude", name: "averyveryverylongname-of-25" }, { service: "", name: "Spare" }, { service: "", name: "claude/gone" },
  ]);
  const notice = ctx.warmupNotice(list);
  const flat = (n) => [n].concat(...(n.children || []).map(flat));
  const sensitive = flat(notice).filter((n) => n.class === "account-sensitive").map((n) => n.text);
  assert.deepEqual(sensitive, ["averyveryverylongname-of-25", "Spare", "claude/gone"]);
  const text = flat(notice).map((n) => n.text || "").join("");
  assert.equal(text, "!预热：Claude averyveryverylongname-of-25、Spare、claude/gone。");
  assert.match(source.match(/  function renderNotices\([^]*?\n  }/)[0], /warmupNotice\(warmup\)/);
});

test("while a save replaces the admin key, a 401 to a request with the old key neither asks for a key nor reloads", async () => {
  const asked = [], stored = { k: "lladm_old" };
  let answerPatch, answerPoll;
  const ctx = context(["api", "patchConfig", "keepSaved", "useKey"], {
    key: "lladm_old", replacingKey: "", PAGE_TOKEN: "", KEY_STORE: "k", CONFIG_API: "api/config", window: {},
    PAGE_STATE_KEYS: ["mask_accounts"], savedTokens: [], pendingOrder: null, rawConfig: {},
    newConfigToken: () => "t1", translate: (k) => k, setTimeout, clearTimeout,
    askForKey: (message) => asked.push(message),
    localStorage: { setItem: (k, v) => { stored[k] = v; } },
    fetch: (path, opts) => new Promise((resolve) => {
      const answer = (code, body) => resolve({ status: code, ok: code < 300, json: async () => body });
      if (opts.method === "PATCH") answerPatch = answer; else answerPoll = answer;
    }),
  });
  const save = ctx.patchConfig({ admin_key: "lladm_new" });
  assert.equal(ctx.replacingKey, "lladm_old");
  const poll = ctx.api("GET", "api/status");
  // The plugin uses the new key before the answer to the save arrives.
  answerPoll(401, { error: "unauthorized" });
  await assert.rejects(poll, /unauthorized/);
  assert.deepEqual(asked, []);
  answerPatch(200, { admin_key: "lladm_new" });
  assert.equal(await save, "t1");
  assert.equal(ctx.key, "lladm_new");
  assert.equal(stored.k, "lladm_new");
  assert.equal(ctx.replacingKey, "");
  // A 401 to the save itself tells the key is invalid.
  const refused = ctx.patchConfig({ admin_key: "lladm_newer" });
  answerPatch(401, { error: "unauthorized" });
  await assert.rejects(refused, /unauthorized/);
  assert.deepEqual(asked, ["key_invalid"]);
  assert.equal(ctx.key, "lladm_new");
  assert.equal(ctx.replacingKey, "");
  // Other saves leave the 401 handling as it is.
  const other = ctx.api("GET", "api/status");
  answerPoll(401, { error: "unauthorized" });
  await assert.rejects(other, /unauthorized/);
  assert.deepEqual(asked, ["key_invalid", "key_invalid"]);
  // Both ways to replace the key save it through patchConfig, which takes
  // the new key: the button, and turning the page on, which adds a key.
  assert.doesNotMatch(source.match(/  function generateAdminKey\([^]*?\n  }/)[0], /useKey/);
  assert.match(source.match(/  function saveField\([^]*?\n  }/)[0], /return patchConfig\(patch\)/);
});

test("a status refresh keeps the confirmation and the request under way of the buttons it draws again", async () => {
  const rows = saveNode("TBODY"), card = saveNode("DIV"), note = saveNode("P"), slots = saveNode("P");
  const toasts = [], requests = [];
  let now = 1000;
  const element = (tag, attrs = {}, children = []) => {
    const node = saveNode(tag.toUpperCase(), attrs);
    if (attrs.text) node.textContent = attrs.text;
    node.disabled = !!attrs.disabled;
    children.filter(Boolean).forEach(child => node.appendChild(child));
    return node;
  };
  const ctx = context(["targetStatus", "renderTargets", "ignitionSlots", "ignitionSlotsText", "targetTime", "confirmed", "runAction"], {
    SANDBOXED: true, actions: {}, API: "api", lang: "zh", Date: class extends Date { static now() { return now; } },
    status: { config: { ignition: { enabled: true, start_hour: 7, end_hour: 23 } }, targets: [{ key: "codex:1:gpt", label: "GPT", consecutive_failures: 0 }] },
    $: id => ({ targets: rows, "ignition-card": card, "ignition-note": note, "target-slots": slots })[id],
    clear: node => { node.textContent = ""; }, el: element, pad: String,
    translate: (key, value) => value === undefined ? key : key + ": " + value,
    shifted: d => d, zoneSet: () => true, groupTitle: (key, label) => label, parseTime: () => null, badge: (kind, text) => element("span", { class: kind, text }),
    maskedNodes: text => [element("span", { text })], fmtDateTime: String, fmtDateTimeDay: String,
    toast: (text) => toasts.push(text), loadHistory: () => {}, useStatus: () => {},
    api: () => new Promise((resolve) => requests.push(resolve)),
  });
  const button = () => rows.children[0].children[6].children[0];
  ctx.renderTargets();
  button().attrs.onclick();
  assert.equal(toasts.length, 1);
  // The status arrives between the two clicks.
  ctx.renderTargets();
  now += 3000;
  button().attrs.onclick();
  assert.equal(requests.length, 1);
  assert.equal(button().disabled, true);
  // Drawn again while the request is under way, the button stays disabled.
  ctx.renderTargets();
  assert.equal(button().disabled, true);
  requests[0]({ ok: true });
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(button().disabled, false);
  ctx.renderTargets();
  assert.equal(button().disabled, false);
  // The refresh of a card keeps its state by account the same way.
  const accounts = source.match(/  function renderAccounts\([^]*?\n  }/)[0];
  assert.match(accounts, /"refresh:" \+ account\.auth_index/);
  assert.match(accounts, /disabled: !!refreshState\.busy/);
});

test("a status older than the one shown is dropped, and the language report takes its status like any other", async () => {
  const drawn = [];
  const ctx = context(["useStatus", "statusNewer", "parseTime"], {
    status: { now: "2026-12-16T06:30:02Z", n: 2 }, renderStatus: () => drawn.push(ctx.status.n), reportLanguage: () => {},
  });
  assert.equal(ctx.useStatus({ now: "2026-12-16T06:30:01Z", n: 1 }), false);
  assert.equal(ctx.status.n, 2);
  assert.deepEqual(drawn, []);
  assert.equal(ctx.useStatus({ now: "2026-12-16T06:30:02Z", n: 3 }), true);
  assert.equal(ctx.useStatus({ now: "2026-12-16T06:30:05Z", n: 4 }), true);
  assert.deepEqual(drawn, [3, 4]);
  // A status 5 minutes older or more comes from a clock set back.
  assert.equal(ctx.useStatus({ now: "2026-12-16T06:25:06Z", n: 7 }), false);
  assert.equal(ctx.useStatus({ now: "2026-12-16T06:25:05Z", n: 8 }), true);
  // A status without a time, or the first one, is taken.
  assert.equal(ctx.useStatus({ n: 5 }), true);
  ctx.status = null;
  assert.equal(ctx.useStatus({ now: "2026-12-16T06:00:00Z", n: 6 }), true);
  const used = [];
  const report = context(["reportLanguage"], {
    status: { language: "zh" }, lang: "en", reportingLanguage: false, API: "api",
    api: async () => ({ status: { language: "en" } }), useStatus: (data) => used.push(data),
  });
  report.reportLanguage();
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(plain(used), [{ language: "en" }]);
  // Every status the page takes goes through useStatus.
  assert.doesNotMatch(source, /status = data\.status/);
});

test("a quota group that leaves the status, or comes back to it with windows, drops the cached histories", () => {
  const ctx = context(["groupStates", "bareGroups", "noteGroups", "hiddenGroups", "groupHidden"], { rawConfig: {}, historyCache: {}, historyPending: {}, historyGen: 0, lastGroups: null });
  const codex = { provider: "codex", groups: [{ key: "codex:1:gpt", source_label: "GPT", windows: [{ kind: "5h" }, { kind: "7d" }] }] };
  const claude = (unread) => ({ provider: "claude", groups: [{ key: "claude:1:main", source_label: "Claude", unread, windows: unread ? [] : [{ kind: "5h" }] }] });
  const cached = () => { ctx.historyCache["7d|1mo"] = { data: { series: [] } }; };
  ctx.status = { config: {}, accounts: [codex, claude(false)] };
  assert.equal(ctx.noteGroups(), false);
  cached();
  // An account whose monitoring is turned off, or that is deleted, leaves.
  ctx.status = { config: {}, accounts: [claude(false)] };
  assert.equal(ctx.noteGroups(), true);
  assert.deepEqual(Object.keys(ctx.historyCache), []);
  // Magpie cannot read the account, then can again.
  cached();
  ctx.status = { config: {}, accounts: [claude(true)] };
  assert.equal(ctx.noteGroups(), true);
  cached();
  assert.equal(ctx.noteGroups(), false);
  assert.equal(Object.keys(ctx.historyCache).length, 1);
  ctx.status = { config: {}, accounts: [claude(false)] };
  assert.equal(ctx.noteGroups(), true);
  assert.equal(ctx.historyGen, 3);
  // A new account comes in.
  cached();
  ctx.status = { config: {}, accounts: [claude(false), codex] };
  assert.equal(ctx.noteGroups(), true);
  // A window an account no longer reports keeps the cache: its history
  // still shows it as inactive.
  cached();
  ctx.status = { config: {}, accounts: [claude(false), { provider: "codex", groups: [{ key: "codex:1:gpt", source_label: "GPT", windows: [{ kind: "5h" }] }] }] };
  assert.equal(ctx.noteGroups(), false);
  assert.equal(Object.keys(ctx.historyCache).length, 1);
  assert.match(source, /var dropped = noteGroups\(\);\n\s*if \(\(renderWindowButtons\(\) \|\| dropped\) && \(history \|\| historyLoading\)\) loadHistory\(dropped\);/);
});

test("a save leaves out number fields of its key that are not valid, and the thresholds save only all valid", async () => {
  const number = (name, value, valid = true) => ({ name, type: "number", value: String(value), checked: false, validationMessage: valid ? "" : name + " is out of range",
    getAttribute: () => null, hasAttribute: () => false, checkValidity: () => valid });
  const inputs = [
    { name: "ignition.enabled", type: "checkbox", value: "on", checked: false, getAttribute: () => null, hasAttribute: () => false, checkValidity: () => true },
    number("ignition.start_hour", "7.5", false), number("ignition.end_hour", 20),
    number("notice_threshold", 150, false), number("low_threshold", 15), number("critical_threshold", 10),
  ];
  const elements = Object.assign(inputs.slice(), Object.fromEntries(inputs.map((i) => [i.name, i])));
  const ctx = context(["topKey", "inputTop", "setPath", "captureIntent", "buildPatch", "thresholdsInOrder", "invalidThreshold"], {
    $: () => ({ elements }), THRESHOLDS: ["notice_threshold", "low_threshold", "critical_threshold"],
    rawConfig: { ignition: { enabled: true, start_hour: 7, end_hour: 22 } }, status: { config: {} },
  });
  const intent = ctx.captureIntent(["ignition"]);
  assert.deepEqual(plain(ctx.buildPatch("ignition", intent)), { ignition: { enabled: false, start_hour: 7, end_hour: 20 } });
  // The field left out keeps its draft.
  assert.equal(intent.submitted.includes(inputs[1]), false);
  assert.deepEqual(plain(ctx.buildPatch("ignition")), { ignition: { enabled: false, start_hour: 7, end_hour: 20 } });
  assert.equal(ctx.invalidThreshold(), inputs[3]);
  inputs[3].checkValidity = () => true;
  assert.equal(ctx.invalidThreshold(), null);
  const save = source.match(/  function saveField\([^]*?\n  }/)[0];
  assert.match(save, /var invalid = invalidThreshold\(\);\n\s*if \(invalid\) \{ setSaveState\(host, "failed", invalid\.validationMessage, input\); return; \}/);
});

test("a number field emptied after a failure shows the saved value again without the failure", () => {
  const legend = saveNode("LEGEND", { id: "poll-legend" });
  const fieldset = { tagName: "FIELDSET", querySelector: () => legend };
  const input = saveNode("INPUT", { name: "poll_interval_seconds" });
  input.type = "number";
  input.value = "10";
  input.validationMessage = "Value must be >= 60";
  input.closest = (selector) => selector === "fieldset" ? fieldset : null;
  input.checkValidity = function () { return this.value === "" || Number(this.value) >= 60; };
  input.reportValidity = () => {};
  const ctx = stateContext(["saveField", "inputTop", "topKey", "getPath", "fillInput", "saveItemKey"], {
    THRESHOLDS: ["notice_threshold", "low_threshold", "critical_threshold"],
    status: { config: { poll_interval_seconds: 300 } }, rawConfig: {}, MCP_LISTEN: "127.0.0.1:8318", document: { activeElement: null },
  });
  input.settingsDirty = true;
  ctx.saveField({ target: input });
  assert.equal(input.getAttribute("aria-invalid"), "true");
  input.value = "";
  ctx.saveField({ target: input });
  assert.equal(input.value, 300);
  assert.equal(input.settingsDirty, false);
  assert.equal(input.getAttribute("aria-invalid"), null);
  assert.equal(legend.saveEntries.get("poll_interval_seconds").failure, null);
  assert.equal(legend.textContent, "");
});

test("a time zone in effect by timezone_offset_hours is neither replaced by the browser's nor marked as not saved", () => {
  const { ctx, input, unsaved, fill } = timezoneContext({ timezone_offset_hours: 8 }, {});
  ctx.status.timezone = "UTC+8";
  ctx.status.utc_offset_seconds = 28800;
  ctx.zoneSet = (st) => !!(st && st.timezone && st.timezone !== "Local");
  fill();
  assert.equal(input.value, "");
  assert.equal(unsaved.hidden, true);
  // An offset the plugin does not use, as one out of range, changes nothing.
  ctx.status.timezone = "Local";
  input.value = "";
  fill();
  assert.equal(input.value, "Asia/Shanghai");
  assert.equal(unsaved.hidden, false);
});

test("the tooltip of an account row says the account cannot be read, in the overview and the detail", () => {
  const ctx = context(["accountTipText"], { translate: (key) => "(" + key + ")" });
  assert.equal(ctx.accountTipText({ sub: "a@example.com", unread: "sign_in" }, [0, 50, 0, 50, 50, 2]), "　a@example.com(unread_suffix_sign_in)(estimated_suffix)");
  assert.equal(ctx.accountTipText({ sub: "a@example.com" }, null), "　a@example.com");
  assert.match(source.match(/  function renderOverview\([^]*?\n  }\n/)[0], /tipRow\(tip, accountTipText\(row, p\)/);
  assert.match(source.match(/  function renderDetail\([^]*?\n  }\n/)[0], /tipRow\(tip, accountTipText\(c, q\)/);
});

test("the projection legend has its text in the page's language before the chart is drawn", () => {
  assert.match(pageHtml(), /<span id="legend-projection" data-i18n="legend_projection_5h">/);
});

test("history requests give up after HISTORY_TIMEOUT, so a request that hangs does not hold the chart", () => {
  const timeouts = [];
  const ctx = context(["fetchHistory", "historyKey"], {
    historyCache: {}, historyPending: {}, historySeq: 0, historyGen: 0, API: "api", HISTORY_TIMEOUT: 30000,
    api: (method, url, body, timeout) => { timeouts.push(timeout); return new Promise(() => {}); },
  });
  ctx.fetchHistory("5h", "6h");
  ctx.fetchHistory("7d", "1mo", true, 15000);
  assert.deepEqual(timeouts, [30000, 15000]);
});

test("a target that skips ignition times for its used-up 5-hour quota says so before its failures", () => {
  const ctx = context(["targetStatus"], { translate: (key, value) => value === undefined ? key : key + ": " + value,
    parseTime: (v) => (v ? new Date(v) : null), fmtDateTime: (d) => d.toISOString() });
  assert.deepEqual(plain(ctx.targetStatus({ blocked_window: "5h", blocked_until: "2026-12-01T05:30:00Z", next_due: "2026-12-01T09:00:00Z",
    consecutive_failures: 1, circuit_until: "2026-12-01T09:00:00Z" })),
  { kind: "muted", text: "blocked_5h", title: "blocked_until: 2026-12-01T05:30:00.000Z" });
});

// The three thresholds of the settings, saved as 50, 20 and 10, with the
// real save functions. A threshold the browser does not accept lies
// outside 0 to 100.
function thresholdsContext() {
  const legend = saveNode("LEGEND", { id: "thresholds-legend" });
  const names = ["notice_threshold", "low_threshold", "critical_threshold"];
  const inputs = names.map((name, i) => {
    const input = saveNode("INPUT", { name });
    input.type = "number";
    input.value = String([50, 20, 10][i]);
    input.checkValidity = function () { return this.value === "" || Number(this.value) >= 0 && Number(this.value) <= 100; };
    Object.defineProperty(input, "validationMessage", { get() { return this.checkValidity() ? "" : this.name + " must be <= 100"; } });
    input.reportValidity = () => {};
    return input;
  });
  const group = { querySelectorAll: () => inputs }, fieldset = { tagName: "FIELDSET", querySelector: () => legend };
  inputs.forEach((input) => { input.closest = (selector) => selector === "fieldset" ? fieldset : /^\.thresholds/.test(selector) ? group : null; });
  const writes = [], saved = { notice_threshold: 50, low_threshold: 20, critical_threshold: 10 };
  const elements = Object.assign(inputs.slice(), Object.fromEntries(inputs.map((input) => [input.name, input])));
  const ctx = stateContext(["saveField", "inputTop", "topKey", "getPath", "setPath", "fillInput", "effectiveConfig", "thresholdsInOrder", "invalidThreshold",
    "captureIntent", "buildPatch", "refillSaved", "noteEdit", "rereadConfig"], {
    THRESHOLDS: names, status: { config: { ...saved } }, rawConfig: { ...saved }, MCP_LISTEN: "127.0.0.1:8318", document: { activeElement: null },
    saveQueue: Promise.resolve(), $: () => ({ elements }), saveItemLabel: () => "thresholds",
    patchConfig: async (patch) => { writes.push(plain(patch)); Object.assign(ctx.rawConfig, patch); return "token"; },
    loadConfig: async () => {}, showApplied: async (say) => { say("saved", "applied"); return true; },
    fillSettings: () => {},
  });
  // As the browser does: input events while typing, then change.
  const type = async (input, value) => {
    input.value = value;
    input.settingsDirty = true;
    ctx.noteEdit(input);
    ctx.editSaveState(legend, input);
    ctx.saveField({ target: input });
    await ctx.saveQueue;
    await settle();
  };
  return { ctx, legend, inputs, writes, type };
}

test("emptying a threshold that is not valid saves the change of another it held back", async () => {
  const { legend, inputs: [notice, low], writes, type } = thresholdsContext();
  await type(notice, "150");
  await type(low, "30");
  assert.match(legend.textContent, /notice_threshold must be <= 100/);
  assert.deepEqual(writes, []);
  await type(notice, "");
  assert.equal(String(notice.value), "50");
  assert.deepEqual(writes, [{ notice_threshold: 50, low_threshold: 30, critical_threshold: 10 }]);
  assert.equal(legend.textContent, "applied");
  assert.equal(low.settingsDirty, false);
  assert.equal(notice.getAttribute("aria-invalid"), null);
  // Without another change the failure ends and nothing is saved.
  await type(notice, "150");
  await type(notice, "");
  assert.equal(writes.length, 1);
  assert.equal(legend.textContent, "");
  assert.equal(notice.getAttribute("aria-invalid"), null);
});

test("emptying a threshold shows what still holds back the change of another", async () => {
  const { legend, inputs: [notice, low], writes, type } = thresholdsContext();
  await type(low, "120");
  await type(notice, "150");
  assert.match(legend.textContent, /notice_threshold must be/);
  await type(notice, "");
  assert.match(legend.textContent, /low_threshold must be/);
  assert.doesNotMatch(legend.textContent, /notice_threshold/);
  // Valid, but above the first threshold as saved.
  await type(notice, "150");
  await type(low, "60");
  await type(notice, "");
  assert.match(legend.textContent, /thresholds_order/);
  assert.equal(low.value, "60");
  assert.equal(low.settingsDirty, true);
  assert.deepEqual(writes, []);
});

test("the account names to mask are collected once per status and history, and again for every change of them", async () => {
  let reads = 0;
  const account = (pin, note) => ({ auth_index: pin, name: pin + ".json", get email() { reads++; return pin + "@example.com"; }, note, groups: [] });
  const ctx = context(["accountSecrets", "hasSecret", "maskedNodes", "sortAccounts", "saveAccountName", "rereadConfig"], {
    SENSITIVE: "account-sensitive", el: (tag, attrs) => ({ tag, ...attrs }), document: { createTextNode: (text) => ({ text }) },
    providerList: () => ctx.status.providers || [], rawConfig: {}, API: "api", history: null,
    status: { accounts: [account("a", "ann")], events: [{ label: "Claude#one" }], providers: [{ id: "claude", title: "Claude" }] },
    patchConfig: async () => "token", loadConfig: async () => {}, loadHistory: () => {},
    api: async () => { throw new Error("down"); },
  });
  for (let i = 0; i < 50; i++) { ctx.hasSecret("text " + i); ctx.maskedNodes("text " + i, ["more"]); }
  assert.equal(reads, 1);
  // extra belongs to its call alone.
  assert.equal(ctx.hasSecret("more"), false);
  // A history adds its names, a later one its own.
  assert.equal(ctx.hasSecret("#two"), false);
  ctx.history = { events: [{ label: "Claude#two" }], series: [] };
  assert.equal(ctx.hasSecret("#two"), true);
  ctx.history = { events: [], series: [{ label: "Claude#three", source_label: "Claude", auth_index: "pin-three" }] };
  assert.equal(ctx.hasSecret("#two"), false);
  assert.equal(ctx.hasSecret("pin-three"), true);
  // So does a new status, and a list replaced in the same status.
  ctx.status = { ...ctx.status, accounts: [account("a", "ann"), account("b", "bob")] };
  assert.equal(ctx.hasSecret("bob"), true);
  ctx.status.events = [{ label: "Claude#four" }];
  assert.equal(ctx.hasSecret("#four"), true);
  ctx.sortAccounts();
  assert.equal(ctx.hasSecret("bob"), true);
  // A name just saved is masked at once, also when the refresh after it fails.
  assert.equal(ctx.hasSecret("carol"), false);
  await ctx.saveAccountName({ auth_index: "b" }, "carol");
  assert.equal(ctx.hasSecret("carol"), true);
});

test("the ignitions of the chart are listed without building their texts", () => {
  const ctx = context(["ignitionEvents"], {
    history: { events: [
      { time: "2026-12-01T00:00:00Z", kind: "ignite", group: "a" },
      { time: "2026-12-02T00:00:00Z", kind: "ignite", group: "a" },
      { time: "2026-12-02T01:00:00Z", kind: "ignite_paused", group: "b" },
    ] },
    eventParts: () => { throw new Error("not needed"); },
  });
  const list = ctx.ignitionEvents({ from: Date.UTC(2026, 11, 2) / 1000 });
  assert.deepEqual(plain(list.map((ev) => [ev.group, ev.failed, ev.event.kind])), [["a", false, "ignite"], ["b", true, "ignite_paused"]]);
});

test("a time zone the browser does not know is tried once and shown at the status's offset", () => {
  const made = [];
  const ctx = context(["zoneSet", "offsetSeconds"], {
    status: { timezone: "UTC+8", utc_offset_seconds: 28800 },
    Intl: { DateTimeFormat: function (locale, options) {
      made.push(options.timeZone);
      if (/^UTC\+/.test(options.timeZone)) throw new RangeError("Invalid time zone");
      return new Intl.DateTimeFormat(locale, options);
    } },
  });
  const t = new Date("2026-07-01T00:00:00Z");
  for (let i = 0; i < 20; i++) assert.equal(ctx.offsetSeconds(t), 28800);
  assert.deepEqual(made, ["UTC+8"]);
  // The offset follows the status, and another zone is tried on its own.
  ctx.status = { timezone: "UTC+8", utc_offset_seconds: 3600 };
  assert.equal(ctx.offsetSeconds(t), 3600);
  ctx.status = { timezone: "America/New_York", utc_offset_seconds: 0 };
  assert.equal(ctx.offsetSeconds(t), -4 * 3600);
  assert.equal(ctx.offsetSeconds(new Date("2026-12-01T00:00:00Z")), -5 * 3600);
  assert.deepEqual(made, ["UTC+8", "America/New_York"]);
  // A time that cannot be formatted does not rule the zone out.
  ctx.offsetSeconds(new Date(NaN));
  assert.equal(ctx.offsetSeconds(t), -4 * 3600);
});

test("a suspended Antigravity account says on its card and in the ignition table how the mark is cleared", () => {
  const element = (tag, attrs = {}, children = []) => {
    const node = saveNode(tag.toUpperCase(), attrs);
    if (attrs.text) node.textContent = attrs.text;
    children.filter(Boolean).forEach((child) => node.appendChild(typeof child === "string" ? { textContent: child } : child));
    return node;
  };
  const nodes = Object.fromEntries(["accounts", "refresh-all", "targets", "ignition-card", "ignition-note", "target-slots"].map((id) => [id, saveNode("DIV")]));
  const account = (pin, provider, problem) => ({ name: pin, auth_index: pin, provider, title: provider, credential_problem: problem, credential_blocked: !!problem, groups: [] });
  const target = (pin, more) => ({ key: pin + ":g", label: pin, auth_index: pin, consecutive_failures: 0, ...more });
  const ctx = context(["renderAccounts", "agyQuotaHint", "groupLimits", "accountLimited", "watchLimits", "hiddenGroups", "groupHidden", "targetStatus", "renderTargets", "ignitionSlots", "ignitionSlotsText", "targetTime"], {
    actions: {}, accountDrag: null, accountsBehind: false, SENSITIVE: "account-sensitive", rawConfig: {}, masked: false, lang: "zh",
    status: { config: { ignition: { enabled: true, start_hour: 7, end_hour: 23 } }, accounts: [
      account("agy", "antigravity", "suspended"), account("agy-auth", "antigravity", "auth"), account("agy-ok", "antigravity"), account("codex", "codex", "suspended"),
    ], targets: [
      target("agy", { consecutive_failures: 1, last_error: "HTTP 403 raw", circuit_reason: "TOS violation" }),
      // The other quota group of the account has not failed itself, and a
      // used-up window does not hide the suspension.
      target("agy"), target("agy", { blocked_window: "5h" }),
      target("agy-auth"), target("agy-ok"), target("codex", { consecutive_failures: 1, last_error: "x" }),
    ] },
    renderAccountSettings: () => {}, accountWeight: () => 1, fmtWeight: String, parseTime: () => null, $: (id) => nodes[id],
    clear: (node) => { node.textContent = ""; }, el: element, pad: String, translate: (key) => key,
    maskedNodes: (text) => [element("span", { text })], snapshotButton: () => element("button"),
    badge: (kind, text) => element("span", { class: "badge badge-" + kind, text }),
    shifted: (d) => d, zoneSet: () => true, groupTitle: (key, label) => label, fmtDateTimeDay: String, fmtDateTime: String,
  });
  ctx.renderAccounts();
  assert.deepEqual(nodes.accounts.children.map((card) => /suspendedsuspended_note/.test(card.textContent)), [true, false, false, false]);
  ctx.renderTargets();
  assert.deepEqual(nodes.targets.children.map((row) => row.children[5].textContent), [
    "suspendedTOS violation · suspended_note", "suspendedsuspended_note", "suspendedsuspended_note",
    "normal", "normal", "failuresx",
  ]);
  // The way out stays at hand: every row keeps its ignition button.
  assert.ok(nodes.targets.children.every((row) => row.children[6].children[0].textContent === "ignite_now" && !row.children[6].children[0].attrs.disabled));
  // Signing in again releases the hold before a successful ignition clears the problem.
  ctx.status.accounts[0].credential_blocked = false;
  ctx.renderAccounts();
  ctx.renderTargets();
  assert.doesNotMatch(nodes.accounts.children[0].textContent, /suspended/);
  assert.equal(nodes.targets.children[0].children[5].textContent, "failuresHTTP 403 raw");
  const texts = vm.createContext({});
  vm.runInContext(pageVar("I18N"), texts);
  assert.equal(vm.runInContext("I18N.zh.suspended_note", texts), "解封后可手动点火，成功后清除停用标记。仅刷新额度不会清除。");
  assert.match(vm.runInContext("I18N.en.suspended_note", texts), /ignite manually.*Refreshing the quota alone does not/);
});

test("notification channels matrix covers three channels, two scopes, eight types and MCP toggle without extra rules", () => {
  const html = fs.readFileSync(path.join(__dirname, "page.html"), "utf8");
  const form = html.slice(html.indexOf('<form id="settings">'));
  const section = form.slice(form.indexOf('data-i18n="notify_channels">'), form.indexOf('data-i18n="alert_rules">'));
  assert.doesNotMatch(section, /<fieldset/);
  assert.match(section, /id="mcp-notify-enabled"[^>]*data-channel="mcp"[^>]*data-channel-field="enabled"/);
  const cols = [...section.matchAll(/<th scope="col" data-channel-col="(\w+)">/g)].map((m) => m[1]);
  assert.deepEqual(cols, ["bark", "webhook", "mcp"]);
  const scopes = [...section.matchAll(/data-matrix-kind="scopes" data-matrix-value="(\w+)"/g)].map((m) => m[1]);
  assert.deepEqual(scopes, ["account", "total"]);
  const types = [...section.matchAll(/data-matrix-kind="types" data-matrix-value="(\w+)"/g)].map((m) => m[1]);
  assert.deepEqual(types, ["notice", "low", "critical", "exhausted", "recovery", "reminder", "reset_scheduled", "reset_completed"]);
  const boxes = [...section.matchAll(/<input[^>]*data-channel="(\w+)"[^>]*data-channel-field="(\w+)"(?:[^>]*data-channel-value="(\w+)")?[^>]*>/g)];
  assert.equal(boxes.length, 1 + 3 * (2 + 8));
  // Threshold rows never hardcode percentage numbers in markup.
  const matrix = section.slice(section.indexOf('<table class="channel-matrix"'), section.indexOf("</table>"));
  assert.doesNotMatch(matrix, /data-matrix-label="(?:notice|low|critical)"[^>]*>[^<]*\d/);
  // No credential/ignition/plan rows or recovery strategy radios in the matrix.
  assert.doesNotMatch(matrix, /credential|ignite|plan|after_critical|has_remaining|type="radio"/);
  const css = fs.readFileSync(path.join(__dirname, "page.css"), "utf8");
  assert.match(css, /@media \(max-width: 640px\)[\s\S]*table\.channel-matrix thead th\[data-channel-col\] \{ width: 64px; \}/);
  assert.match(css, /@media \(max-width: 480px\)[\s\S]*table\.channel-matrix thead th\[data-channel-col\] \{ width: 56px; \}/);
});

test("notification channel translations cover both languages and explain MCP switch vs standalone listener", () => {
  const texts = vm.createContext({});
  vm.runInContext(pageVar("I18N"), texts);
  const zh = vm.runInContext("I18N.zh", texts);
  const en = vm.runInContext("I18N.en", texts);
  const keys = [
    "notify_off", "mcp_notify_enabled", "mcp_notify_hint",
    "notify_matrix_title", "notify_matrix_item", "notify_matrix_scope", "notify_matrix_scope_head",
    "notify_matrix_type", "notify_matrix_type_head", "notify_channel_unset", "notify_channel_off",
    "notify_scope_account", "notify_scope_total",
    "notify_type_notice", "notify_type_notice_at", "notify_type_low", "notify_type_low_at",
    "notify_type_critical", "notify_type_critical_at", "notify_type_exhausted", "notify_type_recovery",
    "notify_type_reminder", "notify_type_reset_scheduled", "notify_type_reset_completed",
    "notify_matrix_hint", "notify_other_hint",
  ];
  for (const key of keys) {
    assert.ok(typeof zh[key] === "string" && zh[key].length > 0, "zh." + key);
    assert.ok(typeof en[key] === "string" && en[key].length > 0, "en." + key);
  }
  assert.match(zh.mcp_notify_hint, /Magpie 工具.*独立 MCP 接口.*高级/);
  assert.match(en.mcp_notify_hint, /Magpie tools.*standalone MCP endpoint.*Advanced/);
  assert.match(zh.refresh_all_asked, /立即刷新全部.*跳过 Antigravity.*额度卡片上单独刷新/);
  assert.doesNotMatch(zh.refresh_all_asked, /只能/);
  assert.match(en.refresh_all_asked, /Refresh all.*skips Antigravity.*quota card/);
  assert.doesNotMatch(en.refresh_all_asked, /\bonly\b/i);
  assert.match(zh.notify_other_hint, /凭证异常.*自动点火.*套餐变化.*MCP 不接收/);
  assert.match(en.notify_other_hint, /credential, ignition and plan-change.*MCP does not/);
  assert.match(zh.notify_matrix_hint, /不受范围限制.*站点重置排期/);
  assert.match(en.notify_matrix_hint, /ignore scope.*Site reset schedule/);
});

test("effectiveNotificationChannels applies defaults, inherits missing fields and honors explicit empty arrays", () => {
  const ctx = context(["effectiveNotificationChannels"]);
  for (const name of ["NOTIFY_CHANNELS", "NOTIFY_SCOPES", "NOTIFY_TYPES", "DEFAULT_NOTIFY_CHANNELS"]) {
    vm.runInContext(pageVar(name), ctx);
  }
  const allTypes = ["notice", "low", "critical", "exhausted", "recovery", "reminder", "reset_scheduled", "reset_completed"];
  assert.deepEqual(plain(ctx.effectiveNotificationChannels(null, null)), {
    bark: { scopes: ["account"], types: allTypes },
    webhook: { scopes: ["account"], types: allTypes },
    mcp: { enabled: false, scopes: ["total"], types: ["critical", "exhausted", "recovery", "reset_completed"] },
  });
  // Explicit empty arrays turn scopes/types off instead of inheriting defaults;
  // missing keys inherit from status then defaults.
  const raw = { bark: { scopes: [] }, mcp: { enabled: true, types: [] } };
  const st = { bark: { scopes: ["account", "total"], types: ["critical"] }, webhook: { scopes: ["total"] } };
  assert.deepEqual(plain(ctx.effectiveNotificationChannels(st, raw)), {
    bark: { scopes: [], types: ["critical"] },
    webhook: { scopes: ["total"], types: allTypes },
    mcp: { enabled: true, scopes: ["total"], types: [] },
  });
});

function channelSettingsContext(initialRaw, initialStatus) {
  const heading = saveNode("H2");
  const section = { tagName: "SECTION", querySelector: (sel) => sel === ".card-title" ? heading : null };
  const makeBox = (channel, field, value) => {
    const attrs = { "data-channel": channel, "data-channel-field": field };
    if (value !== undefined) attrs["data-channel-value"] = value;
    const box = saveNode("INPUT", attrs);
    box.type = "checkbox";
    box.checked = false;
    box.checkValidity = () => true;
    box.closest = (sel) => sel === ".settings-section" ? section : null;
    return box;
  };
  const boxes = [makeBox("mcp", "enabled")];
  const channels = ["bark", "webhook", "mcp"];
  const scopes = ["account", "total"];
  const types = ["notice", "low", "critical", "exhausted", "recovery", "reminder", "reset_scheduled", "reset_completed"];
  for (const ch of channels) {
    for (const s of scopes) boxes.push(makeBox(ch, "scopes", s));
    for (const t of types) boxes.push(makeBox(ch, "types", t));
  }
  const byKey = (ch, field, value) => boxes.find((b) => b.getAttribute("data-channel") === ch &&
    b.getAttribute("data-channel-field") === field && (value === undefined || b.getAttribute("data-channel-value") === value));
  const writes = [], applied = [];
  const ctx = stateContext(["effectiveNotificationChannels", "channelInputs", "fillNotificationChannels", "effectiveConfig",
    "saveField", "captureIntent", "buildPatch", "refillSaved", "noteEdit", "inputTop", "topKey", "setPath", "getPath",
    "rereadConfig", "saveItemLabel"], {
    $: (id) => id === "settings" ? { elements: boxes } : null,
    THRESHOLDS: [], saveQueue: Promise.resolve(), settingsFilled: false,
    rawConfig: JSON.parse(JSON.stringify(initialRaw || {})),
    status: { config: JSON.parse(JSON.stringify(initialStatus || {})) },
    patchConfig: async (patch) => {
      if (ctx.failNext) { const err = ctx.failNext; ctx.failNext = null; throw new Error(err); }
      writes.push(plain(patch));
      Object.assign(ctx.rawConfig, JSON.parse(JSON.stringify(patch)));
      return "tok-" + writes.length;
    },
    loadConfig: async () => {},
    showApplied: (say) => new Promise((resolve) => applied.push((ok) => {
      say(ok ? "saved" : "unverified", ok ? "save_applied" : "save_unconfirmed");
      resolve(ok);
    })),
    fillSettings: (keys) => ctx.fillNotificationChannels(ctx.effectiveConfig(), keys),
    renderIgnitionOff: () => {}, renderIgnitionSlots: () => {},
    translate: (key, ...args) => {
      const map = {
        mcp_notify_enabled: "Enable MCP notifications", notify_matrix_scope: "Scope", notify_matrix_type: "Types",
        save_field_failed: "✕ " + args[0] + " save failed", save_failure_reason: ": " + args[0],
        save_failed_compact: "✕ Save failed", save_more_failed: " (" + args[0] + " more failed)",
      };
      return map[key] || key;
    },
    MCP_LISTEN: "127.0.0.1:8318",
  });
  for (const name of ["NOTIFY_CHANNELS", "NOTIFY_SCOPES", "NOTIFY_TYPES", "CHANNEL_TITLES", "DEFAULT_NOTIFY_CHANNELS"]) {
    vm.runInContext(pageVar(name), ctx);
  }
  ctx.fillNotificationChannels(ctx.effectiveConfig());
  return { ctx, heading, boxes, byKey, writes, applied };
}

test("saving notification channels preserves other keys, writes explicit empty lists and keeps concurrent edits", async () => {
  const { ctx, byKey, writes, applied } = channelSettingsContext({
    notification_channels: {
      bark: { scopes: ["account"], types: ["critical"], custom_flag: true },
      other_channel: { scopes: ["total"] },
    },
  }, {});
  assert.equal(byKey("bark", "scopes", "account").checked, true);
  assert.equal(byKey("bark", "scopes", "total").checked, false);
  assert.equal(byKey("bark", "types", "critical").checked, true);
  assert.equal(byKey("bark", "types", "notice").checked, false);
  assert.equal(byKey("mcp", "enabled").checked, false);
  assert.equal(byKey("mcp", "scopes", "total").checked, true);
  assert.equal(byKey("mcp", "scopes", "account").checked, false);

  // Turning MCP notifications on neither touches mcp_enabled nor drops other keys.
  const mcpOn = byKey("mcp", "enabled");
  mcpOn.checked = true; mcpOn.settingsDirty = true; ctx.noteEdit(mcpOn);
  ctx.saveField({ target: mcpOn });

  // Unchecking bark's only scope while the first save is queued writes [].
  const barkAcc = byKey("bark", "scopes", "account");
  barkAcc.checked = false; barkAcc.settingsDirty = true; ctx.noteEdit(barkAcc);
  ctx.saveField({ target: barkAcc });

  await ctx.saveQueue;
  assert.equal(writes.length, 2);
  assert.deepEqual(writes[0], {
    notification_channels: {
      bark: { scopes: ["account"], types: ["critical"], custom_flag: true },
      other_channel: { scopes: ["total"] },
      mcp: { enabled: true },
    },
  });
  assert.equal(writes[0].mcp_enabled, undefined);
  assert.equal(writes[0].mcp_key, undefined);
  assert.deepEqual(writes[1], {
    notification_channels: {
      bark: { scopes: [], types: ["critical"], custom_flag: true },
      other_channel: { scopes: ["total"] },
      mcp: { enabled: true },
    },
  });
  applied[0](true); applied[1](true);
  await Promise.resolve(); await Promise.resolve();
  // After confirmation and refill, explicit [] stays unchecked rather than reverting to default.
  assert.equal(byKey("bark", "scopes", "account").checked, false);
  assert.equal(byKey("bark", "scopes", "total").checked, false);
  assert.equal(byKey("mcp", "enabled").checked, true);

  // Two rapid edits inside the same (channel, field): the first confirmation
  // must not overwrite the second unconfirmed edit.
  const mcpRec = byKey("mcp", "types", "recovery");
  const mcpRes = byKey("mcp", "types", "reset_completed");
  mcpRec.checked = false; mcpRec.settingsDirty = true; ctx.noteEdit(mcpRec);
  ctx.saveField({ target: mcpRec });
  mcpRes.checked = false; mcpRes.settingsDirty = true; ctx.noteEdit(mcpRes);
  ctx.saveField({ target: mcpRes });
  await ctx.saveQueue;
  applied[2](true);
  await Promise.resolve();
  assert.equal(mcpRes.checked, false);
  assert.equal(mcpRes.settingsDirty, true);
  applied[3](true);
  await Promise.resolve();
  assert.equal(mcpRes.checked, false);
  assert.equal(mcpRes.settingsDirty, false);
  assert.deepEqual(writes[3].notification_channels.mcp.types, ["critical", "exhausted"]);
});

test("a failed notification channel field keeps its error while another field saves", async () => {
  const { ctx, heading, byKey, writes, applied } = channelSettingsContext({}, {});
  ctx.failNext = "unknown scope";
  const barkTotal = byKey("bark", "scopes", "total");
  barkTotal.checked = true; barkTotal.settingsDirty = true; ctx.noteEdit(barkTotal);
  ctx.saveField({ target: barkTotal });
  await ctx.saveQueue;
  assert.match(heading.textContent, /Bark · Scope save failed: unknown scope/);
  assert.equal(barkTotal.getAttribute("aria-invalid"), "true");
  assert.equal(byKey("bark", "scopes", "account").getAttribute("aria-invalid"), "true");

  // Saving MCP enabled succeeds without committing the failed bark.scopes change
  // and without clearing bark.scopes's failure.
  const mcpOn = byKey("mcp", "enabled");
  mcpOn.checked = true; mcpOn.settingsDirty = true; ctx.noteEdit(mcpOn);
  ctx.saveField({ target: mcpOn });
  await ctx.saveQueue;
  applied[0](true);
  await Promise.resolve();
  assert.deepEqual(writes[0], { notification_channels: { mcp: { enabled: true } } });
  assert.match(heading.textContent, /Bark · Scope save failed: unknown scope/);
  assert.equal(barkTotal.getAttribute("aria-invalid"), "true");
  assert.equal(mcpOn.getAttribute("aria-invalid"), null);

  // Retrying bark.scopes clears the failure.
  ctx.saveField({ target: barkTotal });
  await ctx.saveQueue;
  applied[1](true);
  await Promise.resolve();
  assert.equal(barkTotal.getAttribute("aria-invalid"), null);
  assert.doesNotMatch(heading.textContent, /save failed/);
});

test("notification channel labels use actual threshold settings and reflect active state and notify-off", () => {
  const classListOf = (node) => ({
    set: new Set(),
    toggle(name, on) { if (on) this.set.add(name); else this.set.delete(name); },
    contains(name) { return this.set.has(name); },
  });
  const makeCell = (attrs = {}) => { const n = saveNode("TD", attrs); n.classList = classListOf(n); return n; };
  const labelCells = { notice: makeCell(), low: makeCell(), critical: makeCell() };
  const stateNodes = { bark: saveNode("SPAN"), webhook: saveNode("SPAN"), mcp: saveNode("SPAN") };
  const colCells = { bark: [makeCell()], webhook: [makeCell()], mcp: [makeCell()] };
  const notifyOff = saveNode("P");
  const formInputs = {
    notice_threshold: { name: "notice_threshold", value: "" },
    low_threshold: { name: "low_threshold", value: "" },
    critical_threshold: { name: "critical_threshold", value: "" },
    bark_url: { name: "bark_url", value: "" },
    "webhook.url": { name: "webhook.url", value: "" },
  };
  const mcpToggle = saveNode("INPUT", { "data-channel": "mcp", "data-channel-field": "enabled" });
  mcpToggle.checked = false;
  const barkNoticeBox = saveNode("INPUT", { "data-channel": "bark", "data-channel-field": "types", "data-channel-value": "notice" });
  const mcpCriticalBox = saveNode("INPUT", { "data-channel": "mcp", "data-channel-field": "types", "data-channel-value": "critical" });
  const mcpTotalBox = saveNode("INPUT", { "data-channel": "mcp", "data-channel-field": "scopes", "data-channel-value": "total" });
  const elements = Object.assign([mcpToggle, barkNoticeBox, mcpCriticalBox, mcpTotalBox], formInputs);
  const table = {
    querySelector: (sel) => {
      const m = sel.match(/^\[data-matrix-label='(\w+)'\]$/);
      return m ? labelCells[m[1]] : null;
    },
    querySelectorAll: (sel) => {
      const m = sel.match(/^\[data-channel-col='(\w+)'\]$/);
      return m ? colCells[m[1]] : [];
    },
  };
  const ctx = context(["effectiveNotificationChannels", "channelInputs", "thresholdNumber", "currentThresholds",
    "notifyTypeLabel", "channelActive", "renderNotificationChannels", "renderNotifyOff", "translate"], {
    lang: "zh", settingsFilled: false, rawConfig: {}, status: { config: { notice_threshold: 65, low_threshold: 30, critical_threshold: 8.5 } },
    $: (id) => ({
      settings: { elements }, "channel-matrix": table, "notify-off": notifyOff, "mcp-notify-enabled": mcpToggle,
      "channel-state-bark": stateNodes.bark, "channel-state-webhook": stateNodes.webhook, "channel-state-mcp": stateNodes.mcp,
    })[id] || null,
  });
  for (const name of ["I18N", "NOTIFY_CHANNELS", "NOTIFY_SCOPES", "NOTIFY_TYPES", "CHANNEL_TITLES", "DEFAULT_NOTIFY_CHANNELS"]) {
    vm.runInContext(pageVar(name), ctx);
  }

  ctx.renderNotificationChannels();
  ctx.renderNotifyOff();
  assert.equal(labelCells.notice.textContent, "提醒（≤ 65%）");
  assert.equal(labelCells.low.textContent, "偏低（≤ 30%）");
  assert.equal(labelCells.critical.textContent, "告急（≤ 8.5%）");
  assert.equal(barkNoticeBox.getAttribute("aria-label"), "Bark · 提醒（≤ 65%）");
  assert.equal(mcpCriticalBox.getAttribute("aria-label"), "MCP · 告急（≤ 8.5%）");
  assert.equal(mcpTotalBox.getAttribute("aria-label"), "MCP · 合计");
  // All three channels inactive -> notify-off shown, state captions visible.
  assert.equal(notifyOff.hidden, false);
  assert.equal(stateNodes.bark.hidden, false);
  assert.equal(stateNodes.bark.textContent, "未配置");
  assert.equal(stateNodes.mcp.hidden, false);
  assert.equal(stateNodes.mcp.textContent, "未启用");
  assert.equal(colCells.mcp[0].classList.contains("channel-inactive"), true);

  // Typing new thresholds updates labels live; invalid values fall back to config.
  ctx.settingsFilled = true;
  formInputs.notice_threshold.value = "45";
  formInputs.low_threshold.value = "999";
  formInputs.critical_threshold.value = "5";
  mcpToggle.checked = true;
  ctx.lang = "en";
  ctx.renderNotificationChannels();
  ctx.renderNotifyOff();
  assert.equal(labelCells.notice.textContent, "Notice (≤ 45%)");
  assert.equal(labelCells.low.textContent, "Low (≤ 30%)");
  assert.equal(labelCells.critical.textContent, "Critical (≤ 5%)");
  assert.equal(barkNoticeBox.getAttribute("aria-label"), "Bark · Notice (≤ 45%)");
  assert.equal(mcpTotalBox.getAttribute("aria-label"), "MCP · Total");
  // Enabling MCP notifications hides notify-off and activates the MCP column alone.
  assert.equal(notifyOff.hidden, true);
  assert.equal(stateNodes.mcp.hidden, true);
  assert.equal(colCells.mcp[0].classList.contains("channel-inactive"), false);
  assert.equal(stateNodes.bark.hidden, false);
  assert.equal(stateNodes.bark.textContent, "Not set");

  // Without any configured or typed thresholds, labels omit percentages instead of hardcoding defaults.
  formInputs.notice_threshold.value = "";
  formInputs.low_threshold.value = "";
  formInputs.critical_threshold.value = "";
  ctx.status = null;
  ctx.renderNotificationChannels();
  assert.equal(labelCells.notice.textContent, "Notice");
  assert.equal(labelCells.low.textContent, "Low");
  assert.equal(labelCells.critical.textContent, "Critical");
});

test("ignition.agy_reset option sits in the ignition section with zh/en copy and clarifies forwarding independence", () => {
  const html = pageHtml();
  const ignition = html.slice(html.indexOf('id="ignition-params"'), html.indexOf('data-i18n="notify_channels"'));
  assert.match(ignition, /<tbody id="ignition-rows"><\/tbody>[^]*name="ignition\.agy_reset" type="checkbox"[^]*id="ignition-agy-reset-off"[^]*data-i18n="ignition_agy_reset_hint"[^]*<details class="advanced">/);
  const agyFieldset = html.slice(html.indexOf("<legend><span>Agy Reset</span></legend>"), html.indexOf('data-i18n="chart_prefs"'));
  assert.match(agyFieldset, /data-i18n="agy_reset_updates_hint"/);
  const ctx = context([]);
  vm.runInContext(pageVar("I18N"), ctx);
  for (const language of ["zh", "en"]) {
    for (const key of [
      "ignition_agy_reset", "ignition_agy_reset_hint",
      "ignition_agy_reset_need_monitor", "ignition_agy_reset_need_provider", "ignition_agy_reset_need_group",
      "agy_reset_updates_hint", "ignition_note_agy_reset", "ev_agy_reset_trigger",
    ]) {
      assert.ok(vm.runInContext("I18N." + language + "." + key, ctx), language + " " + key);
    }
  }
});

test("ignition.agy_reset overlays saved config, patches cleanly and warns when prerequisites are off", () => {
  const effective = (raw, statusAgyReset) => {
    const { ctx } = timezoneContext(raw, { ignition: { enabled: true, agy_reset: statusAgyReset, start_hour: 7 } });
    return plain(ctx.effectiveConfig().ignition);
  };
  assert.deepEqual(effective({ ignition: { agy_reset: true } }, false), { enabled: true, agy_reset: true, start_hour: 7 });
  assert.deepEqual(effective({ ignition: { agy_reset: false } }, true), { enabled: true, agy_reset: false, start_hour: 7 });
  assert.equal(effective({}, true).agy_reset, true);
  assert.equal(effective({ ignition: {} }, false).agy_reset, false);

  // buildPatch("ignition") includes ignition.agy_reset while preserving sibling keys.
  const makeInput = (name, type, extra = {}) => Object.assign(saveNode("INPUT", { name, type }), {
    name, type, value: "", checked: false, checkValidity: () => true,
  }, extra);
  const enabledBox = makeInput("ignition.enabled", "checkbox", { checked: true });
  const agyResetBox = makeInput("ignition.agy_reset", "checkbox", { checked: true });
  const startInput = makeInput("ignition.start_hour", "number", { value: "8" });
  const agyIgniteBox = makeInput("providers.antigravity.ignite", "checkbox", { checked: false });
  const geminiGroup = makeInput("", "checkbox", { checked: true });
  geminiGroup.attrs["data-group"] = "Gemini";
  const claudeGroup = makeInput("", "checkbox", { checked: false });
  claudeGroup.attrs["data-group"] = "Claude / GPT";
  const elements = [enabledBox, agyResetBox, startInput, agyIgniteBox];
  elements["ignition.enabled"] = enabledBox;
  elements["ignition.agy_reset"] = agyResetBox;
  elements["ignition.start_hour"] = startInput;
  elements["providers.antigravity.ignite"] = agyIgniteBox;
  elements["providers.antigravity.monitor"] = { checked: true };
  const form = {
    elements,
    querySelector: (sel) => sel === "[data-groups='antigravity']" ? { querySelectorAll: () => [geminiGroup, claudeGroup] } : null,
  };
  const paramsClasses = new Set();
  const params = Object.assign(saveNode("DIV"), {
    classList: {
      toggle: (name, on) => { if (on) paramsClasses.add(name); else paramsClasses.delete(name); },
      contains: (name) => paramsClasses.has(name),
    },
  });
  const ignitionOff = saveNode("P");
  const agyOff = saveNode("P");
  const ctx = context(["topKey", "inputTop", "getPath", "setPath", "captureIntent", "buildPatch", "renderIgnitionOff", "translate"], {
    lang: "zh",
    rawConfig: { ignition: { enabled: true, start_hour: 7, end_hour: 22 } },
    status: { config: { ignition: { enabled: true, agy_reset: false, start_hour: 7, end_hour: 22 } } },
    $: (id) => ({ settings: form, "ignition-params": params, "ignition-off": ignitionOff, "ignition-agy-reset-off": agyOff })[id] || null,
  });
  vm.runInContext(pageVar("I18N"), ctx);
  const intent = ctx.captureIntent(["ignition"], agyResetBox);
  assert.deepEqual(plain(ctx.buildPatch("ignition", intent)), {
    ignition: { enabled: true, agy_reset: true, start_hour: 8, end_hour: 22 },
  });

  // Master on + agy_reset on + Antigravity ignite off -> provider warning.
  ctx.renderIgnitionOff();
  assert.equal(ignitionOff.hidden, true);
  assert.equal(agyOff.hidden, false);
  assert.equal(agyOff.textContent, vm.runInContext("I18N.zh.ignition_agy_reset_need_provider", ctx));

  // Turn Antigravity ignite on, uncheck all groups -> group warning (and in English).
  agyIgniteBox.checked = true;
  geminiGroup.checked = false;
  ctx.lang = "en";
  ctx.renderIgnitionOff();
  assert.equal(agyOff.hidden, false);
  assert.equal(agyOff.textContent, vm.runInContext("I18N.en.ignition_agy_reset_need_group", ctx));

  // Check one group -> warning clears.
  claudeGroup.checked = true;
  ctx.renderIgnitionOff();
  assert.equal(agyOff.hidden, true);
  assert.equal(agyOff.textContent, "");

  elements["providers.antigravity.monitor"].checked = false;
  ctx.renderIgnitionOff();
  assert.equal(agyOff.hidden, false);
  assert.equal(agyOff.textContent, vm.runInContext("I18N.en.ignition_agy_reset_need_monitor", ctx));

  // Master ignition off -> master off-note shows and agy_reset sub-warning hides.
  enabledBox.checked = false;
  agyIgniteBox.checked = false;
  ctx.renderIgnitionOff();
  assert.equal(ignitionOff.hidden, false);
  assert.equal(params.classList.contains("off"), true);
  assert.equal(agyOff.hidden, true);
});

test("ignition rules mention Antigravity global-reset ignition only when Antigravity targets are active", () => {
  const rows = saveNode("TBODY"), card = saveNode("SECTION"), note = saveNode("P"), slots = saveNode("P");
  const element = (tag, attrs = {}, children = []) => {
    const node = saveNode(tag.toUpperCase(), attrs);
    if (attrs.text) node.textContent = attrs.text;
    children.filter(Boolean).forEach((child) => node.appendChild(child));
    return node;
  };
  const ctx = context(["targetStatus", "renderTargets", "ignitionSlots", "ignitionSlotsText", "targetTime", "translate"], {
    actions: {}, lang: "zh",
    status: {
      config: {
        ignition: { enabled: true, agy_reset: false, start_hour: 7, end_hour: 22, grace_seconds: 3 },
        providers: { antigravity: { ignite: false, groups: ["Gemini"] } },
      },
      targets: [{ key: "codex:1:gpt", label: "GPT", consecutive_failures: 0 }],
    },
    $: (id) => ({ targets: rows, "ignition-card": card, "ignition-note": note, "target-slots": slots })[id],
    clear: (node) => { node.textContent = ""; }, el: element, pad: String,
    shifted: (d) => d, zoneSet: () => true, groupTitle: (key, label) => label, parseTime: () => null, badge: (kind, text) => element("span", { class: kind, text }),
    maskedNodes: (text) => [element("span", { text })], fmtDateTime: String, fmtDateTimeDay: String,
  });
  vm.runInContext(pageVar("I18N"), ctx);
  ctx.renderTargets();
  assert.doesNotMatch(note.textContent, /Agy Reset/);
  // Option on, but Antigravity ignition is still off -> must not claim it is active.
  ctx.status.config.ignition.agy_reset = true;
  ctx.renderTargets();
  assert.doesNotMatch(note.textContent, /Agy Reset/);
  // Antigravity ignition on, but no selected groups -> must not claim it is active.
  ctx.status.config.providers.antigravity = { ignite: true, groups: [] };
  ctx.renderTargets();
  assert.doesNotMatch(note.textContent, /Agy Reset/);
  // Antigravity ignition and group on, but no Antigravity target exists -> still not active.
  ctx.status.config.providers.antigravity = { monitor: true, ignite: true, groups: ["Gemini"] };
  ctx.renderTargets();
  assert.doesNotMatch(note.textContent, /Agy Reset/);
  // With an Antigravity target present -> shown in zh and en.
  ctx.status.targets.push({ key: "antigravity:2:gemini", label: "Gemini", consecutive_failures: 0 });
  ctx.renderTargets();
  assert.match(note.textContent, /Agy Reset/);
  ctx.lang = "en";
  ctx.renderTargets();
  assert.match(note.textContent, /Agy Reset/);
  ctx.status.config.providers.antigravity.monitor = false;
  ctx.renderTargets();
  assert.doesNotMatch(note.textContent, /Agy Reset/);
});

test("agy_reset ignite and ignite_failed events show global-reset trigger without retry, manual badge or broken masking", () => {
  const plainText = (list) => list.filter((n) => n.class !== "account-sensitive").map((n) => n.text || "").join("");
  const maskedText = (list) => list.filter((n) => n.class === "account-sensitive").map((n) => n.text || "").join("");
  const ctx = eventContext();
  ctx.translate = (key, ...args) => {
    const table = ctx.lang === "en" ? vm.runInContext("I18N.en", ctx) : vm.runInContext("I18N.zh", ctx);
    let text = table[key] !== undefined ? table[key] : key;
    args.forEach((v, i) => { text = text.split("{" + i + "}").join(String(v)); });
    return text;
  };
  vm.runInContext(pageVar("I18N"), ctx);

  // Success event with params.agy_reset="1" and model (zh & en).
  ctx.lang = "zh";
  const okEv = event("ignite", 0, { group: "antigravity:1:gemini", label: "Antigravity · Gemini", params: { agy_reset: "1", model: "gemini-2.5-flash" } });
  let view = ctx.eventView(okEv);
  assert.equal(view.badge, "点火成功");
  assert.equal(view.style, "success");
  assert.equal(view.detail, "全局重置触发 · gemini-2.5-flash");
  assert.equal(view.whole, false);
  ctx.lang = "en";
  view = ctx.eventView(okEv);
  assert.equal(view.badge, "Ignited");
  assert.equal(view.detail, "Global reset · gemini-2.5-flash");
  // Success with reset timestamp and without model.
  assert.equal(ctx.eventView(event("ignite", 0, { label: "Gemini", params: { agy_reset: "1", model: "gemini-2.5-flash", reset: "2026-11-17T09:00:00Z" } })).detail,
    "Global reset · gemini-2.5-flash · next reset 11-17T09:00");
  assert.equal(ctx.eventView(event("ignite", 0, { label: "Gemini", params: { agy_reset: "1" } })).detail, "Global reset");

  // Failure event with params.agy_reset="1": no automatic retry, not manual, masks error/summary.
  ctx.lang = "zh";
  const rawErr = '{"error":{"code":429,"message":"quota exhausted for alice@example.com"}}';
  const failEv = event("ignite_failed", 0, {
    group: "antigravity:1:gemini",
    label: "alice@example.com · Gemini",
    params: { agy_reset: "1", model: "gemini-2.5-flash", error: rawErr, summary: "额度已耗尽（alice@example.com）" },
  });
  view = ctx.eventView(failEv);
  assert.equal(view.badge, "点火失败");
  assert.equal(view.style, "warning");
  assert.equal(view.whole, false);
  assert.equal(view.detail, "全局重置触发 · gemini-2.5-flash · 额度已耗尽（alice@example.com）");
  assert.equal(view.tip, "全局重置触发 · gemini-2.5-flash · " + rawErr);
  assert.doesNotMatch(view.detail, /重试|手动/);
  const nodes = ctx.eventMasked(failEv, view);
  assert.equal(plainText(nodes.detail), "全局重置触发 · gemini-2.5-flash · ");
  assert.equal(maskedText(nodes.detail), "额度已耗尽（alice@example.com）");
  assert.equal(plainText(nodes.label), "");
  assert.equal(maskedText(nodes.label), "alice@example.com · Gemini");

  // Failure without summary falls back to errorSummary(error) and stays masked.
  const noSummaryEv = event("ignite_failed", 0, {
    label: "Gemini",
    params: { agy_reset: "1", model: "gemini-2.5-flash", error: '{"error":{"code":401,"message":"token expired","status":"UNAUTHENTICATED"}}' },
  });
  view = ctx.eventView(noSummaryEv);
  assert.equal(view.detail, "全局重置触发 · gemini-2.5-flash · HTTP 401 · UNAUTHENTICATED · token expired");
  assert.equal(plainText(ctx.eventMasked(noSummaryEv, view).detail), "全局重置触发 · gemini-2.5-flash · ");

  const paused = event("ignite_paused", 0, { label: "Gemini", params: {
    agy_reset: "1", model: "agy-cli/gemini-4-neon", reason: "auth", summary: "身份不符", error: "无法确认账号身份",
  } });
  view = ctx.eventView(paused);
  assert.equal(view.detail, "全局重置触发 · agy-cli/gemini-4-neon · 暂停，等待更新凭证：身份不符");
  assert.equal(view.tip, "全局重置触发 · agy-cli/gemini-4-neon · 暂停，等待更新凭证：无法确认账号身份");
  assert.equal(maskedText(ctx.eventMasked(paused, view).detail), "身份不符");

  // The event list normally joins the pause to its credential problem.
  const invalid = event("credential_invalid", 0, { label: "Gemini", params: {
    source: "ignite", reason: "auth", summary: "身份不符",
  } });
  const { rows } = ctx.eventRows([invalid, paused], false);
  assert.equal(rows.length, 1);
  view = ctx.eventView(rows[0].event, rows[0].notifyKind, rows[0].paused);
  assert.equal(view.detail, "全局重置触发 · agy-cli/gemini-4-neon · 身份不符 · 点火已暂停");
  assert.equal(view.tip, "全局重置触发 · agy-cli/gemini-4-neon · 身份不符\n无法确认账号身份");
  assert.equal(maskedText(ctx.eventMasked(invalid, view).detail), "身份不符");
  ctx.lang = "en";
  assert.match(ctx.eventView(invalid, undefined, rows[0].paused).detail, /^Global reset · agy-cli\/gemini-4-neon · /);
  ctx.lang = "zh";

  // Ordinary ignite, manual ignite, ordinary retry ignite_failed and manual ignite_failed are unaffected.
  assert.equal(ctx.eventView(event("ignite", 0, { label: "GPT", params: { model: "gpt-5" } })).detail, "gpt-5");
  assert.equal(ctx.eventView(event("ignite_manual", 0, { label: "GPT", params: { model: "gpt-5" } })).badge, "手动点火");
  assert.match(ctx.eventView(event("ignite_failed", 0, { label: "GPT", params: { retry_seconds: "300", error: "x" } })).detail, /后重试/);
  assert.equal(ctx.eventView(event("ignite_failed", 0, { label: "GPT", params: { manual: "1", error: "x", summary: "凭证已失效" } })).detail, "凭证已失效");
});
