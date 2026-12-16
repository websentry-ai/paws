#!/usr/bin/env node
// Downloads the paws release binary for this platform into vendor/, verified against
// the release's checksums.txt, then sets the install up (setUp). Runs as postinstall; when npm
// skips lifecycle scripts (--ignore-scripts, or npm 11's allow-scripts), bin/paws.js does both on
// its first run instead. No network after that.
//
// Asset names must match .goreleaser.yaml: paws_<version>_<os>_<arch>.tar.gz (.zip on Windows).
"use strict";

const crypto = require("crypto");
const fs = require("fs");
const https = require("https");
const os = require("os");
const path = require("path");
const { execFileSync, spawnSync } = require("child_process");

const pkg = require("./package.json");
const VENDOR = path.join(__dirname, "vendor");
const EXE = process.platform === "win32" ? "paws.exe" : "paws";
const BINARY = path.join(VENDOR, EXE);
// PAWS_DOWNLOAD_BASE points at a mirror or a local test server holding the same assets.
const BASE = process.env.PAWS_DOWNLOAD_BASE || `https://github.com/websentry-ai/paws/releases/download/v${pkg.version}`;

function target() {
  const goos = { darwin: "darwin", linux: "linux", win32: "windows" }[process.platform];
  const goarch = { x64: "amd64", arm64: "arm64" }[process.arch];
  if (!goos || !goarch) {
    throw new Error(`paws has no build for ${process.platform}/${process.arch}`);
  }
  const ext = goos === "windows" ? "zip" : "tar.gz";
  return `paws_${pkg.version}_${goos}_${goarch}.${ext}`;
}

// Redirects may not downgrade to http: the archive and checksums.txt come from the same place,
// so a downgraded pair would verify against itself. Plain http is only for a local test BASE.
const ALLOW_HTTP = BASE.startsWith("http://");

function fetch(url, redirects = 5) {
  return new Promise((resolve, reject) => {
    if (url.startsWith("file://")) {
      fs.readFile(new URL(url), (err, data) => (err ? reject(err) : resolve(data)));
      return;
    }
    const client = url.startsWith("http://") ? require("http") : https;
    client
      .get(url, { headers: { "User-Agent": "unbound-paws-installer" } }, (res) => {
        if ([301, 302, 303, 307, 308].includes(res.statusCode) && res.headers.location && redirects > 0) {
          res.resume();
          const nextUrl = new URL(res.headers.location, url);
          const next = nextUrl.toString();
          // Only follow to https (or http for a local test BASE): never file:// or other schemes.
          if (nextUrl.protocol !== "https:" && !(nextUrl.protocol === "http:" && ALLOW_HTTP)) {
            reject(new Error(`refusing redirect from ${url} to ${next}`));
            return;
          }
          resolve(fetch(next, redirects - 1));
          return;
        }
        if (res.statusCode !== 200) {
          res.resume();
          reject(new Error(`GET ${url} -> HTTP ${res.statusCode}`));
          return;
        }
        const chunks = [];
        res.on("data", (c) => chunks.push(c));
        res.on("end", () => resolve(Buffer.concat(chunks)));
        res.on("error", reject);
      })
      .on("error", reject);
  });
}

