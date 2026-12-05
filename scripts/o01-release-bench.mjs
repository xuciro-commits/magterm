#!/usr/bin/env node
import { spawn, execFileSync } from "node:child_process";
import fs from "node:fs";
import net from "node:net";
import os from "node:os";
import path from "node:path";

const BIN = process.argv[2] || "/Applications/Magterm.app/Contents/MacOS/magterm";
if (!fs.existsSync(BIN)) {
  console.error(`Release binary not found: ${BIN}`);
  process.exit(1);
}

function freePort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.listen(0, "127.0.0.1", () => {
      const { port } = srv.address();
      srv.close(() => resolve(port));
    });
    srv.on("error", reject);
  });
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

function percentile(sorted, p) {
  if (!sorted.length) return 0;
  const idx = Math.min(sorted.length - 1, Math.max(0, Math.ceil((p / 100) * sorted.length) - 1));
  return Number(sorted[idx].toFixed(2));
}

function sampleProc(pid) {
  const out = execFileSync("ps", ["-o", "%cpu=,rss=", "-p", String(pid)], { encoding: "utf8" }).trim();
  const [cpuStr, rssStr] = out.split(/\s+/);
  let fds = -1;
  try {
    const lsofOut = execFileSync("lsof", ["-p", String(pid)], { encoding: "utf8" });
    fds = Math.max(0, lsofOut.trim().split("\n").length - 1);
  } catch {}
  return {
    cpu_pct: Number(cpuStr || 0),
    rss_mib: Number(((Number(rssStr || 0)) / 1024).toFixed(2)),
    fds,
  };
}

