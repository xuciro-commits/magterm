#!/usr/bin/env node
// Sample S3 (L2/L3 Edit Friction Guard): Exact unique-match atomic UTF-8 file patcher.
// Safety invariants:
// 1. Strict fatal UTF-8 validation (refuses binary or invalid UTF-8 bytes without corruption).
// 2. Refuses symlinks via lstatSync (never silently replaces a symlink with a regular file).
// 3. Supports --expect-sha256 optimistic precondition check and re-checks mtime/size before rename.
//    Note: atomic rename guarantees crash-atomicity, not lock-free multi-writer exclusion.

import { createHash, randomBytes } from "node:crypto";
import {
  chmodSync,
  existsSync,
  lstatSync,
  readFileSync,
  renameSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { basename, dirname, join, resolve } from "node:path";
import { pathToFileURL } from "node:url";

const strictUTF8 = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });

function sha256(buf) {
  return createHash("sha256").update(buf).digest("hex");
}

function hasLoneSurrogate(str) {
  if (typeof str.isWellFormed === "function") return !str.isWellFormed();
  for (let i = 0; i < str.length; i++) {
    const c = str.charCodeAt(i);
    if (c >= 0xd800 && c <= 0xdbff) {
      if (i + 1 >= str.length) return true;
      const n = str.charCodeAt(i + 1);
      if (n < 0xdc00 || n > 0xdfff) return true;
      i++;
    } else if (c >= 0xdc00 && c <= 0xdfff) {
      return true;
    }
  }
  return false;
}

export function applySafePatch({
  file,
  oldText,
  newText,
  allowMultiple = false,
  dryRun = false,
  expectSha256 = "",
}) {
  if (!file) throw new Error("file is required");
  if (typeof oldText !== "string" || oldText.length === 0) {
    throw new Error("oldText must be a non-empty string");
  }
  if (typeof newText !== "string") {
    throw new Error("newText must be a string");
  }
  if (hasLoneSurrogate(oldText) || hasLoneSurrogate(newText)) {
    const err = new Error("lone_surrogate_refused: replacement text contains unpaired UTF-16 surrogate");
    err.code = "EINVALID_UTF8";
    throw err;
  }
  if (oldText.includes("\u0000") || newText.includes("\u0000")) {
    const err = new Error("binary_nul_refused: replacement text contains NUL byte");
    err.code = "EBINARY";
    throw err;
  }
  const expectedNorm = String(expectSha256 || "").trim().toLowerCase();
  if (expectedNorm && !/^[0-9a-f]{64}$/.test(expectedNorm)) {
    const err = new Error("invalid_expect_sha256");
    err.code = "EINVAL";
    throw err;
  }

  const abs = resolve(file);
  if (!existsSync(abs)) {
    const err = new Error("target_not_found: " + abs);
    err.code = "ENOENT";
    throw err;
  }
  const stBefore = lstatSync(abs);
  if (stBefore.isSymbolicLink()) {
    const err = new Error("symlink_refused: refusing to patch symlink " + basename(abs));
    err.code = "ESYMLINK";
    throw err;
  }
  if (!stBefore.isFile()) {
    const err = new Error("not_regular_file: " + basename(abs));
    err.code = "EINVAL";
    throw err;
  }

  const rawBefore = readFileSync(abs);
  const hashBefore = sha256(rawBefore);
  if (expectedNorm && hashBefore !== expectedNorm) {
    const err = new Error(`precondition_sha256_mismatch: expected=${expectedNorm} got=${hashBefore}`);
    err.code = "ECONFLICT";
    throw err;
  }
  if (rawBefore.includes(0)) {
    const err = new Error("binary_nul_refused: file contains NUL byte");
    err.code = "EBINARY";
    throw err;
  }

  let textBefore;
  try {
    textBefore = strictUTF8.decode(rawBefore);
  } catch {
    const err = new Error("invalid_utf8_refused: file contains non-UTF-8 bytes");
    err.code = "EINVALID_UTF8";
    throw err;
  }

  let count = 0;
  let pos = 0;
  while (true) {
    const idx = textBefore.indexOf(oldText, pos);
    if (idx === -1) break;
    count++;
    pos = idx + oldText.length;
  }

  if (count === 0) {
    const err = new Error("zero_match: target block not found in " + basename(abs));
    err.code = "EZERO";
    throw err;
  }
  if (count > 1 && !allowMultiple) {
    const err = new Error(
      `ambiguous_match: found ${count} occurrences in ${basename(abs)}; refine context or set allowMultiple`
    );
    err.code = "EAMBIGUOUS";
    throw err;
  }

  const textAfter = allowMultiple
    ? textBefore.split(oldText).join(newText)
    : textBefore.replace(oldText, () => newText);
  const rawAfter = Buffer.from(textAfter, "utf8");
  const hashAfter = sha256(rawAfter);

  if (dryRun) {
    return {
      status: "dry_run_ok",
      replacements: count,
      sha256_before: hashBefore,
      sha256_after: hashAfter,
    };
  }

  const tmp = join(
    dirname(abs),
    `.safe-patch.${basename(abs)}.${process.pid}.${randomBytes(5).toString("hex")}`
  );
  try {
    writeFileSync(tmp, rawAfter);
    chmodSync(tmp, stBefore.mode);
    // Re-check target identity & hash immediately before rename to catch concurrent edits.
    const stNow = lstatSync(abs);
    if (stNow.isSymbolicLink() || stNow.ino !== stBefore.ino || stNow.size !== stBefore.size || stNow.mtimeMs !== stBefore.mtimeMs || sha256(readFileSync(abs)) !== hashBefore) {
      const err = new Error("concurrent_modification_detected: target changed during patch");
      err.code = "ECONFLICT";
      throw err;
    }
    renameSync(tmp, abs);
  } catch (e) {
    try {
      rmSync(tmp, { force: true });
    } catch {}
    throw e;
  }

  return {
    status: "patched",
    replacements: count,
    sha256_before: hashBefore,
    sha256_after: hashAfter,
  };
}