async function ensureBinary() {
  if (fs.existsSync(BINARY)) {
    return BINARY;
  }
  const asset = target();
  const [archive, sums] = await Promise.all([fetch(`${BASE}/${asset}`), fetch(`${BASE}/checksums.txt`)]);

  const line = sums.toString("utf8").split("\n").find((l) => l.trim().endsWith(`  ${asset}`));
  if (!line) {
    throw new Error(`checksums.txt has no entry for ${asset}`);
  }
  const want = line.trim().split(/\s+/)[0];
  const got = crypto.createHash("sha256").update(archive).digest("hex");
  if (got !== want) {
    throw new Error(`checksum mismatch for ${asset}: want ${want}, got ${got}`);
  }

  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "paws-"));
  try {
    const file = path.join(tmp, asset);
    fs.writeFileSync(file, archive);
    // bsdtar (macOS, Windows 10+) and GNU tar both read .tar.gz; only bsdtar reads .zip. On Windows,
    // Git Bash puts GNU tar first on PATH, so call the system bsdtar by its full path.
    const tar = process.platform === "win32" ? path.join(process.env.SystemRoot || "C:\\Windows", "System32", "tar.exe") : "tar";
    execFileSync(tar, ["-xf", file, "-C", tmp, EXE], { stdio: "ignore" });
    fs.mkdirSync(VENDOR, { recursive: true });
    const staged = path.join(VENDOR, `.${EXE}.${process.pid}`);
    fs.copyFileSync(path.join(tmp, EXE), staged);
    fs.chmodSync(staged, 0o755);
    fs.renameSync(staged, BINARY);
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
  return BINARY;
}

// newer reports whether version a (x.y.z[-pre]) is newer than b, semver style: a release is newer
// than its own prereleases (0.4.0 > 0.4.0-rc.1).
function newer(a, b) {
  const [ca, prea = ""] = a.split(/-(.*)/);
  const [cb, preb = ""] = b.split(/-(.*)/);
  const pa = ca.split(".").map(Number);
  const pb = cb.split(".").map(Number);
  for (let i = 0; i < 3; i++) {
    if (pa[i] !== pb[i]) return pa[i] > pb[i];
  }
  if (prea === preb) return false;
  if (!prea || !preb) return !prea;
  // Semver: compare dot-separated identifiers; numbers numerically, and a number ranks below letters.
  const ia = prea.split(".");
  const ib = preb.split(".");
  for (let i = 0; i < Math.min(ia.length, ib.length); i++) {
    if (ia[i] === ib[i]) continue;
    const na = /^\d+$/.test(ia[i]);
    const nb = /^\d+$/.test(ib[i]);
    if (na && nb) return Number(ia[i]) > Number(ib[i]);
    if (na !== nb) return nb;
    return ia[i] > ib[i];
  }
  return ia.length > ib.length;
}

// refreshHookCopy upgrades the copy `paws init` made for the hook (<paws home>/bin), if there is one,
// so `npm i -g unbound-paws@latest` is the whole upgrade. Every repo's hook runs that one copy, so it
// is only replaced by a newer release (or when it no longer runs), never by an older pinned or npx'd
// one, and a local build (`paws dev`) is left alone. Same rename-into-place as init. It reports false
// when it left an older copy for a later run (an elevated Windows shell, a folder others can write).
function refreshHookCopy(bin) {
  const copy = hookCopyPath();
  const windows = process.platform === "win32";
  // Only an unprivileged install by the copy's owner refreshes it: never root or an elevated Windows
  // shell (`sudo npm i -g` would run or write through a binary and folder the user controls), never
  // through a symlink. Windows has no uid: npm's global folder and the copy are both in the user's
  // profile, as with `paws init`.
  if (!windows && process.getuid() === 0) return true; // root never replaces a user's copy, as before: nothing to wait for
  const dir = path.dirname(copy);
  let st, dst;
  try {
    st = fs.lstatSync(copy);
    dst = fs.lstatSync(dir);
  } catch (err) {
    // No copy yet: nothing to refresh. Any other error (a folder it can't search) leaves it for a later run.
    return err.code === "ENOENT";
  }
  if (!st.isFile() || !dst.isDirectory()) return true;
  if (windows && elevated()) {
    console.warn(`unbound-paws: left the paws hook binary at ${copy} alone in an elevated shell; run \`npm i -g unbound-paws@latest\` again in a normal one`);
    return false;
  }
  if (!windows) {
    const uid = process.getuid();
    if (st.uid !== uid || dst.uid !== uid) return true; // another user's copy: never this install's to replace
    if ((dst.mode & 0o022) !== 0) return false; // a folder others can write: left until its mode is fixed
  }
  let current = null;
  try {
    current = execFileSync(copy, ["version"], { encoding: "utf8", timeout: 5000 });
  } catch {
    // Doesn't run: replace it.
  }
  if (current !== null) {
    const m = /^paws (\d+\.\d+\.\d+(-\S+)?)$/.exec(current.trim());
    // A source build (0.2.0-dev, dev) is someone's own; leave it.
    if (!m || /dev/.test(m[1]) || !newer(pkg.version, m[1])) return true;
  }
  // Windows can't replace a running .exe but can rename it: the old one moves aside (a hook mid-run
  // keeps using it), after the previous leftover is cleared, as `paws init` does. A leftover that
  // still runs can't be deleted either, so it moves aside under another name.
  if (windows) {
    try {
      fs.rmSync(`${copy}.old`, { force: true });
    } catch {
      fs.renameSync(`${copy}.old`, `${copy}.old.${process.pid}`);
    }
  }
  const staged = path.join(dir, `.${EXE}.${process.pid}`);
  fs.copyFileSync(bin, staged, fs.constants.COPYFILE_EXCL); // never through a planted file or link
  fs.chmodSync(staged, 0o755);
  if (windows) {
    fs.renameSync(copy, `${copy}.old`);
    try {
      fs.renameSync(staged, copy);
    } catch (err) {
      fs.renameSync(`${copy}.old`, copy); // keep the hook working on the old copy
      fs.rmSync(staged, { force: true });
      throw err;
    }
  } else {
    fs.renameSync(staged, copy);
  }
  console.error(`updated the paws hook binary at ${copy}`); // stderr: bin/paws.js may run this before a command's output
  return true;
}