async function reqJSON(base, token, method, urlPath, body) {
  const t0 = performance.now();
  const res = await fetch(`${base}${urlPath}`, {
    method,
    headers: {
      Authorization: `Bearer ${token}`,
      "Content-Type": "application/json",
    },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const text = await res.text();
  const ms = performance.now() - t0;
  let data = null;
  try { data = JSON.parse(text); } catch { data = text; }
  return { ok: res.ok, status: res.status, ms, data };
}

async function runConcurrency(label, concurrency, totalReqs, fn) {
  const latencies = [];
  let okCount = 0;
  let failCount = 0;
  let next = 0;
  const t0 = performance.now();
  async function worker() {
    while (true) {
      const idx = next++;
      if (idx >= totalReqs) return;
      try {
        const r = await fn(idx);
        latencies.push(r.ms);
        if (r.ok) okCount++;
        else failCount++;
      } catch {
        failCount++;
      }
    }
  }
  await Promise.all(Array.from({ length: concurrency }, () => worker()));
  const totalMs = performance.now() - t0;
  latencies.sort((a, b) => a - b);
  return {
    label,
    concurrency,
    total: totalReqs,
    ok: okCount,
    failed: failCount,
    success_rate_pct: Number(((okCount / totalReqs) * 100).toFixed(2)),
    failure_rate_pct: Number(((failCount / totalReqs) * 100).toFixed(2)),
    wall_ms: Number(totalMs.toFixed(1)),
    p50_ms: percentile(latencies, 50),
    p95_ms: percentile(latencies, 95),
    p99_ms: percentile(latencies, 99),
    max_ms: latencies.length ? Number(latencies[latencies.length - 1].toFixed(2)) : 0,
  };
}

async function main() {
  const version = execFileSync(BIN, ["--version"], { encoding: "utf8" }).trim();
  const tmpHome = fs.mkdtempSync(path.join(os.tmpdir(), "magterm-o01-bench-"));
  const wsDir = path.join(tmpHome, "work");
  fs.mkdirSync(wsDir, { recursive: true });
  const port = await freePort();
  const mcpPort = await freePort();
  const base = `http://127.0.0.1:${port}`;
  const child = spawn(BIN, ["serve", "--addr", `127.0.0.1:${port}`, "--mcp-addr", `127.0.0.1:${mcpPort}`], {
    env: { ...process.env, MAGTERM_HOME: tmpHome },
    stdio: ["ignore", "pipe", "pipe"],
  });

  try {
    let ready = false;
    for (let i = 0; i < 60; i++) {
      try {
        const r = await fetch(`${base}/healthz`);
        if (r.ok) { ready = true; break; }
      } catch {}
      await sleep(100);
    }
    if (!ready) throw new Error("magterm serve failed to become healthy");

    const token = fs.readFileSync(path.join(tmpHome, "admin.token"), "utf8").trim();
    const wsRes = await reqJSON(base, token, "POST", "/api/v1/workspaces", { name: "bench", root: wsDir });
    if (!wsRes.ok) throw new Error(`add workspace failed: ${JSON.stringify(wsRes)}`);

    await sleep(2000);
    const idleSamples = [];
    for (let i = 0; i < 5; i++) {
      idleSamples.push(sampleProc(child.pid));
      await sleep(1000);
    }
    const idleAvgCPU = Number((idleSamples.reduce((a, b) => a + b.cpu_pct, 0) / idleSamples.length).toFixed(2));
    const idleMaxCPU = Math.max(...idleSamples.map((s) => s.cpu_pct));
    const idleMaxRSS = Math.max(...idleSamples.map((s) => s.rss_mib));
    const idleMaxFD = Math.max(...idleSamples.map((s) => s.fds));

    const c16Health = await runConcurrency("healthz_c16", 16, 160, () => reqJSON(base, token, "GET", "/healthz"));
    const c64Health = await runConcurrency("healthz_c64", 64, 320, () => reqJSON(base, token, "GET", "/healthz"));
    const c16Catalog = await runConcurrency("catalog_search_c16", 16, 160, () =>
      reqJSON(base, token, "POST", "/api/v1/tools/nodes", { action: "search", query: "issue.list" })
    );
    const c64Catalog = await runConcurrency("catalog_search_c64", 64, 320, () =>
      reqJSON(base, token, "POST", "/api/v1/tools/nodes", { action: "search", query: "issue.list" })
    );
    const c16Exec = await runConcurrency("exec_short_c16", 16, 64, (i) =>
      reqJSON(base, token, "POST", "/api/v1/tools/exec", { workspace: "bench", command: `printf 'ok-${i}'` })
    );

    const offlinePort = await freePort();
    const addOffline = await reqJSON(base, token, "POST", "/api/v1/nodes", {
      name: "offline-bench",
      label: "Offline Bench",
      mode: "direct",
      url: `http://127.0.0.1:${offlinePort}`,
      token: "invalid-token",
    });
    const offlineCall = await reqJSON(base, token, "POST", "/api/v1/tools/exec", {
      node: "offline-bench",
      workspace: "bench",
      command: "echo hi",
    });

    const postLoad = sampleProc(child.pid);
    const report = {
      binary: BIN,
      version,
      platform: `${os.platform()}/${os.arch()}`,
      cpus: os.cpus().length,
      timestamp: new Date().toISOString(),
      idle: {
        avg_cpu_pct: idleAvgCPU,
        max_cpu_pct: idleMaxCPU,
        max_rss_mib: idleMaxRSS,
        max_fds: idleMaxFD,
        gate_cpu_under_1pct: idleAvgCPU < 1.0,
      },
      concurrency: [c16Health, c64Health, c16Catalog, c64Catalog, c16Exec],
      offline_node: {
        registered: addOffline.ok,
        status: offlineCall.status,
        latency_ms: Number(offlineCall.ms.toFixed(2)),
        honest_error: !offlineCall.ok,
      },
      post_load: postLoad,
    };
    console.log(JSON.stringify(report, null, 2));
    if (!report.idle.gate_cpu_under_1pct) process.exitCode = 2;
  } finally {
    child.kill("SIGTERM");
    await sleep(300);
    try { child.kill("SIGKILL"); } catch {}
    fs.rmSync(tmpHome, { recursive: true, force: true });
  }
}

main().catch((err) => { console.error(err); process.exit(1); });
