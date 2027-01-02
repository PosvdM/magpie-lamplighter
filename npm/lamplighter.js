// The parts of the plugin's host side: where the program for this platform
// is, the port it listens on, keeping it running, and calling its tools.
// npm/index.js puts them together; tests drive them with fakes.

import { spawn as childSpawn } from "node:child_process"
import fs from "node:fs"
import path from "node:path"
import { toolArguments } from "./tools.js"

// DEFAULT_PORT is the internal listener's port unless the plugin's port
// option says otherwise: main.go's -listen default, and package.json's
// magpie.page.service.port.
export const DEFAULT_PORT = 8317

// TOOL_TIMEOUT_MS bounds a tool call below the 55 s (ToolTimeout) of older
// Magpie versions (10 minutes since Magpie commit a4932b01), so the call
// ends with Lamplighter's own error. The internal listener gives a tool 50 s.
export const TOOL_TIMEOUT_MS = 54_000

// START_WAIT_MS is how long a tool call waits for the internal listener to
// accept connections and take the API token: the program may be starting
// or restarting.
export const START_WAIT_MS = 10_000

// TOKEN_FILE in the data directory holds the API token of the running
// program (tokenFile in main.go), which every /api/ request carries in
// TOKEN_HEADER. The program writes a new one each time it starts.
export const TOKEN_FILE = "api-token"
export const TOKEN_HEADER = "X-Lamplighter-Page"

// dataDir is the program's data directory for env, the environment it
// runs in, as config.DataDir in internal/config/store.go finds it (the
// plugin passes no -data-dir): LAMPLIGHTER_DATA_DIR, else lamplighter
// under XDG_STATE_HOME, else under LOCALAPPDATA on Windows, else
// .local/state/lamplighter in the home directory (USERPROFILE on Windows,
// HOME elsewhere, as os.UserHomeDir). It is "" when there is none.
//
// Like config.DataDir, it throws for a LAMPLIGHTER_DATA_DIR or
// XDG_STATE_HOME such as D: or D:state on Windows: such a path is relative
// to the current directory of the drive, which each process keeps for
// itself, so the host and the program could take it for different
// directories.
export function dataDir(env = process.env, platform = process.platform) {
  const windows = platform === "win32"
  const p = windows ? path.win32 : path.posix
  // Windows names variables in any case.
  const get = (name) => {
    if (!windows) return env[name] || ""
    const key = Object.keys(env).find((k) => k.toUpperCase() === name)
    return (key && env[key]) || ""
  }
  const full = (name) => {
    const dir = get(name)
    const drive = windows && /^[A-Za-z]:(?![\\/])/.exec(dir)?.[0]
    if (drive) throw new Error(`${name}=${dir} is relative to the current directory of drive ${drive}; set a full path such as ${drive}\\`)
    return dir
  }
  if (get("LAMPLIGHTER_DATA_DIR")) return full("LAMPLIGHTER_DATA_DIR")
  if (get("XDG_STATE_HOME")) return p.join(full("XDG_STATE_HOME"), "lamplighter")
  if (windows && get("LOCALAPPDATA")) return p.join(get("LOCALAPPDATA"), "lamplighter")
  const home = get(windows ? "USERPROFILE" : "HOME")
  return home ? p.join(home, ".local", "state", "lamplighter") : ""
}

// tokenPath is the TOKEN_FILE of the program that runs in env, or "" when
// it has no data directory. It throws as dataDir does.
export function tokenPath(env = process.env, platform = process.platform) {
  const dir = dataDir(env, platform)
  return dir ? (platform === "win32" ? path.win32 : path.posix).join(dir, TOKEN_FILE) : ""
}

const readTokenFile = (file) => fs.readFileSync(file, "utf8").trim()

const OS = { linux: "linux", darwin: "darwin", win32: "windows" }
const ARCH = { x64: "amd64", arm64: "arm64" }

// platformDir is the folder under dist/bin of the program for a Node
// platform and architecture, or "" when the package ships none.
export function platformDir(platform = process.platform, arch = process.arch) {
  const os = OS[platform]
  const cpu = ARCH[arch]
  return os && cpu ? `${os}-${cpu}` : ""
}

// binaryPath is the program for this platform in the package at root, or
// "" when the package ships none for it.
export function binaryPath(root, platform = process.platform, arch = process.arch) {
  const dir = platformDir(platform, arch)
  if (!dir) return ""
  return path.join(root, "dist", "bin", dir, platform === "win32" ? "lamplighter.exe" : "lamplighter")
}

// portOf reads a port as Magpie reads magpie.page.service's option
// (plugin.portOf): a whole number from 1 to 65535, or a string of one.
// Anything else is fallback.
export function portOf(value, fallback = DEFAULT_PORT) {
  let n
  if (typeof value === "number") n = value
  else if (typeof value === "string" && /^\s*\d+\s*$/.test(value)) n = Number(value)
  else return fallback
  return Number.isInteger(n) && n >= 1 && n <= 65535 ? n : fallback
}