// elevated reports whether this Windows process runs elevated (high integrity), as `Run as
// administrator` does; when whoami can't tell, it counts as elevated.
function elevated() {
  try {
    const whoami = path.join(process.env.SystemRoot || "C:\\Windows", "System32", "whoami.exe");
    return execFileSync(whoami, ["/groups"], { encoding: "utf8", timeout: 5000 }).includes("S-1-16-12288");
  } catch {
    return true;
  }
}

// finishUpdate rewrites the registered paws hooks the way this version writes them, as `unbound-paws update`
// does after its own npm install. On Windows that update can't run npm itself, so this is the only step that
// moves Codex's hook from 0.5.1's command, which PowerShell can't run, to one it can. Not in an elevated shell,
// as with the hook binary. It runs in the folder npm was run from (npm's INIT_CWD), not the package's, so a project's
// own hook there is rewritten too. npm shows a postinstall's output only when it fails, yet Codex skips a changed hook
// with no message until the user trusts it again: that warning, or a refresh that failed, goes to the console as well.
// It reports false when it did not run (an elevated shell), and throws when the rewrite failed: setUp then tries again.
function finishUpdate(bin) {
  if (process.platform !== "win32") return true;
  if (elevated()) return false;
  const r = spawnSync(bin, ["update", "--finish"], { encoding: "utf8", timeout: 60000, cwd: process.env.INIT_CWD || process.cwd() });
  // stderr only: bin/paws.js may run this before a command's own output. What it printed before a timeout counts too:
  // a hook it rewrote by then asks to be trusted again only this once.
  const out = (r.stdout || "") + (r.stderr || "");
  process.stderr.write(out);
  const failed = r.error || r.status !== 0;
  // npm hides a postinstall's output unless the install fails: a request to trust the hook again, or a failed
  // refresh, goes to the console too. Run from bin/paws.js (a hook's call included), stderr is enough.
  if (process.env.npm_lifecycle_event === "postinstall" && !process.stderr.isTTY && (failed || /WARNING|trust/.test(out))) {
    toConsole(out + (failed ? `unbound-paws: could not refresh the paws hooks (run \`unbound-paws init\` again)\n` : ""));
  }
  if (r.error) throw r.error;
  if (r.status !== 0) throw new Error(`update --finish exited ${r.status}`);
  return true;
}

