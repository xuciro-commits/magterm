#!/usr/bin/env node
// Sample S1 (L3 Project Script): Verified atomic file transfer (local or SSH remote)
// Safety invariants:
// 1. If --expect-sha256 is supplied, verify src_sha256 === expectSha256 FIRST before touching destination.
// 2. Stage into isolated sibling temp file, verify staged SHA256 === src_sha256.
// 3. Non-overwrite placement uses atomic POSIX hard-link no-clobber (link / linkSync) to prevent TOCTOU clobber.
// 4. Never silently swallow remote/local cleanup failures; attempt SIGINT/SIGTERM cleanup for active staging file; SIGKILL/host loss cannot guarantee cleanup.

import { createHash, randomBytes } from "node:crypto";
import { execFileSync } from "node:child_process";
import {
  copyFileSync,
  createReadStream,
  existsSync,
  linkSync,
  lstatSync,
  mkdirSync,
  renameSync,
  rmSync,
  statSync,
} from "node:fs";
import { basename, dirname, join, resolve } from "node:path";
import { pathToFileURL } from "node:url";

function parseEndpoint(spec) {
  const s = String(spec || "").trim();
  const colon = s.indexOf(":");
  if (colon > 0 && !s.slice(0, colon).includes("/") && !s.startsWith("file:")) {
    return { remote: true, host: s.slice(0, colon), path: s.slice(colon + 1) };
  }
  return { remote: false, host: "", path: resolve(s) };
}

async function localSha256(filePath) {
  return new Promise((res, rej) => {
    const h = createHash("sha256");
    const st = createReadStream(filePath);
    st.on("data", (chunk) => h.update(chunk));
    st.on("error", rej);
    st.on("end", () => res(h.digest("hex")));
  });
}

function shQuote(s) {
  return "'" + String(s).replace(/'/g, "'\\''") + "'";
}

function sshRun(host, remoteScript) {
  return execFileSync(
    "ssh",
    ["-o", "BatchMode=yes", "-o", "ConnectTimeout=8", host, remoteScript],
    { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] }
  ).trim();
}

function remoteStatAndSha(host, remotePath) {
  const q = shQuote(remotePath);
  const script = `if [ ! -e ${q} ] && [ ! -L ${q} ]; then echo MISSING; elif [ -L ${q} ]; then echo SYMLINK; elif [ ! -f ${q} ]; then echo NONREGULAR; else SZ=$(wc -c < ${q} | tr -d ' '); if command -v shasum >/dev/null 2>&1; then H=$(shasum -a 256 ${q} | awk '{print $1}'); else H=$(sha256sum ${q} | awk '{print $1}'); fi; echo "OK $SZ $H"; fi`;
  const out = sshRun(host, script);
  if (out === "MISSING") return { exists: false };
  if (out === "SYMLINK") {
    const err = new Error("symlink_target_refused: " + remotePath);
    err.code = "ESYMLINK";
    throw err;
  }
  if (out === "NONREGULAR") throw new Error("target path is not a regular file: " + remotePath);
  const parts = out.split(/\s+/);
  if (parts[0] !== "OK" || !parts[2]) throw new Error("unexpected remote stat output: " + out);
  return { exists: true, size: Number(parts[1]), sha256: parts[2].toLowerCase() };
}