function cli() {
  const args = process.argv.slice(2);
  let file = "";
  let oldText = "";
  let newText = "";
  let allowMultiple = false;
  let dryRun = false;
  let stdinJSON = false;
  let expectSha256 = "";
  for (let i = 0; i < args.length; i++) {
    const a = args[i];
    if (a === "--file" && i + 1 < args.length) file = args[++i];
    else if (a === "--old" && i + 1 < args.length) oldText = args[++i];
    else if (a === "--new" && i + 1 < args.length) newText = args[++i];
    else if (a === "--expect-sha256" && i + 1 < args.length) expectSha256 = args[++i];
    else if (a === "--allow-multiple") allowMultiple = true;
    else if (a === "--dry-run") dryRun = true;
    else if (a === "--stdin-json") stdinJSON = true;
    else throw new Error("unknown argument: " + a);
  }
  if (stdinJSON) {
    const spec = JSON.parse(readFileSync(0, "utf8"));
    file = spec.file || file;
    oldText = spec.old ?? oldText;
    newText = spec.new ?? newText;
    allowMultiple = Boolean(spec.allow_multiple ?? allowMultiple);
    dryRun = Boolean(spec.dry_run ?? dryRun);
    expectSha256 = spec.expect_sha256 ?? expectSha256;
  }
  console.log(JSON.stringify(applySafePatch({ file, oldText, newText, allowMultiple, dryRun, expectSha256 })));
}

if (import.meta.url === pathToFileURL(process.argv[1] || "").href) {
  try {
    cli();
  } catch (err) {
    console.error(JSON.stringify({ status: "failed", error: err.message, code: err.code || "ERR" }));
    process.exitCode = 1;
  }
}
