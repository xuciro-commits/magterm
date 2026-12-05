#!/usr/bin/env node
// Sample S3 (L2/L3 Edit Friction Guard): Exact unique-match atomic file patcher
// Eliminates fragile sed -i and ad-hoc python3 heredoc mismatches on shell-only hosts.

import { createHash, randomBytes } from "node:crypto";
import {
  chmodSync,
  existsSync,
  readFileSync,
  renameSync,
  rmSync,
  statSync,
  writeFileSync,
} from "node:fs";
import { basename, dirname, join, resolve } from "node:path";
import { pathToFileURL } from "node:url";

function sha256(buf) {
  return createHash("sha256").update(buf).digest("hex");
}

export function applySafePatch({
  file,
  oldText,
  newText,
  allowMultiple = false,
  dryRun = false,
}) {
  if (!file) throw new Error("file is required");
  if (typeof oldText !== "string" || oldText.length === 0) {
    throw new Error("oldText must be a non-empty string");
  }
  if (typeof newText !== "string") {
    throw new Error("newText must be a string");
  }
  const abs = resolve(file);
  if (!existsSync(abs)) {
    const err = new Error("target_not_found: " + abs);
    err.code = "ENOENT";
    throw err;
  }
  const st = statSync(abs);
  const rawBefore = readFileSync(abs);
  const textBefore = rawBefore.toString("utf8");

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
  const hashBefore = sha256(rawBefore);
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
    chmodSync(tmp, st.mode);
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
  for (let i = 0; i < args.length; i++) {
    const a = args[i];
    if (a === "--file" && i + 1 < args.length) file = args[++i];
    else if (a === "--old" && i + 1 < args.length) oldText = args[++i];
    else if (a === "--new" && i + 1 < args.length) newText = args[++i];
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
  }
  console.log(JSON.stringify(applySafePatch({ file, oldText, newText, allowMultiple, dryRun })));
}

if (import.meta.url === pathToFileURL(process.argv[1] || "").href) {
  try {
    cli();
  } catch (err) {
    console.error(JSON.stringify({ status: "failed", error: err.message, code: err.code || "ERR" }));
    process.exitCode = 1;
  }
}
