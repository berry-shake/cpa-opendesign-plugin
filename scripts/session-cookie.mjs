#!/usr/bin/env node
// ---------------------------------------------------------------------------
// UNSAFE, OPT-IN: pulls the OpenDesign console session cookie out of a local
// browser's cookie store and keeps the OpenDesign plugin's auth file in sync
// with it.
//
// A browser session cookie is a full OpenDesign console login: it is more
// privileged than an API key (it can read billing and change the account).
// This script reads the browser's cookie database (and, on macOS, the
// browser's Safe Storage key from the login keychain) only to copy the
// cookie into the CPA auth file, where the OpenDesign plugin uses it to read
// the plan's 5-hour and 7-day windows, the API wallet and the task check for
// the key card. Nothing is sent anywhere else and the cookie is never
// printed. Run it only if you accept that; to stop, stop this script and
// either clear the cookie in the key editor (checkbox "Remove the saved
// session cookie") or run this script with --clear, and sign the console
// session out on the OpenDesign website.
//
// Why a script: the console API only returns the plan limits with the
// browser's session cookie, and the cookie is re-issued on every console
// sign-in, so something has to copy it again now and then. The plugin itself
// never touches a browser: it only uses a cookie already present in the auth
// file (pasted in the key editor or written by this script).
//
// Everything is configurable: which browser and profile, which cookie and
// host, which auth file, and how often to pull. Run with --help.
// ---------------------------------------------------------------------------

import { execFileSync } from "node:child_process";
import { createDecipheriv, createHash, pbkdf2Sync } from "node:crypto";
import { chmodSync, copyFileSync, existsSync, mkdtempSync, readFileSync, readdirSync, renameSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir, homedir } from "node:os";
import { basename, dirname, join, resolve } from "node:path";

const UNSAFE_NOTICE =
  "UNSAFE, opt-in: this copies a full OpenDesign console login (the browser session cookie) " +
  "into the plugin's auth file so the key card can show the plan limits. The cookie never leaves " +
  "this machine except to the OpenDesign console API through the plugin, and is never printed.";

// The cookie the OpenDesign console (open-design.ai / the billing dashboard)
// signs in with. Only this cookie is read; the other cookies on the host are
// left alone.
const DEFAULT_COOKIE = "__Secure-better-auth.session_token";
const DEFAULT_HOST = "amr-api.open-design.ai";

// Chromium browsers and their macOS cookie encryption. All of them store the
// cookie in SQLite under <profile>/Cookies, encrypted with a key derived from
// the browser's Safe Storage password in the login keychain.
const BROWSERS = {
  edge: { dir: ["Microsoft Edge"], keychain: "Microsoft Edge Safe Storage" },
  chrome: { dir: ["Google Chrome"], keychain: "Google Chrome Safe Storage" },
  brave: { dir: ["BraveSoftware", "Brave-Browser"], keychain: "Brave Safe Storage" },
  chromium: { dir: ["Chromium"], keychain: "Chromium Safe Storage" },
  vivaldi: { dir: ["Vivaldi"], keychain: "Vivaldi Safe Storage" },
  arc: { dir: ["Arc", "User Data"], keychain: "Arc Safe Storage" },
};

// The auth file fields the plugin reads for a session-cookie login (see
// internal/opendesign/sessioncookie.go). Writing the cookie clears the stale
// email/workspace hints saved with an older cookie.
const FIELD_COOKIE = "account_session_cookie";
const FIELD_EMAIL = "account_session_email";
const FIELD_WORKSPACE = "account_session_workspace_name";
const FIELD_SAVED_AT = "account_session_saved_at";
const STALE_FIELDS = [FIELD_EMAIL, FIELD_WORKSPACE, FIELD_SAVED_AT];

// How often the watch loop pulls the cookie unless --interval says otherwise.
const DEFAULT_INTERVAL_SECONDS = 300;