// toConsole writes text to the Windows console this process runs in, past npm's pipes, if there is one.
function toConsole(text) {
  try {
    const fd = fs.openSync("\\\\.\\CONOUT$", "w");
    fs.writeSync(fd, text);
    fs.closeSync(fd);
  } catch {
    // No console (a service, a scheduled task): the warning is in npm's log.
  }
}

// useNativeLauncher replaces bin/paws.js, the launcher npm links as `unbound-paws`, with the binary
// itself, so the command (and the Claude Code hook that runs it) doesn't start Node on every call.
// Windows keeps the Node launcher: npm's .cmd shim there always runs node.
function useNativeLauncher(bin) {
  if (process.platform === "win32") return;
  const launcher = path.join(__dirname, "bin", "paws.js");
  const staged = `${launcher}.${process.pid}`;
  fs.copyFileSync(bin, staged);
  fs.chmodSync(staged, 0o755);
  fs.renameSync(staged, launcher);
}

// hookCopyPath is the copy `paws init` makes for the hook: <paws home>/bin/paws(.exe).
function hookCopyPath() {
  const home = process.env.PAWS_HOME && path.isAbsolute(process.env.PAWS_HOME) ? process.env.PAWS_HOME : path.join(os.homedir(), ".paws");
  return path.join(home, "bin", EXE);
}

// setUpMarkers mark setUp finished for this user's paws home (a shared install serves several): one in the package,
// keyed by the hook copy's path, or, when the package is another user's (sudo npm i -g), one beside the hook copy,
// keyed by the package and its version. Until one is there, bin/paws.js runs setUp again.
function setUpMarkers() {
  const hash = (s) => crypto.createHash("sha256").update(s).digest("hex").slice(0, 16);
  const copy = hookCopyPath();
  return [path.join(VENDOR, `.set-up-${hash(copy)}`), path.join(path.dirname(copy), `.npm-set-up-${hash(`${VENDOR}\n${pkg.version}`)}`)];
}

function setUpDone() {
  return setUpMarkers().some((m) => fs.existsSync(m));
}

// setUp does what installing the package does once its binary is in place: the hook copy refreshed, the hooks rewritten
// (finishUpdate, Windows only), then the native launcher. No step fails the install or the command. Until the hook copy
// is current (or there is none, or it is not this user's to replace) and the hooks are rewritten, the Node launcher
// stays and no marker is written, so bin/paws.js tries again on the next run (after an elevated Windows shell or an
// error). A launcher in a package this user can't write (sudo
// npm i -g) stays the Node one, without a warning on every run.
function setUp(bin) {
  let refreshed = false;
  try {
    refreshed = refreshHookCopy(bin);
  } catch (err) {
    console.warn(`unbound-paws: could not update the paws hook binary: ${err.message} (run \`unbound-paws init\` again)`);
  }
  if (!refreshed) return;
  try {
    if (!finishUpdate(bin)) return; // an elevated shell: the next run in a normal one
  } catch (err) {
    console.warn(`unbound-paws: could not refresh the paws hooks: ${err.message} (run \`unbound-paws init\` again)`);
    return;
  }
  try {
    useNativeLauncher(bin);
  } catch (err) {
    // The Node launcher still works, just slower.
    if (!["EACCES", "EPERM", "EROFS"].includes(err.code)) console.warn(`unbound-paws: kept the Node launcher: ${err.message}`);
  }
  for (const m of setUpMarkers()) {
    try {
      fs.writeFileSync(m, "");
      return;
    } catch {
      // Not this user's to write: the next place.
    }
  }
}

module.exports = { ensureBinary, setUp, setUpDone, BINARY };

if (require.main === module) {
  ensureBinary().then(
    (bin) => {
      console.log(`paws ${pkg.version} installed at ${bin}`);
      setUp(bin);
    },
    (err) => {
      // Never fail the npm install: bin/paws.js retries on first run and reports the error there.
      console.warn(`unbound-paws: could not download the paws binary yet: ${err.message}`);
    }
  );
}
