#!/usr/bin/env node
// Sample S1 (L3 Project Script): Verified atomic file transfer (local or SSH remote)
// Preserves all safety gates: staging temp file, dual-end SHA256 equality check,
// idempotent skip on identical destination, refusal to clobber distinct destination
// unless --overwrite, and guaranteed temp cleanup on mismatch or interruption.

import { createHash, randomBytes } from "node:crypto";
import { execFileSync } from "node:child_process";
import {
  copyFileSync,
  createReadStream,
  existsSync,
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
  const script = `if [ ! -e ${q} ]; then echo MISSING; elif [ -d ${q} ]; then echo DIR; else SZ=$(wc -c < ${q} | tr -d ' '); if command -v shasum >/dev/null 2>&1; then H=$(shasum -a 256 ${q} | awk '{print $1}'); else H=$(sha256sum ${q} | awk '{print $1}'); fi; echo "OK $SZ $H"; fi`;
  const out = sshRun(host, script);
  if (out === "MISSING") return { exists: false };
  if (out === "DIR") throw new Error("target path is a directory: " + remotePath);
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

  // 1. Inspect & hash source.
  let srcSize = 0;
  let srcHash = "";
  if (srcEp.remote) {
    const info = remoteStatAndSha(srcEp.host, srcEp.path);
    if (!info.exists) throw new Error("source_not_found: " + src);
    srcSize = info.size;
    srcHash = info.sha256;
  } else {
    if (!existsSync(srcEp.path)) throw new Error("source_not_found: " + srcEp.path);
    const st = statSync(srcEp.path);
    if (!st.isFile()) throw new Error("source_not_regular_file: " + srcEp.path);
    srcSize = st.size;
    srcHash = await localSha256(srcEp.path);
  }

  const requiredHash = (expectSha256 || srcHash).toLowerCase();

  // 2. Check destination for idempotent match or clobber protection.
  if (dstEp.remote) {
    const dstInfo = remoteStatAndSha(dstEp.host, dstEp.path);
    if (dstInfo.exists) {
      if (dstInfo.sha256 === requiredHash && dstInfo.size === srcSize) {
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
    if (existsSync(dstEp.path)) {
      const st = statSync(dstEp.path);
      if (st.isDirectory()) throw new Error("target path is a directory: " + dstEp.path);
      const existingHash = await localSha256(dstEp.path);
      if (existingHash === requiredHash && st.size === srcSize) {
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

  // 3. Stage into isolated sibling temp file, verify SHA256, and atomically rename.
  const token = `${process.pid}.${randomBytes(6).toString("hex")}`;
  if (dstEp.remote) {
    const remoteDir = dstEp.path.includes("/") ? dstEp.path.slice(0, dstEp.path.lastIndexOf("/")) || "/" : ".";
    const remoteStage = `${remoteDir}/.verified-stage.${basename(dstEp.path)}.${token}`;
    sshRun(dstEp.host, `mkdir -p ${shQuote(remoteDir)}`);
    let cleaned = false;
    const cleanupRemote = () => {
      if (cleaned) return;
      cleaned = true;
      try {
        sshRun(dstEp.host, `rm -f ${shQuote(remoteStage)}`);
      } catch {}
    };
    try {
      const scpSrc = srcEp.remote ? `${srcEp.host}:${srcEp.path}` : srcEp.path;
      execFileSync(
        "scp",
        ["-q", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", scpSrc, `${dstEp.host}:${remoteStage}`],
        { stdio: ["ignore", "pipe", "pipe"] }
      );
      const stagedInfo = remoteStatAndSha(dstEp.host, remoteStage);
      if (!stagedInfo.exists || stagedInfo.sha256 !== requiredHash || stagedInfo.size !== srcSize) {
        cleanupRemote();
        const err = new Error(
          `checksum_mismatch: expected=${requiredHash} got=${stagedInfo.sha256 || "missing"}`
        );
        err.code = "ECHECKSUM";
        throw err;
      }
      sshRun(dstEp.host, `mv -f ${shQuote(remoteStage)} ${shQuote(dstEp.path)}`);
      cleaned = true;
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
      cleanupRemote();
      throw e;
    }
  } else {
    const localDir = dirname(dstEp.path);
    mkdirSync(localDir, { recursive: true });
    const localStage = join(localDir, `.verified-stage.${basename(dstEp.path)}.${token}`);
    let cleaned = false;
    const cleanupLocal = () => {
      if (cleaned) return;
      cleaned = true;
      try {
        rmSync(localStage, { force: true });
      } catch {}
    };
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
      if (stagedHash !== requiredHash || stagedStat.size !== srcSize) {
        cleanupLocal();
        const err = new Error(`checksum_mismatch: expected=${requiredHash} got=${stagedHash}`);
        err.code = "ECHECKSUM";
        throw err;
      }
      renameSync(localStage, dstEp.path);
      cleaned = true;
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
      cleanupLocal();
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
    console.error(JSON.stringify({ status: "failed", error: err.message, code: err.code || "ERR" }));
    process.exitCode = err.code === "EEXIST_DIFF" ? 2 : 1;
  });
}