function usage() {
  return `${UNSAFE_NOTICE}

Usage: node scripts/session-cookie.mjs [options]

Copies the OpenDesign console session cookie from a Chromium browser's cookie
store into the OpenDesign plugin's auth file, once (--once) or every
--interval seconds (the default). Each run prints only what it did; the
cookie value is never printed. Stop the loop with Ctrl+C.

Options:
  --once                 Pull once and exit (exit code 1 on failure).
  --interval <seconds>   Watch loop period (default ${DEFAULT_INTERVAL_SECONDS}).
  --dry-run              Show what would change, write nothing.
  --clear                Remove the session cookie from the auth file and exit
                         (the browser cookie is not touched).
  --auth-file <path>     The plugin auth file to update. Default: the one
                         opendesign auth file in --auth-dir.
  --auth-dir <path>      Where to look for the auth file (default
                         ~/.cliproxyapi/runtime/auths.local).
  --browser <name>       ${Object.keys(BROWSERS).join(", ")} (default edge).
  --profile <name>       Browser profile directory (default Default).
  --cookie-db <path>     Read this Cookies SQLite file instead of the
                         browser/profile default.
  --host <host>          Cookie host (default ${DEFAULT_HOST}).
  --cookie <name>        Cookie name (default ${DEFAULT_COOKIE}).
  --keychain <service>   macOS keychain service holding the browser's Safe
                         Storage password (default: the browser's own).
  --help, -h             Show this help.

On macOS only: the cookie is encrypted with a key derived from the browser's
Safe Storage password, read non-interactively with \`security\`. Other systems
can paste the cookie in the key editor on the OpenDesign plugin page.
`;
}

function parseArgs(argv) {
  const opts = {
    once: false, dryRun: false, clear: false, help: false,
    interval: DEFAULT_INTERVAL_SECONDS, authFile: "", authDir: "", browser: "edge", profile: "Default",
    cookieDb: "", host: DEFAULT_HOST, cookie: DEFAULT_COOKIE, keychain: "",
  };
  const take = (i, name) => {
    const value = argv[i + 1];
    if (value === undefined || value.startsWith("--")) throw new Error(`${name} needs a value`);
    return value;
  };
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    switch (arg) {
      case "--once": opts.once = true; break;
      case "--dry-run": opts.dryRun = true; break;
      case "--clear": opts.clear = true; break;
      case "--help": case "-h": opts.help = true; break;
      case "--interval": opts.interval = Number(take(i++, arg)); break;
      case "--auth-file": opts.authFile = take(i++, arg); break;
      case "--auth-dir": opts.authDir = take(i++, arg); break;
      case "--browser": opts.browser = take(i++, arg).toLowerCase(); break;
      case "--profile": opts.profile = take(i++, arg); break;
      case "--cookie-db": opts.cookieDb = take(i++, arg); break;
      case "--host": opts.host = take(i++, arg); break;
      case "--cookie": opts.cookie = take(i++, arg); break;
      case "--keychain": opts.keychain = take(i++, arg); break;
      default: throw new Error(`unknown option ${arg} (try --help)`);
    }
  }
  if (opts.help) return opts;
  if (!Number.isFinite(opts.interval) || opts.interval < 1) throw new Error("--interval must be a number of seconds, 1 or more");
  if (!opts.cookieDb && !BROWSERS[opts.browser]) throw new Error(`unknown browser ${opts.browser}; use ${Object.keys(BROWSERS).join(", ")}`);
  return opts;
}

function expand(path) {
  return path.startsWith("~/") ? join(homedir(), path.slice(2)) : path;
}

/** Where the browser keeps its Cookies SQLite file. */
function cookieDbPath(opts) {
  if (opts.cookieDb) return expand(opts.cookieDb);
  const dir = BROWSERS[opts.browser].dir;
  return join(homedir(), "Library", "Application Support", ...dir, opts.profile, "Cookies");
}

function keychainService(opts) {
  return opts.keychain || BROWSERS[opts.browser].keychain;
}

/** The auth file to update: --auth-file, or the one opendesign auth file in --auth-dir. */
function findAuthFile(opts) {
  if (opts.authFile) return resolve(expand(opts.authFile));
  const dir = resolve(expand(opts.authDir || join(homedir(), ".cliproxyapi", "runtime", "auths.local")));
  if (!existsSync(dir)) throw new Error(`auth directory ${dir} does not exist; pass --auth-file`);
  const found = [];
  for (const name of readdirSync(dir)) {
    if (!name.endsWith(".json")) continue;
    try {
      const fields = JSON.parse(readFileSync(join(dir, name), "utf8"));
      if (fields && fields.type === "opendesign") found.push(join(dir, name));
    } catch {
      // Not an auth file we can read; skip it.
    }
  }
  if (found.length === 1) return found[0];
  if (!found.length) throw new Error(`no opendesign auth file in ${dir}; pass --auth-file`);
  throw new Error(`more than one opendesign auth file in ${dir} (${found.map((p) => basename(p)).join(", ")}); pass --auth-file`);
}

/**
 * The decrypted cookie of the browser profile: "<host hash><value>" where the
 * first 32 bytes are SHA-256(host). Chromium on macOS encrypts it with
 * AES-128-CBC under a key derived from the browser's Safe Storage password
 * (PBKDF2-HMAC-SHA1, 1003 rounds, 16 bytes, salt "saltysalt", IV 16 spaces).
 */
