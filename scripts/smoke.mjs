import assert from "node:assert/strict";
import { spawn, execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import net from "node:net";

const bin = join(process.cwd(), "bin/magterm");
const freePort = () => new Promise((res, rej) => {
  const s = net.createServer();
  s.listen(0, "127.0.0.1", () => { const p = s.address().port; s.close(() => res(p)); });
  s.on("error", rej);
});
const waitHealth = async (url) => {
  for (let i = 0; i < 60; i++) {
    try { const r = await fetch(url + "/healthz"); if (r.ok) return; } catch {}
    await new Promise(r => setTimeout(r, 80));
  }
  throw new Error("timeout waiting for " + url);
};

const root = mkdtempSync(join(tmpdir(), "magterm-smoke-"));
const procs = [];
const spawnBg = (cmd, args, env = {}) => {
  const p = spawn(cmd, args, { env: { ...process.env, ...env }, stdio: "pipe" });
  procs.push(p);
  return p;
};

try {
  const ctrlHome = join(root, "ctrl"), wsDir = join(root, "ws");
  execFileSync("mkdir", ["-p", ctrlHome, wsDir]);
  const ctrlPort = await freePort(), relayPort = await freePort();
  const baseUrl = `http://127.0.0.1:${ctrlPort}`, relayUrl = `http://127.0.0.1:${relayPort}`;

  spawnBg(bin, ["serve", "--addr", `127.0.0.1:${ctrlPort}`], { MAGTERM_HOME: ctrlHome });
  spawnBg(bin, ["relay", "--addr", `127.0.0.1:${relayPort}`]);
  await Promise.all([waitHealth(baseUrl), waitHealth(relayUrl)]);

  const adminToken = readFileSync(join(ctrlHome, "admin.token"), "utf8").trim();
  const api = async (path, method = "GET", body) => {
    const r = await fetch(`${baseUrl}/api/v1${path}`, {
      method,
      headers: { Authorization: `Bearer ${adminToken}`, "Content-Type": "application/json" },
      body: body ? JSON.stringify(body) : undefined,
    });
    const data = await r.json();
    if (!r.ok) throw new Error(`${path} HTTP ${r.status}: ${JSON.stringify(data)}`);
    return data;
  };

  // 1. Local Workspace + Exec + Lossless Base64 + Persistent PTY Session
  await api("/workspaces", "POST", { name: "main", root: wsDir });
  const ex = await api("/tools/exec", "POST", { workspace: "main", command: "printf 'smoke-local-ok'" });
  assert.match(ex.text, /smoke-local-ok/);

  const binEx = await api("/tools/exec", "POST", { workspace: "main", argv: ["printf", "\\000\\377\\102"], encoding: "base64" });
  assert.match(binEx.text, /AP9C/);

  const sess = await api("/tools/session", "POST", { workspace: "main", action: "open", pty: true });
  const sid = sess.text.match(/session=([a-f0-9]+)/)[1];
  const sOut = await api("/tools/session", "POST", { action: "exec", id: sid, command: "echo SMOKE_PTY_OK", yield_ms: 800 });
  assert.match(sOut.text, /SMOKE_PTY_OK/);
  await api("/tools/session", "POST", { action: "close", id: sid });

  // 2. Cross-Network E2EE Relay + Zero-Binary Python & Node Endpoints
  await api("/relay-settings", "PUT", { address: relayUrl });
  for (const [name, key] of [["py-edge", "python_cmd"], ["node-edge", "node_cmd"]]) {
    const minted = await api("/relay/join", "POST", { name, label: name });
    spawnBg("/bin/sh", ["-c", minted[key]]);
    let online = false;
    for (let i = 0; i < 50; i++) {
      const nodes = await api("/nodes");
      if (nodes.find(n => n.name === name && n.online)) { online = true; break; }
      await new Promise(r => setTimeout(r, 80));
    }
    assert.equal(online, true, `${name} failed to come online over E2EE relay`);
    const remExec = await api("/tools/exec", "POST", { node: name, command: `printf '${name}-e2ee-ok'` });
    assert.match(remExec.text, new RegExp(`${name}-e2ee-ok`));
    const remID=remExec.text.match(/job=([a-f0-9]+)/)[1];
    const terminalJobs=await api("/tools/jobs","POST",{node:name,state:"succeeded",limit:1});
    assert.match(terminalJobs.text,new RegExp("id="+remID+" .*state=succeeded"));
    const runningJobs=await api("/tools/jobs","POST",{node:name,state:"running",limit:1});
    assert.doesNotMatch(runningJobs.text,/state=succeeded/);
    assert.match(runningJobs.text,/no matching jobs/);

    await api(`/nodes/${name}`, "DELETE");
  }

  console.log("✔ smoke verification passed (local PTY, lossless binary, E2EE relay + Python/Node zero-binary endpoints)");
} finally {
  for (const p of procs) { try { p.kill("SIGTERM"); } catch {} }
  try { rmSync(root, { recursive: true, force: true, maxRetries: 5, retryDelay: 60 }); } catch {}
}
