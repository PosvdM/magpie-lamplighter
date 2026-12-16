// Checks before npm packs the package (prepack) that dist/bin holds the
// program for every platform, built for package.json's version by
// scripts/build.sh. A package without them would install and then fail to
// start in Magpie, which installs plugins without running their scripts.
// No program may contain GOOGLE_WORDS: Lamplighter sends Google nothing.
import fs from "node:fs"
import path from "node:path"
import { fileURLToPath } from "node:url"

export const PLATFORMS = ["linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64", "windows-amd64", "windows-arm64"]

// GOOGLE_WORDS is testdata/google-words.txt as one pattern: what a
// request to Google needs. no_google_test.go checks the sources with it.
export const GOOGLE_WORDS = new RegExp(
  fs
    .readFileSync(path.join(path.dirname(fileURLToPath(import.meta.url)), "..", "testdata", "google-words.txt"), "utf8")
    .split("\n")
    .map((line) => line.trim())
    .filter((line) => line && !line.startsWith("#"))
    .join("|"),
  "i",
)

// problems lists what is wrong with the build in root. Paths are written
// with "/" on every platform. The execute bits are checked except on
// Windows, which has none.
export function problems(root, platform = process.platform) {
  const out = []
  const name = (file) => path.relative(root, file).split(path.sep).join("/")
  const version = JSON.parse(fs.readFileSync(path.join(root, "package.json"), "utf8")).version
  const bin = path.join(root, "dist", "bin")
  let built = ""
  try {
    built = fs.readFileSync(path.join(bin, "VERSION"), "utf8").trim()
  } catch {
    out.push("dist/bin/VERSION is missing")
  }
  if (built && built !== version) out.push(`dist/bin is built for ${built}, package.json says ${version}`)
  for (const p of PLATFORMS) {
    const file = path.join(bin, p, p.startsWith("windows-") ? "lamplighter.exe" : "lamplighter")
    let st
    try {
      st = fs.statSync(file)
    } catch {
      out.push(`${name(file)} is missing`)
      continue
    }
    if (!st.isFile() || st.size === 0) {
      out.push(`${name(file)} is empty`)
      continue
    }
    if (platform !== "win32" && !p.startsWith("windows-") && (st.mode & 0o111) === 0) out.push(`${name(file)} is not executable`)
    const word = fs.readFileSync(file).toString("latin1").match(GOOGLE_WORDS)
    if (word) out.push(`${name(file)} contains "${word[0]}"`)
  }
  return out
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const root = path.join(path.dirname(fileURLToPath(import.meta.url)), "..")
  const found = problems(root)
  if (found.length) {
    for (const p of found) console.error(p)
    console.error("Run `sh scripts/build.sh` first.")
    process.exit(1)
  }
}
