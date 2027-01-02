// Runs the real program under the Supervisor and calls a tool through the
// internal listener, as the plugin does in Magpie's host. The program is
// built without a version, so it asks GitHub for no release, and
// MAGPIE_ADDR points at a closed loopback port.
import assert from "node:assert/strict"
import { execFileSync, spawn } from "node:child_process"
import fs from "node:fs"
import net from "node:net"
import os from "node:os"
import path from "node:path"
import test from "node:test"
import { fileURLToPath } from "node:url"
import { Supervisor, callTool, tokenPath } from "../lamplighter.js"

const root = path.join(path.dirname(fileURLToPath(import.meta.url)), "..", "..")

const haveGo = (() => {
  try {
    execFileSync("go", ["version"], { stdio: "ignore" })
    return true
  } catch {
    return false
  }
})()

const freePort = () =>
  new Promise((resolve, reject) => {
    const srv = net.createServer()
    srv.once("error", reject)
    srv.listen(0, "127.0.0.1", () => {
      const { port } = srv.address()
      srv.close(() => resolve(port))
    })
  })

test("the program starts, answers tool calls with the token it writes, and ends with stop", { skip: !haveGo && "no Go", timeout: 180_000 }, async () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "lamplighter-"))
  const file = path.join(dir, process.platform === "win32" ? "lamplighter.exe" : "lamplighter")
  let sup
  try {
    execFileSync("go", ["build", "-o", file, "."], { cwd: root, env: { ...process.env, CGO_ENABLED: "0" }, stdio: ["ignore", "ignore", "inherit"] })
    const port = await freePort()
    let child
    const logs = []
    const env = { ...process.env, LAMPLIGHTER_DATA_DIR: path.join(dir, "data"), MAGPIE_ADDR: "127.0.0.1:1" }
    const tokenFile = tokenPath(env)
    const run = () => {
      sup = new Supervisor({
        file,
        args: ["-listen", `127.0.0.1:${port}`],
        env,
        log: (line) => logs.push(line),
        // the real spawn, keeping the child and its log out of the test's
        spawn: (f, a, o) => (child = spawn(f, a, { ...o, stdio: "ignore" })),
      })
      sup.start()
    }
    const stop = async () => {
      const exited = new Promise((resolve) => child.once("exit", (code, signal) => resolve({ code, signal })))
      sup.stop()
      const end = await exited
      assert.ok(end.code === 0 || end.signal === "SIGTERM", JSON.stringify(end))
    }
    run()
    const out = JSON.parse(await callTool({ port, name: "list_quotas", args: {}, tokenFile, startWait: 30_000 }))
    assert.equal(typeof out, "object")
    assert.equal(out.ready, false, JSON.stringify(out))
    // limit goes to the listener as a string, which it takes
    const events = JSON.parse(await callTool({ port, name: "get_quota_events", args: { limit: 5 }, tokenFile }))
    assert.equal(events.ready, false, JSON.stringify(events))
    // The inbox is readable once the background loop runs, before a poll
    // has worked; the channel is off by default.
    let notifications
    for (let i = 0; i < 60; i++) {
      notifications = JSON.parse(await callTool({ port, name: "get_notifications", args: { after: "latest", limit: 5 }, tokenFile }))
      if (notifications.ready !== false) break
      await new Promise((resolve) => setTimeout(resolve, 500))
    }
    assert.ok(notifications.cursor, JSON.stringify(notifications))
    assert.deepEqual({ ...notifications, cursor: "" }, { enabled: false, notifications: [], cursor: "", has_more: false, gap: false })
    await assert.rejects(callTool({ port, name: "no_such_tool", args: {}, tokenFile }), /no_such_tool|unknown|未知/i)
    // Without the token the listener refuses the call.
    const refused = await fetch(`http://127.0.0.1:${port}/api/tools/list_quotas`, { method: "POST", body: "{}" })
    assert.equal(refused.status, 403)
    const first = fs.readFileSync(tokenFile, "utf8")
    await stop()

    // A restarted program writes a new token, which the next call reads.
    run()
    const again = JSON.parse(await callTool({ port, name: "list_quotas", args: {}, tokenFile, startWait: 30_000 }))
    assert.equal(again.ready, false, JSON.stringify(again))
    assert.notEqual(fs.readFileSync(tokenFile, "utf8"), first)
    await stop()
    assert.deepEqual(logs, [])
  } finally {
    sup?.stop()
    fs.rmSync(dir, { recursive: true, force: true })
  }
})