async function readBrowserCookie(opts) {
  if (process.platform !== "darwin") {
    throw new Error("reading a browser's cookie store is only supported on macOS; paste the cookie in the key editor on the OpenDesign plugin page");
  }
  const dbPath = cookieDbPath(opts);
  if (!existsSync(dbPath)) throw new Error(`cookie store not found: ${dbPath}`);
  // Copy the database with its journal/WAL so a running browser's locks do
  // not matter and a write mid-copy cannot corrupt the read.
  const scratch = mkdtempSync(join(tmpdir(), "opendesign-cookie-"));
  let password = "";
  try {
    for (const suffix of ["", "-wal", "-shm", "-journal"]) {
      if (existsSync(dbPath + suffix)) copyFileSync(dbPath + suffix, join(scratch, "Cookies" + suffix));
    }
    password = execFileSync("/usr/bin/security", ["find-generic-password", "-s", keychainService(opts), "-w"], {
      encoding: "utf8", stdio: ["ignore", "pipe", "pipe"],
    }).trim();
    if (!password) throw new Error(`the keychain has no Safe Storage password for ${keychainService(opts)}`);
    const { DatabaseSync } = await require_sqlite();
    const db = new DatabaseSync(join(scratch, "Cookies"));
    try {
      const row = db.prepare("SELECT encrypted_value FROM cookies WHERE host_key = ? AND name = ? LIMIT 1").get(opts.host, opts.cookie);
      if (!row) throw new Error(`no ${opts.cookie} cookie for ${opts.host} in ${dbPath}; sign in to the OpenDesign console in ${opts.browser} first`);
      return decryptCookie(row.encrypted_value, password, opts.host, opts.cookie);
    } finally {
      db.close();
    }
  } finally {
    rmSync(scratch, { recursive: true, force: true });
  }
}

// node:sqlite is built in (Node 22.5+); loaded with createRequire so older
// Node releases without it still run --help.
async function require_sqlite() {
  const { createRequire } = await import("node:module");
  return createRequire(import.meta.url)("node:sqlite");
}

function decryptCookie(encrypted, password, host, cookieName) {
  const raw = Buffer.from(encrypted);
  if (raw.length < 3 || raw.subarray(0, 3).toString("latin1") !== "v10") {
    throw new Error("unsupported cookie encryption (expected the macOS v10 format)");
  }
  const key = pbkdf2Sync(password, "saltysalt", 1003, 16, "sha1");
  const decipher = createDecipheriv("aes-128-cbc", key, Buffer.alloc(16, 0x20));
  let plain;
  try {
    plain = Buffer.concat([decipher.update(raw.subarray(3)), decipher.final()]);
  } catch {
    throw new Error("cannot decrypt the cookie: the Safe Storage password does not match this browser profile");
  }
  const hostHash = createHash("sha256").update(host).digest();
  if (plain.length <= hostHash.length || !plain.subarray(0, hostHash.length).equals(hostHash)) {
    throw new Error("decrypted cookie does not belong to " + host);
  }
  const value = plain.subarray(hostHash.length).toString("utf8");
  if (!validCookieValue(value)) throw new Error("the browser cookie is not a valid single cookie value");
  return { value, stored: `${cookieName}=${value}` };
}

// The same rule the plugin applies (ValidSessionCookie in sessioncookie.go):
// visible ASCII without spaces, ';' or line breaks, and a value that is
// name=value or at least 16 characters.
function validCookieValue(value) {
  if (!value || value.length > 8192 || value.includes(";")) return false;
  for (let i = 0; i < value.length; i++) {
    const code = value.charCodeAt(i);
    if (code < 0x21 || code > 0x7e) return false;
  }
  return value.includes("=") || value.length >= 16;
}

function maskCookie(stored) {
  const at = stored.indexOf("=");
  const secret = at >= 0 ? stored.slice(at + 1) : stored;
  if (secret.length <= 4) return "…";
  return at >= 0 ? `${stored.slice(0, at + 1)}…${secret.slice(-4)}` : `…${secret.slice(-4)}`;
}