export async function verifiedTransfer({
  src,
  dst,
  overwrite = false,
  expectSha256 = "",
}) {
  const t0 = Date.now();
  if (!src || !dst) throw new Error("both --src and --dst are required");
  const srcEp = parseEndpoint(src);
  const dstEp = parseEndpoint(dst);
  const expectedNorm = String(expectSha256 || "").trim().toLowerCase();
  if (expectedNorm && !/^[0-9a-f]{64}$/.test(expectedNorm)) {
    const err = new Error("invalid_expect_sha256: must be 64 lowercase hex chars");
    err.code = "EINVAL";
    throw err;
  }

  // 1. Inspect & hash source FIRST. Never bypass source verification with expectSha256.
  let srcSize = 0;
  let srcHash = "";
  if (srcEp.remote) {
    const info = remoteStatAndSha(srcEp.host, srcEp.path);
    if (!info.exists) throw new Error("source_not_found: " + src);
    srcSize = info.size;
    srcHash = info.sha256;
  } else {
    if (!existsSync(srcEp.path)) throw new Error("source_not_found: " + srcEp.path);
    const lst = lstatSync(srcEp.path);
    if (lst.isSymbolicLink()) {
      const err = new Error("source_symlink_refused: " + srcEp.path);
      err.code = "ESYMLINK";
      throw err;
    }
    const st = statSync(srcEp.path);
    if (!st.isFile()) throw new Error("source_not_regular_file: " + srcEp.path);
    srcSize = st.size;
    srcHash = await localSha256(srcEp.path);
  }

  if (expectedNorm && srcHash !== expectedNorm) {
    const err = new Error(`source_checksum_mismatch: expected=${expectedNorm} got=${srcHash}`);
    err.code = "ECHECKSUM";
    throw err;
  }

  // 2. Check destination for idempotent match or clobber protection.
  if (dstEp.remote) {
    const dstInfo = remoteStatAndSha(dstEp.host, dstEp.path);
    if (dstInfo.exists) {
      if (dstInfo.sha256 === srcHash && dstInfo.size === srcSize) {
        return {
          status: "already_identical",
          transferred: false,
          size_bytes: srcSize,
          src_sha256: srcHash,
          dst_sha256: dstInfo.sha256,
          temp_cleaned: true,
          elapsed_ms: Date.now() - t0,
        };
      }
      if (!overwrite) {
        const err = new Error("destination_exists_different_content");
        err.code = "EEXIST_DIFF";
        throw err;
      }
    }
  } else {
    let dstStat;
    try { dstStat = lstatSync(dstEp.path); } catch (e) { if (e.code !== "ENOENT") throw e; }
    if (dstStat) {
      const lst = dstStat;
      if (lst.isSymbolicLink()) {
        const err = new Error("destination_symlink_refused: " + dstEp.path);
        err.code = "ESYMLINK";
        throw err;
      }
      if (!lst.isFile()) throw new Error("target path is not a regular file: " + dstEp.path);
      const existingHash = await localSha256(dstEp.path);
      if (existingHash === srcHash && lst.size === srcSize) {
        return {
          status: "already_identical",
          transferred: false,
          size_bytes: srcSize,
          src_sha256: srcHash,
          dst_sha256: existingHash,
          temp_cleaned: true,
          elapsed_ms: Date.now() - t0,
        };
      }
      if (!overwrite) {
        const err = new Error("destination_exists_different_content");
        err.code = "EEXIST_DIFF";
        throw err;
      }
    }
  }

  // 3. Stage into isolated sibling temp file, verify SHA256, and place atomically (no-clobber unless --overwrite).
  const token = `${process.pid}.${randomBytes(6).toString("hex")}`;
  let activeCleanup = null;
  const onSignal = (sig) => {
    if (activeCleanup) activeCleanup();
    process.exit(sig === "SIGINT" ? 130 : 143);
  };
  process.once("SIGINT", onSignal);
  process.once("SIGTERM", onSignal);

  const detachSignals = () => {
    process.removeListener("SIGINT", onSignal);
    process.removeListener("SIGTERM", onSignal);
    activeCleanup = null;
  };

  if (dstEp.remote) {
    const remoteDir = dstEp.path.includes("/") ? dstEp.path.slice(0, dstEp.path.lastIndexOf("/")) || "/" : ".";
    const remoteStage = `${remoteDir}/.verified-stage.${basename(dstEp.path)}.${token}`;
    // link(1) calls link(2) for the exact destination, unlike ln which
    // silently appends the basename when a directory appears at dst.
    // Explicit remote overwrite needs rename semantics without mv's directory
    // interpretation; fail closed if the remote host lacks python3.
    sshRun(dstEp.host, overwrite ? "command -v python3 >/dev/null" : "command -v link >/dev/null");
    sshRun(dstEp.host, `mkdir -p ${shQuote(remoteDir)}`);
    let cleaned = false;
    const cleanupRemote = () => {
      if (cleaned) return { ok: true };
      cleaned = true;
      try {
        sshRun(dstEp.host, `rm -f ${shQuote(remoteStage)}`);
        return { ok: true };
      } catch (ce) {
        return { ok: false, error: ce.message };
      }
    };
    activeCleanup = cleanupRemote;
    try {
      const scpSrc = srcEp.remote ? `${srcEp.host}:${srcEp.path}` : srcEp.path;
      execFileSync(
        "scp",
        ["-q", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", scpSrc, `${dstEp.host}:${remoteStage}`],
        { stdio: ["ignore", "pipe", "pipe"] }
      );
      const stagedInfo = remoteStatAndSha(dstEp.host, remoteStage);
      if (!stagedInfo.exists || stagedInfo.sha256 !== srcHash || stagedInfo.size !== srcSize) {
        const cl = cleanupRemote();
        const err = new Error(
          `checksum_mismatch: expected=${srcHash} got=${stagedInfo.sha256 || "missing"}`
        );
        err.code = "ECHECKSUM";
        err.temp_cleaned = cl.ok;
        if (!cl.ok) err.cleanup_error = cl.error;
        throw err;
      }
      if (overwrite) {
        sshRun(dstEp.host, `python3 -c ${shQuote("import os,sys; os.replace(sys.argv[1],sys.argv[2])")} ${shQuote(remoteStage)} ${shQuote(dstEp.path)}`);
        cleaned = true;
      } else {
        // Atomic POSIX no-clobber link prevents TOCTOU overwrite if dst appeared concurrently.
        try {
          sshRun(dstEp.host, `link ${shQuote(remoteStage)} ${shQuote(dstEp.path)} && rm -f ${shQuote(remoteStage)}`);
          cleaned = true;
        } catch (le) {
          const cl = cleanupRemote();
          const err = new Error("destination_appeared_concurrently: " + le.message);
          err.code = "EEXIST_RACE";
          err.temp_cleaned = cl.ok;
          if (!cl.ok) err.cleanup_error = cl.error;
          throw err;
        }
      }
      detachSignals();
      return {
        status: "transferred",
        transferred: true,
        size_bytes: srcSize,
        src_sha256: srcHash,
        dst_sha256: stagedInfo.sha256,
        temp_cleaned: true,
        elapsed_ms: Date.now() - t0,
      };
    } catch (e) {
      const cl = cleanupRemote();
      if (e.temp_cleaned === undefined) e.temp_cleaned = cl.ok;
      if (!cl.ok && !e.cleanup_error) e.cleanup_error = cl.error;
      detachSignals();
      throw e;
    }
  } else {
    const localDir = dirname(dstEp.path);
    mkdirSync(localDir, { recursive: true });
    const localStage = join(localDir, `.verified-stage.${basename(dstEp.path)}.${token}`);
    let cleaned = false;
    const cleanupLocal = () => {
      if (cleaned) return { ok: true };
      cleaned = true;
      try {
        rmSync(localStage, { force: true });
        return { ok: true };
      } catch (ce) {
        return { ok: false, error: ce.message };
      }
    };
    activeCleanup = cleanupLocal;
    try {
      if (srcEp.remote) {
        execFileSync(
          "scp",
          ["-q", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", `${srcEp.host}:${srcEp.path}`, localStage],
          { stdio: ["ignore", "pipe", "pipe"] }
        );
      } else {
        copyFileSync(srcEp.path, localStage);
      }
      const stagedStat = statSync(localStage);
      const stagedHash = await localSha256(localStage);
      if (stagedHash !== srcHash || stagedStat.size !== srcSize) {
        const cl = cleanupLocal();
        const err = new Error(`checksum_mismatch: expected=${srcHash} got=${stagedHash}`);
        err.code = "ECHECKSUM";
        err.temp_cleaned = cl.ok;
        if (!cl.ok) err.cleanup_error = cl.error;
        throw err;
      }
      if (overwrite) {
        renameSync(localStage, dstEp.path);
        cleaned = true;
      } else {
        // Atomic no-clobber hard-link prevents TOCTOU overwrite if dst appeared concurrently.
        try {
          linkSync(localStage, dstEp.path);
          rmSync(localStage, { force: true });
          cleaned = true;
        } catch (le) {
          const cl = cleanupLocal();
          const err = new Error("destination_appeared_concurrently");
          err.code = le.code === "EEXIST" ? "EEXIST_RACE" : le.code || "ERR";
          err.temp_cleaned = cl.ok;
          if (!cl.ok) err.cleanup_error = cl.error;
          throw err;
        }
      }
      detachSignals();
      return {
        status: "transferred",
        transferred: true,
        size_bytes: srcSize,
        src_sha256: srcHash,
        dst_sha256: stagedHash,
        temp_cleaned: true,
        elapsed_ms: Date.now() - t0,
      };
    } catch (e) {
      const cl = cleanupLocal();
      if (e.temp_cleaned === undefined) e.temp_cleaned = cl.ok;
      if (!cl.ok && !e.cleanup_error) e.cleanup_error = cl.error;
      detachSignals();
      throw e;
    }
  }
}

async function cli() {
  const args = process.argv.slice(2);
  let src = "";
  let dst = "";
  let overwrite = false;
  let expectSha256 = "";
  for (let i = 0; i < args.length; i++) {
    const a = args[i];
    if (a === "--src" && i + 1 < args.length) src = args[++i];
    else if (a === "--dst" && i + 1 < args.length) dst = args[++i];
    else if (a === "--overwrite") overwrite = true;
    else if (a === "--expect-sha256" && i + 1 < args.length) expectSha256 = args[++i];
    else if (!src && !a.startsWith("-")) src = a;
    else if (!dst && !a.startsWith("-")) dst = a;
    else throw new Error("unknown or incomplete argument: " + a);
  }
  const res = await verifiedTransfer({ src, dst, overwrite, expectSha256 });
  console.log(JSON.stringify(res));
}

if (import.meta.url === pathToFileURL(process.argv[1] || "").href) {
  cli().catch((err) => {
    console.error(
      JSON.stringify({
        status: "failed",
        error: err.message,
        code: err.code || "ERR",
        temp_cleaned: err.temp_cleaned,
        cleanup_error: err.cleanup_error,
      })
    );
    process.exitCode = err.code === "EEXIST_DIFF" || err.code === "EEXIST_RACE" ? 2 : 1;
  });
}