// childEnv is the program's environment: the host's, plus
//   - MAGPIE_CONFIG_DIR, Magpie's configuration directory, which is the
//     plugin host's working directory (cwd), unless the host has one;
//   - HTTPS_PROXY, HTTP_PROXY and NO_PROXY from the host's MAGPIE_*_PROXY,
//     each unless the host has a variable of that name in any case.
// Magpie gives the host the proxy its own requests take (netproxy.Env:
// the one set in Magpie, else the system's; none for "direct"; a SOCKS5
// one bridged) under MAGPIE_* names, since Bun would otherwise put every
// fetch through it, and host.js maps them back the same way for the
// programs a plugin starts. ALL_PROXY stands in for a missing HTTPS_PROXY
// or HTTP_PROXY, as in host.js. MAGPIE_ADDR is passed as it is.
//
// A variable set to "" counts as unset, as Go reads the proxy variables:
// it is dropped, in any case, before the one above is added, so that the
// program does not go direct while Magpie takes its proxy. On Windows,
// which names variables in any case, MAGPIE_CONFIG_DIR and the MAGPIE_
// variables are read in any case too, as dataDir reads its variables.
export function childEnv(env, cwd, platform = process.platform) {
  const windows = platform === "win32"
  const out = { ...env }
  const named = (name, anyCase) => Object.keys(out).filter((k) => (anyCase ? k.toUpperCase() === name : k === name))
  const add = (name, value, anyCase) => {
    const found = named(name, anyCase)
    if (found.some((k) => out[k])) return
    for (const k of found) delete out[k]
    out[name] = value
  }
  const magpie = (name) => {
    if (windows) {
      const key = Object.keys(env).find((k) => k.toUpperCase() === `MAGPIE_${name}` && env[k])
      return key ? env[key] : ""
    }
    return env[`MAGPIE_${name}`] || env[`MAGPIE_${name.toLowerCase()}`] || ""
  }
  if (cwd) add("MAGPIE_CONFIG_DIR", cwd, windows)
  const proxies = {
    HTTPS_PROXY: magpie("HTTPS_PROXY") || magpie("ALL_PROXY"),
    HTTP_PROXY: magpie("HTTP_PROXY") || magpie("ALL_PROXY"),
    NO_PROXY: magpie("NO_PROXY"),
  }
  for (const [name, value] of Object.entries(proxies)) {
    if (value) add(name, value, true)
  }
  return out
}

// makeExecutable sets the execute bits of file when it has none: a package
// manager may unpack the program without them.
export function makeExecutable(file, platform = process.platform) {
  if (platform === "win32") return
  const mode = fs.statSync(file).mode
  if ((mode & 0o111) === 0) fs.chmodSync(file, (mode & 0o777) | 0o755)
}

// Supervisor keeps one program running. It starts it again after it ends
// on its own, waiting minDelay first, twice as long after each quick exit
// up to maxDelay, and minDelay again after a run of steadyAfter or longer.
// A quick exit is usually the port held by another host's program, which
// Magpie's plugin host leaves while it hands its calls to a new host.
export class Supervisor {
  constructor({
    file,
    args = [],
    env = process.env,
    spawn = childSpawn,
    log = (line) => process.stderr.write(`magpie-lamplighter: ${line}\n`),
    minDelay = 1000,
    maxDelay = 30_000,
    steadyAfter = 60_000,
    now = Date.now,
    setTimer = setTimeout,
    clearTimer = clearTimeout,
  }) {
    Object.assign(this, { file, args, env, spawn, log, minDelay, maxDelay, steadyAfter, now, setTimer, clearTimer })
    this.child = null
    this.timer = null
    this.delay = 0
    this.stopped = false
  }

  start() {
    if (this.stopped || this.child || this.timer) return
    this.run()
  }

  run() {
    this.timer = null
    if (this.stopped) return
    const started = this.now()
    let child
    try {
      // stdin is not the plugin host's (its protocol), and the program
      // logs to stderr, which Magpie keeps in its log.
      child = this.spawn(this.file, this.args, { env: this.env, stdio: ["ignore", "inherit", "inherit"], windowsHide: true })
    } catch (e) {
      this.log(`cannot start ${this.file}: ${e?.message ?? e}`)
      this.again(started)
      return
    }
    this.child = child
    let over = false
    const end = (why) => {
      if (over) return
      over = true
      if (this.child === child) this.child = null
      if (this.stopped) return
      this.log(`${why}; starting again in ${Math.round(this.nextDelay(started) / 1000)} s`)
      this.again(started)
    }
    // A program that can't be started gives "error" and may give no
    // "exit".
    child.once("error", (e) => end(`cannot start ${this.file}: ${e?.message ?? e}`))
    child.once("exit", (code, signal) => end(signal ? `exited on ${signal}` : `exited with code ${code}`))
  }

  nextDelay(started) {
    if (this.now() - started >= this.steadyAfter || this.delay === 0) return this.minDelay
    return Math.min(this.delay * 2, this.maxDelay)
  }

  again(started) {
    this.delay = this.nextDelay(started)
    this.timer = this.setTimer(() => this.run(), this.delay)
    this.timer?.unref?.()
  }