/** Writes the cookie into the auth file atomically when it changed; false when it already matches. */
function syncCookie(opts, cookie) {
  const authFile = findAuthFile(opts);
  let fields;
  let mode = 0o600;
  try {
    fields = JSON.parse(readFileSync(authFile, "utf8"));
    mode = statSync(authFile).mode & 0o777;
  } catch (error) {
    throw new Error(`cannot read auth file ${authFile}: ${error.message}`);
  }
  if (!fields || fields.type !== "opendesign") throw new Error(`${authFile} is not an opendesign auth file`);
  // A stored cookie without its cookie name gets the name added, so compare
  // the value part only (the plugin accepts both forms).
  const stored = String(fields[FIELD_COOKIE] || "").trim();
  const hasName = stored.includes("=");
  const bare = cookie.stored.slice(cookie.stored.indexOf("=") + 1);
  // Same value, with the cookie name either way: nothing to change.
  if ((hasName && stored === cookie.stored) || (!hasName && stored === bare)) return { authFile, changed: false };
  if (opts.dryRun) return { authFile, changed: true, dryRun: true };
  const next = { ...fields };
  for (const stale of STALE_FIELDS) delete next[stale];
  next[FIELD_COOKIE] = cookie.stored;
  next[FIELD_SAVED_AT] = new Date().toISOString().replace(/\.\d{3}Z$/, "Z");
  // Write beside the target and rename so the plugin never reads half a file.
  const temp = join(dirname(authFile), `.${basename(authFile)}.${process.pid}.tmp`);
  try {
    writeFileSync(temp, JSON.stringify(next), { mode: 0o600 });
    chmodSync(temp, mode === 0 ? 0o600 : mode);
    renameSync(temp, authFile);
  } catch (error) {
    try { rmSync(temp, { force: true }); } catch { /* ignore */ }
    throw new Error(`cannot write auth file ${authFile}: ${error.message}`);
  }
  return { authFile, changed: true };
}

/** Removes the cookie login from the auth file; returns false when there was none. */
function clearCookie(opts) {
  const authFile = findAuthFile(opts);
  const fields = JSON.parse(readFileSync(authFile, "utf8"));
  if (!fields || fields.type !== "opendesign") throw new Error(`${authFile} is not an opendesign auth file`);
  if (!(FIELD_COOKIE in fields)) return { authFile, changed: false };
  if (opts.dryRun) return { authFile, changed: true, dryRun: true };
  const next = { ...fields };
  for (const key of [FIELD_COOKIE, ...STALE_FIELDS]) delete next[key];
  const temp = join(dirname(authFile), `.${basename(authFile)}.${process.pid}.tmp`);
  try {
    writeFileSync(temp, JSON.stringify(next), { mode: 0o600 });
    renameSync(temp, authFile);
  } catch (error) {
    try { rmSync(temp, { force: true }); } catch { /* ignore */ }
    throw new Error(`cannot write auth file ${authFile}: ${error.message}`);
  }
  return { authFile, changed: true };
}

function stamp() {
  return new Date().toISOString();
}

async function pullOnce(opts) {
  const cookie = await readBrowserCookie(opts);
  const result = syncCookie(opts, cookie);
  if (!result.changed) {
    console.log(`${stamp()} ${result.authFile}: session cookie unchanged (${maskCookie(cookie.stored)})`);
  } else if (result.dryRun) {
    console.log(`${stamp()} ${result.authFile}: would store session cookie ${maskCookie(cookie.stored)} (dry run)`);
  } else {
    console.log(`${stamp()} ${result.authFile}: session cookie stored (${maskCookie(cookie.stored)})`);
  }
}

async function main() {
  let opts;
  try {
    opts = parseArgs(process.argv.slice(2));
  } catch (error) {
    console.error(`session-cookie: ${error.message}`);
    process.exit(2);
  }
  if (opts.help) {
    console.log(usage());
    return;
  }
  if (opts.clear) {
    try {
      const result = clearCookie(opts);
      if (!result.changed) console.log(`${stamp()} ${result.authFile}: no session cookie stored`);
      else console.log(`${stamp()} ${result.authFile}: session cookie removed${result.dryRun ? " (dry run)" : ""}`);
    } catch (error) {
      console.error(`session-cookie: ${error.message}`);
      process.exit(1);
    }
    return;
  }
  if (opts.once) {
    try {
      await pullOnce(opts);
    } catch (error) {
      console.error(`session-cookie: ${error.message}`);
      process.exit(1);
    }
    return;
  }
  console.error(UNSAFE_NOTICE);
  console.error(`Watching ${cookieDbPath(opts)} every ${opts.interval}s; stop with Ctrl+C.`);
  let stopped = false;
  const stop = () => {
    stopped = true;
    console.error(`\n${stamp()} stopped`);
  };
  process.on("SIGINT", stop);
  process.on("SIGTERM", stop);
  const loop = async () => {
    if (stopped) return;
    try {
      await pullOnce(opts);
    } catch (error) {
      // A browser update or a signed-out console is not fatal: keep watching
      // so the next cookie is picked up once it appears.
      console.error(`${stamp()} session-cookie: ${error.message}`);
    }
    if (!stopped) setTimeout(() => void loop(), opts.interval * 1000);
  };
  void loop();
}

void main();