  // stop ends the program (SIGTERM, on which it shuts down) and starts it
  // no more.
  stop() {
    this.stopped = true
    if (this.timer) this.clearTimer(this.timer)
    this.timer = null
    const child = this.child
    this.child = null
    if (child && child.exitCode === null && child.signalCode === null) {
      try {
        child.kill()
      } catch {
        // already gone
      }
    }
  }
}

const sleep = (ms, signal) =>
  new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(signal.reason)
    const t = setTimeout(done, ms)
    function done() {
      signal?.removeEventListener("abort", abort)
      resolve()
    }
    function abort() {
      clearTimeout(t)
      reject(signal.reason)
    }
    signal?.addEventListener("abort", abort, { once: true })
  })

// callTool runs one of Lamplighter's tools through the internal listener
// at port: POST /api/tools/{name} with the API token read from tokenFile,
// answered with {"result": …} or {"error": "…"}. It gives the result as
// JSON text, as Lamplighter's MCP server does, and throws the error, which
// Magpie returns as the call's error.
//
// It reads tokenFile for each attempt: the program writes a new token each
// time it starts, and the program on port may have been started by
// another host, such as the one before Magpie replaced it. While the file
// cannot be read, the listener refuses connections or it refuses the token
// (403), callTool tries again for startWait. It reads the body of a 403
// for up to refusalWait.
//
// The errors it throws leave out the token: another program on port may
// echo the request in its answer.
export async function callTool({
  port,
  name,
  args,
  signal,
  tokenFile = tokenPath(),
  readToken = readTokenFile,
  fetch = globalThis.fetch,
  startWait = START_WAIT_MS,
  retryEvery = 250,
  refusalWait = 1000,
  now = Date.now,
}) {
  const body = JSON.stringify(toolArguments(name, args))
  const url = `http://127.0.0.1:${port}/api/tools/${encodeURIComponent(name)}`
  const deadline = now() + startWait
  let res
  let sent = ""
  for (;;) {
    let failure
    let token = ""
    try {
      if (!tokenFile) throw new Error("no data directory: neither LAMPLIGHTER_DATA_DIR, XDG_STATE_HOME nor a home directory is set")
      token = readToken(tokenFile)
      if (!token) throw new Error("the file is empty")
    } catch (e) {
      failure = `cannot read Lamplighter's API token${tokenFile ? ` from ${tokenFile}` : ""}: ${e?.message ?? e}`
    }
    if (token) {
      // aborts this attempt's body when it does not come in time
      const attempt = new AbortController()
      try {
        res = await fetch(url, {
          method: "POST",
          headers: { "Content-Type": "application/json", [TOKEN_HEADER]: token },
          body,
          signal: signal ? AbortSignal.any([signal, attempt.signal]) : attempt.signal,
        })
        sent = token
        if (res.status !== 403) break
        const reason = await refusal(res, token, refusalWait, () => attempt.abort())
        failure = `Lamplighter on 127.0.0.1:${port} refused the API token from ${tokenFile}${reason ? ` (${reason})` : ""}; it may use another data directory`
      } catch (e) {
        if (signal?.aborted) throw new Error(`${name}: Lamplighter did not answer in time`)
        failure = `Lamplighter is not running on 127.0.0.1:${port}: ${e?.message ?? e}`
      }
    }
    if (signal?.aborted) throw new Error(`${name}: Lamplighter did not answer in time`)
    if (now() >= deadline) throw new Error(failure)
    await sleep(retryEvery, signal).catch(() => {})
  }
  const raw = await res.text()
  let data = null
  try {
    data = JSON.parse(raw)
  } catch {
    // not JSON: reported below
  }
  if (res.ok && data && typeof data === "object" && typeof data.error === "string") throw new Error(withoutToken(data.error, sent))
  if (!res.ok || !data || typeof data !== "object" || !("result" in data)) {
    throw new Error(`Lamplighter answered HTTP ${res.status}${why(data, raw, sent)}`)
  }
  return JSON.stringify(data.result)
}

// withoutToken is text with each copy of token replaced.
const withoutToken = (text, token) => (token ? text.split(token).join("[API token]") : text)

// why is ": " and the error of an answer, data parsed from its body raw,
// without token; "" when it has none. It leaves out the token before it
// shortens the body, which could cut a token in two.
function why(data, raw, token) {
  const text = typeof data?.error === "string" ? withoutToken(data.error, token) : withoutToken(raw, token).trim().slice(0, 300)
  return text ? `: ${text}` : ""
}

// refusal is the error text of a refused request without token, "" when
// it has none or its body does not come within wait ms; then it calls
// abort to stop reading it.
async function refusal(res, token, wait, abort) {
  let timer
  const late = new Promise((resolve) => {
    timer = setTimeout(resolve, wait, null)
  })
  try {
    const raw = await Promise.race([res.text(), late])
    if (raw === null) {
      abort()
      return ""
    }
    let data = null
    try {
      data = JSON.parse(raw)
    } catch {
      // not JSON
    }
    return why(data, raw, token).slice(2)
  } catch {
    return ""
  } finally {
    clearTimeout(timer)
  }
}
