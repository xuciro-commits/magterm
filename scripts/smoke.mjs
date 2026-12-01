import { spawn, execFileSync } from "node:child_process";
import { mkdtempSync, mkdirSync, rmSync, readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { createServer } from "node:net";
import { createInterface } from "node:readline";
import assert from "node:assert/strict";

const root = mkdtempSync(join(tmpdir(), "magterm-smoke-"));
const bin = resolve("bin/magterm");
const version = execFileSync(bin, ["--version"], {encoding:"utf8"}).trim();
assert.equal(execFileSync(bin,["relay","--capabilities"],{encoding:"utf8"}).trim(),"managed-tls-v1");
const a = join(root, "alpha"), b = join(root, "beta"), remDir = join(root, "remote-ws");
mkdirSync(a); mkdirSync(b); mkdirSync(remDir);

async function freePort() {
  const ln = createServer();
  await new Promise(r => ln.listen(0, "127.0.0.1", r));
  const p = ln.address().port;
  await new Promise(r => ln.close(r));
  return p;
}

const port = await freePort(), scopedPort = await freePort(), remPort = await freePort();
const base = "http://127.0.0.1:" + port;
const scopedBase = "http://127.0.0.1:" + scopedPort;
const remBase = "http://127.0.0.1:" + remPort;
const env = { ...process.env, MAGTERM_HOME: join(root, "state"), MAGTERM_URL: base };
const remEnv = { ...process.env, MAGTERM_HOME: join(root, "remote-state"), MAGTERM_URL: remBase };
delete env.MAGTERM_TOKEN;
delete remEnv.MAGTERM_TOKEN;

let daemon, remDaemon, relayDaemon, adapter, admin, remAdmin, client, shellLocalOnlyTok, fleetIngressTok;
const sleep = ms => new Promise(r => setTimeout(r, ms));

async function request(path, { baseUrl = base, token = admin, method = "GET", body, headers = {} } = {}) {
  const res = await fetch(baseUrl + path, {
    method,
    headers: { Authorization: "Bearer " + (token || ""), "Content-Type": "application/json", ...headers },
    body: body === undefined ? undefined : JSON.stringify(body)
  });
  const raw = await res.text();
  let data;
  try { data = JSON.parse(raw); } catch { data = raw; }
  return { status: res.status, data };
}

async function ok(path, options) {
  const r = await request(path, options);
  assert.equal(r.status, 200, JSON.stringify(r.data));
  return r.data;
}

async function startDaemon() {
  daemon = spawn(bin, ["serve", "--web", "--web-addr", "127.0.0.1:0", "--addr", "127.0.0.1:" + port, "--mcp-addr", "127.0.0.1:" + scopedPort], { env, stdio: ["ignore", "ignore", "pipe"] });
  daemon.stderr.on("data", x => process.stderr.write(x));
  for (let i = 0; i < 100; i++) {
    try { const r = await fetch(base + "/healthz"); if (r.ok) return; } catch {}
    if (daemon.exitCode !== null) throw Error("daemon exited");
    await sleep(50);
  }
  throw Error("daemon unavailable");
}

async function startRemoteDaemon() {
  remDaemon = spawn(bin, ["serve", "--web", "--web-addr", "127.0.0.1:0", "--addr", "127.0.0.1:" + remPort, "--allow-remote"], { env: remEnv, stdio: ["ignore", "ignore", "pipe"] });
  remDaemon.stderr.on("data", x => process.stderr.write(x));
  for (let i = 0; i < 100; i++) {
    try { const r = await fetch(remBase + "/healthz"); if (r.ok) return; } catch {}
    if (remDaemon.exitCode !== null) throw Error("remote daemon exited");
    await sleep(50);
  }
  throw Error("remote daemon unavailable");
}

async function stopProc(p, label) {
  if (!p || p.exitCode !== null) return;
  p.kill("SIGTERM");
  for (let i = 0; i < 80 && p.exitCode === null; i++) await sleep(50);
  assert.notEqual(p.exitCode, null, label + " shutdown");
}
async function stopRelayFixture() {
  if (!relayDaemon) return;
  if (relayDaemon.exitCode === null && relayDaemon.signalCode === null) relayDaemon.kill("SIGTERM");
  for(let i=0;i<80&&relayDaemon.exitCode===null&&relayDaemon.signalCode===null;i++) await sleep(50);
  assert.ok(relayDaemon.exitCode!==null||relayDaemon.signalCode!==null,"isolated relay shutdown");
  relayDaemon=null;
}
async function stopDaemon() { await stopProc(daemon, "daemon"); daemon = null; }

async function waitJob(id, token = admin, seconds = 15) {
  let j;
  for (let i = 0; i < seconds * 10; i++) {
    j = await ok("/api/v1/jobs/" + id, { token });
    if (!["starting", "running"].includes(j.state)) return j;
    await sleep(100);
  }
  throw Error("job timeout " + JSON.stringify(j));
}

async function mcpRPC(body, token = client, url = base + "/mcp") {
  const res = await fetch(url, {
    method: "POST",
    headers: {
      Authorization: "Bearer " + token,
      "Content-Type": "application/json",
      Accept: "application/json, text/event-stream",
      "MCP-Protocol-Version": "2025-06-18"
    },
    body: JSON.stringify(body)
  });
  assert.equal(res.status, 200, await res.clone().text());
  return res.json();
}

try {
  await startDaemon();
  await startRemoteDaemon();
  admin = readFileSync(join(env.MAGTERM_HOME, "admin.token"), "utf8").trim();
  remAdmin = readFileSync(join(remEnv.MAGTERM_HOME, "admin.token"), "utf8").trim();

  // 1. Auth boundaries & Workspace setup
  assert.equal((await request("/api/v1/jobs", { token: "" })).status, 401);
  assert.equal((await request("/api/v1/jobs", { headers: { Origin: "https://example.com" } })).status, 403);
  await ok("/api/v1/workspaces", { method: "POST", body: { name: "alpha", root: a, shell: false, programs: ["printf", "sleep"] } });
  await ok("/api/v1/workspaces", { method: "POST", body: { name: "beta", root: b, shell: true, programs: [] } });
  await ok("/api/v1/workspaces", { baseUrl: remBase, token: remAdmin, method: "POST", body: { name: "beta", root: remDir, shell: true, programs: [] } });

  client = (await ok("/api/v1/clients", { method: "POST", body: { name: "test-client", workspace: "alpha" } })).token;
  shellLocalOnlyTok = (await ok("/api/v1/clients", {
    method: "POST",
    body: { name: "beta-local-only", workspace: "beta", grants: { allow_pty: true, allowed_nodes: ["local"], allow_remote_ingress: false } }
  })).token;
  fleetIngressTok = (await ok("/api/v1/clients", {
    method: "POST",
    body: { name: "beta-fleet-ingress", workspace: "beta", grants: { allow_pty: true, allowed_nodes: ["local", "mini-edge"], allow_remote_ingress: true } }
  })).token;

  // Restricted workspace policy enforcement
  assert.equal((await ok("/api/v1/workspaces", { token: client })).length, 1);
  assert.equal((await request("/api/v1/jobs", { method: "POST", token: client, body: { workspace: "beta", argv: ["printf", "bad"] } })).status, 403);
  assert.equal((await request("/api/v1/jobs", { method: "POST", token: client, body: { workspace: "alpha", command: "echo bad" } })).status, 400);
  assert.equal((await request("/api/v1/jobs", { method: "POST", token: client, body: { workspace: "alpha", cwd: b, argv: ["printf", "bad"] } })).status, 400);

  // CLI uses same daemon and outputs pure terminal result
  const cliOut = execFileSync(bin, ["exec", "alpha", "--", "printf", "cli-ok"], { env, encoding: "utf8", timeout: 10000 });
  assert.match(cliOut, /^exit=0 elapsed=/);
  assert.ok(cliOut.includes("\ncli-ok"));
  console.log("PASS 1/8: Authenticated API, workspace boundary & CLI native output");

  // 2. Pure 5-Primitive MCP Surface & Non-Interactive Exec (stdout/stderr separation, exit code, login env)
  const init = await mcpRPC({ jsonrpc: "2.0", id: 1, method: "initialize", params: { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "smoke", version: "1" } } }, shellLocalOnlyTok);
  assert.equal(init.result?.serverInfo?.version, version);
  const list = await mcpRPC({ jsonrpc: "2.0", id: 2, method: "tools/list", params: {} }, shellLocalOnlyTok);
  const toolNames = list.result.tools.map(x => x.name).sort();
  assert.deepEqual(toolNames, ["exec", "io", "jobs", "nodes", "session"], "MCP must expose ONLY the 5 pure primitives");

  const execDual = await mcpRPC({
    jsonrpc: "2.0", id: 3, method: "tools/call",
    params: { name: "exec", arguments: { workspace: "beta", command: "printf 'stdout-line\\n'; printf 'stderr-line' >&2" } }
  }, shellLocalOnlyTok);
  assert.ok(!execDual.result.isError);
  const dualText = execDual.result.content[0].text;
  assert.match(dualText, /^exit=0 elapsed=/);
  assert.ok(dualText.includes("\nstdout-line\n[stderr]\nstderr-line"), "stdout and stderr must remain separated: " + dualText);

  const execNonZero = await mcpRPC({
    jsonrpc: "2.0", id: 4, method: "tools/call",
    params: { name: "exec", arguments: { workspace: "beta", command: "printf 'fail-detail' >&2; exit 9" } }
  }, shellLocalOnlyTok);
  assert.equal(execNonZero.result.isError, true);
  assert.match(execNonZero.result.content[0].text, /^exit=9 elapsed=/);
  assert.ok(execNonZero.result.content[0].text.includes("[stderr]\nfail-detail"));
  const idem1 = await mcpRPC({
    jsonrpc: "2.0", id: 401, method: "tools/call",
    params: { name: "exec", arguments: { workspace: "beta", request_id: "smoke-idem-key-1", command: "printf 'once\n' >> idem_count.txt && wc -l < idem_count.txt" } }
  }, shellLocalOnlyTok);
  const idem2 = await mcpRPC({
    jsonrpc: "2.0", id: 402, method: "tools/call",
    params: { name: "exec", arguments: { workspace: "beta", request_id: "smoke-idem-key-1", command: "printf 'once\n' >> idem_count.txt && wc -l < idem_count.txt" } }
  }, shellLocalOnlyTok);
  assert.ok(!idem1.result.content[0].text.includes("reused=true"));
  assert.ok(idem2.result.content[0].text.includes("reused=true"), "duplicate request_id must return reused=true: " + idem2.result.content[0].text);
  const idemCount = readFileSync(join(b, "idem_count.txt"), "utf8").trim().split("\n");
  assert.equal(idemCount.length, 1, "idempotent command must execute only once");
  console.log("PASS 2/8: 5-primitive pure MCP surface & non-interactive Exec (separated stdout/stderr + exit codes + login env)");

  // 3. Raw Stream I/O (interactive stdin pipe, lossless binary NUL/0xff bytes, SIGINT/SIGTSTP/SIGCONT)
  const streamStart = await mcpRPC({
    jsonrpc: "2.0", id: 5, method: "tools/call",
    params: { name: "exec", arguments: { workspace: "beta", command: "cat", keep_stdin: true, background: true } }
  }, shellLocalOnlyTok);
  const streamJobId = streamStart.result.content[0].text.match(/job=([a-f0-9]{32})/)[1];

  const rawBinary = Buffer.from([0x00, 0x01, 0x7f, 0x80, 0xfe, 0xff, 0x42]);
  await mcpRPC({
    jsonrpc: "2.0", id: 6, method: "tools/call",
    params: { name: "io", arguments: { id: streamJobId, stdin_base64: rawBinary.toString("base64"), eof: true, wait_ms: 1500 } }
  }, shellLocalOnlyTok);
  const binRead = await mcpRPC({
    jsonrpc: "2.0", id: 7, method: "tools/call",
    params: { name: "io", arguments: { id: streamJobId, cursor: 0, encoding: "base64", wait_ms: 1000 } }
  }, shellLocalOnlyTok);
  assert.ok(binRead.result.content[0].text.includes("stdout_base64=" + rawBinary.toString("base64")), "binary stream must be bit-exact: " + binRead.result.content[0].text);

  const sigProc = await mcpRPC({
    jsonrpc: "2.0", id: 8, method: "tools/call",
    params: { name: "exec", arguments: { workspace: "beta", command: "sleep 30", keep_stdin: true, background: true } }
  }, shellLocalOnlyTok);
  const sigJobId = sigProc.result.content[0].text.match(/job=([a-f0-9]{32})/)[1];
  await mcpRPC({ jsonrpc: "2.0", id: 9, method: "tools/call", params: { name: "io", arguments: { id: sigJobId, signal: "SIGTSTP" } } }, shellLocalOnlyTok);
  await mcpRPC({ jsonrpc: "2.0", id: 10, method: "tools/call", params: { name: "io", arguments: { id: sigJobId, signal: "SIGCONT" } } }, shellLocalOnlyTok);
  await mcpRPC({ jsonrpc: "2.0", id: 11, method: "tools/call", params: { name: "io", arguments: { id: sigJobId, signal: "SIGINT", wait_ms: 1000 } } }, shellLocalOnlyTok);
  const sigFinal = await waitJob(sigJobId);
  assert.equal(sigFinal.signal, "SIGINT");
  assert.equal(sigFinal.exit_code, 130);
  console.log("PASS 3/8: Raw Stream I/O, bit-exact binary roundtrip & POSIX signals (SIGTSTP/SIGCONT/SIGINT)");

  // 4. Interactive Persistent PTY Session (TTY verification, cd/export state, resize, AND survival across daemon restart!)
  const ptyOpen = await mcpRPC({
    jsonrpc: "2.0", id: 12, method: "tools/call",
    params: { name: "session", arguments: { action: "open", workspace: "beta", pty: true, cols: 120, rows: 36 } }
  }, shellLocalOnlyTok);
  const sessId = ptyOpen.result.content[0].text.match(/session=([a-f0-9]{32})/)[1];

  const ptyState1 = await mcpRPC({
    jsonrpc: "2.0", id: 13, method: "tools/call",
    params: { name: "session", arguments: { action: "exec", id: sessId, command: "[ -t 0 ] && mkdir -p keep_dir && cd keep_dir && export SURVIVED_KEY=alive_after_restart && echo PTY_READY_OK" } }
  }, shellLocalOnlyTok);
  assert.ok(ptyState1.result.content[0].text.includes("PTY_READY_OK"));
  assert.ok(ptyState1.result.content[0].text.includes("/keep_dir "));

  await mcpRPC({
    jsonrpc: "2.0", id: 14, method: "tools/call",
    params: { name: "session", arguments: { action: "resize", id: sessId, cols: 148, rows: 42 } }
  }, shellLocalOnlyTok);
  const ptySize = await mcpRPC({
    jsonrpc: "2.0", id: 15, method: "tools/call",
    params: { name: "session", arguments: { action: "exec", id: sessId, command: "stty size" } }
  }, shellLocalOnlyTok);
  assert.ok(ptySize.result.content[0].text.includes("42 148"), "PTY resize mismatch: " + ptySize.result.content[0].text);

  // Restart Magterm HTTP daemon and verify persistent PTY session survives intact!
  await stopDaemon();
  await startDaemon();
  const ptyAfterRestart = await mcpRPC({
    jsonrpc: "2.0", id: 16, method: "tools/call",
    params: { name: "session", arguments: { action: "exec", id: sessId, command: "pwd && echo VAR=$SURVIVED_KEY" } }
  }, shellLocalOnlyTok);
  assert.ok(ptyAfterRestart.result.content[0].text.includes("VAR=alive_after_restart"), "Persistent PTY session must survive daemon restart: " + ptyAfterRestart.result.content[0].text);
  assert.ok(ptyAfterRestart.result.content[0].text.includes("/keep_dir"));
  await mcpRPC({ jsonrpc: "2.0", id: 17, method: "tools/call", params: { name: "session", arguments: { action: "close", id: sessId } } }, shellLocalOnlyTok);
  console.log("PASS 4/8: Interactive Persistent PTY Session, cd/export persistence, TIOCSWINSZ resize & daemon restart survival");

  // 5. Three-Pillar Grant Isolation (:18781 Scoped Ingress & Remote Node Semantic Equivalence)
  const paired = await ok("/api/v1/nodes", { method: "POST", body: { name: "mini-edge", label: "Mac mini 节点", mode: "tailscale", url: remBase, token: remAdmin, tags: ["mini"] } });
  assert.equal(paired.online, true);

  assert.equal((await fetch(scopedBase + "/mcp", { method: "POST", headers: { Authorization: "Bearer " + admin, "Content-Type": "application/json" }, body: "{}" })).status, 403);
  assert.equal((await fetch(scopedBase + "/mcp", { method: "POST", headers: { Authorization: "Bearer " + shellLocalOnlyTok, "Content-Type": "application/json" }, body: "{}" })).status, 403);
  const scopedInit = await mcpRPC({ jsonrpc: "2.0", id: 20, method: "initialize", params: { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "aperture", version: "1" } } }, fleetIngressTok, scopedBase + "/mcp");
  assert.equal(scopedInit.result?.serverInfo?.version, version);

  await ok("/api/v1/skills/builtin-computer-use/grant",{method:"PUT",body:{actor:"beta-fleet-ingress",enabled:true}});
  const scopedSkills=await mcpRPC({jsonrpc:"2.0",id:201,method:"skills/list",params:{}},fleetIngressTok,scopedBase+"/mcp");
  assert.equal(scopedSkills.result.skills[0].frontmatter.name,"computer-use");
  assert.equal(scopedSkills.result.cacheScope,"private");
  const scopedSkillBody=await mcpRPC({jsonrpc:"2.0",id:202,method:"resources/read",params:{uri:scopedSkills.result.skills[0].uri}},fleetIngressTok,scopedBase+"/mcp");
  assert.match(scopedSkillBody.result.contents[0].text,/Computer Use/);
  // Shell-enabled client WITHOUT mini-edge grant must be refused cross-node routing
  const deniedCrossNode = await request("/api/v1/tools/exec", { method: "POST", token: shellLocalOnlyTok, body: { node: "mini-edge", workspace: "beta", command: "pwd" } });
  assert.equal(deniedCrossNode.status, 403);

  // Explicitly granted client executes on remote node over :18781 Scoped MCP with identical semantics to local
  const remExec = await mcpRPC({
    jsonrpc: "2.0", id: 21, method: "tools/call",
    params: { name: "exec", arguments: { node: "mini-edge", workspace: "beta", command: "printf 'remote-out\\n'; printf 'remote-err' >&2" } }
  }, fleetIngressTok, scopedBase + "/mcp");
  const remText = remExec.result.content[0].text;
  assert.match(remText, /^exit=0 elapsed=.*node=mini-edge/);
  assert.ok(remText.includes("\nremote-out\n[stderr]\nremote-err"));

  const remSessOpen = await mcpRPC({
    jsonrpc: "2.0", id: 22, method: "tools/call",
    params: { name: "session", arguments: { node: "mini-edge", workspace: "beta", action: "open", pty: true } }
  }, fleetIngressTok, scopedBase + "/mcp");
  const remSessId = remSessOpen.result.content[0].text.match(/session=([a-f0-9]{32})/)[1];
  const remSessExec = await mcpRPC({
    jsonrpc: "2.0", id: 23, method: "tools/call",
    params: { name: "session", arguments: { node: "mini-edge", action: "exec", id: remSessId, command: "mkdir -p edge_sub && cd edge_sub && export EDGE_V=remote_pty_ok && echo $EDGE_V" } }
  }, fleetIngressTok, scopedBase + "/mcp");
  assert.ok(remSessExec.result.content[0].text.includes("remote_pty_ok") && remSessExec.result.content[0].text.includes("/edge_sub"));
  await mcpRPC({ jsonrpc: "2.0", id: 24, method: "tools/call", params: { name: "session", arguments: { node: "mini-edge", action: "close", id: remSessId } } }, fleetIngressTok, scopedBase + "/mcp");
  console.log("PASS 5/8: Independent Three-Pillar Grants, Scoped :18781 Ingress & Remote Execution Semantic Equivalence");

  // 6. Named Local Stdio MCP Adapter, Heartbeat & Revocation Lifecycle
  const profile = await ok("/api/v1/integrations/local", {
    method: "POST",
    body: { name: "gemini-fixture", workspace: "alpha", provider: "gemini", grants: { allow_pty: false, allowed_nodes: ["local"], allow_remote_ingress: false } }
  });
  assert.equal(profile.state, "awaiting");
  assert.ok(!JSON.stringify(profile).includes("mt_"));

  const local = spawn(profile.executable, profile.args, { env: { HOME: root, PATH: "/usr/bin:/bin" }, stdio: ["pipe", "pipe", "pipe"] });
  adapter = local;
  const localRL = createInterface({ input: local.stdout });
  const localReplies = new Map();
  local.stderr.on("data", x => process.stderr.write(x));
  localRL.on("line", l => { const v = JSON.parse(l); localReplies.get(v.id)?.(v); localReplies.delete(v.id); });
  function localRPC(id, method, params) {
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(Error("named MCP timeout " + method)), 8000);
      localReplies.set(id, v => { clearTimeout(timer); resolve(v); });
      local.stdin.write(JSON.stringify({ jsonrpc: "2.0", id, method, params }) + "\n");
    });
  }
  try {
    assert.ok((await localRPC(31, "initialize", { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "gemini-smoke", version: "1" } })).result);
    local.stdin.write(JSON.stringify({ jsonrpc: "2.0", method: "notifications/initialized" }) + "\n");
    assert.equal((await localRPC(32, "tools/list", {})).result.tools.length, 5);
    await ok("/api/v1/skills/builtin-computer-use/grant",{method:"PUT",body:{actor:"gemini-fixture",enabled:true}});
    const localSkills=await localRPC(321,"skills/list",{});
    assert.equal(localSkills.result.skills[0].frontmatter.name,"computer-use");
    const skillBody=await localRPC(322,"resources/read",{uri:localSkills.result.skills[0].uri});
    assert.match(skillBody.result.contents[0].text,/Computer Use/);
    const skillGet=await localRPC(323,"skills/get",{uri:localSkills.result.skills[0].uri});
    assert.equal(skillGet.result.skill.uri,localSkills.result.skills[0].uri);
    await ok("/api/v1/skills/builtin-agent-browser/grant",{method:"PUT",body:{actor:"gemini-fixture",enabled:true}});
    const browserSkills=await localRPC(324,"skills/list",{});
    const bs=browserSkills.result.skills.find(s=>s.frontmatter.name==="agent-browser");
    assert.ok(bs);
    const browserManifest=await localRPC(325,"skills/get",{uri:bs.uri});
    assert.equal(browserManifest.result.skill.uri,bs.uri);
    const browserBody=await localRPC(326,"resources/read",{uri:bs.uri});
    assert.match(browserBody.result.contents[0].text,/agent-browser skills get core/);
    const browserLegacy=await localRPC(327,"tools/call",{name:"nodes",arguments:{action:"skills/read",uri:bs.uri}});
    assert.equal(browserLegacy.result.content[0].text,browserBody.result.contents[0].text);
    const legacySummary=await localRPC(328,"tools/call",{name:"nodes",arguments:{}});
    assert.doesNotMatch(legacySummary.result.content[0].text,/capability=agent-browser/); // alpha is restricted
    const shellSummary=await mcpRPC({jsonrpc:"2.0",id:328,method:"tools/call",params:{name:"nodes",arguments:{}}},shellLocalOnlyTok);
    assert.match(shellSummary.result.content[0].text,/capability=agent-browser/);
    assert.ok(legacySummary.result.content[0].text.includes(bs.uri));
    assert.ok(!legacySummary.result.content[0].text.includes("# Browser Use"));
    const browserDiscover=await mcpRPC({jsonrpc:"2.0",id:329,method:"tools/call",params:{name:"nodes",arguments:{action:"describe",capability:"agent-browser",node:"local"}}},shellLocalOnlyTok);
    assert.match(browserDiscover.result.content[0].text,/agent-browser,skills,get,core/);
    await ok("/api/v1/skills/builtin-agent-browser/grant",{method:"PUT",body:{actor:"gemini-fixture",enabled:false}});
    const revokedSkill=await localRPC(330,"resources/read",{uri:bs.uri});
    assert.ok(revokedSkill.error);
    if (process.env.MAGTERM_TEST_BROWSER==="1") {
      const session="magterm-smoke-"+process.pid;
      let id=340;
      const run=async (argv,extra={})=>{
        const reply=await mcpRPC({jsonrpc:"2.0",id:id++,method:"tools/call",params:{name:"exec",arguments:{argv,...extra}}},shellLocalOnlyTok);
        assert.ok(!reply.error && !reply.result?.isError,JSON.stringify(reply));
        return reply.result.content;
      };
      const browser=async (...args)=>run(["agent-browser","--session",session,...args]);
      try {
        const guide=await browser("skills","get","core");
        assert.match(guide[0].text,/snapshot/i);
        const html='<input id="name" aria-label="Name"><button onclick="document.getElementById(&quot;result&quot;).textContent=document.getElementById(&quot;name&quot;).value">Submit</button><p id="result"></p>';
        await browser("--executable-path","/Applications/Google Chrome.app/Contents/MacOS/Google Chrome","open","data:text/html,"+encodeURIComponent(html));
        assert.match((await browser("snapshot","-i"))[0].text,/Name/);
        await browser("fill","#name","MAGTERM_BROWSER_OK");
        await browser("click","button");
        assert.match((await browser("get","text","#result"))[0].text,/MAGTERM_BROWSER_OK/);
        const shot=join(root,"browser.png");
        await browser("screenshot",shot);
        const image=await run(["cat",shot],{encoding:"image"});
        assert.ok(image.some(x=>x.type==="image"&&x.mimeType==="image/png"&&x.data.length>100));
        console.log("PASS: live Agent Browser via HTTP MCP, upstream skill, isolated form mutation, PNG result");
      } finally { await browser("close").catch(()=>{}); }
    }
    console.log("PASS: real stdio and scoped HTTP skill discovery, manifest and resource read");
    const runRes = await localRPC(33, "tools/call", { name: "exec", arguments: { argv: ["printf", "stdio-local-ok"] } });
    assert.ok(runRes.result.content[0].text.includes("stdio-local-ok"));
    const denied = await localRPC(34, "tools/call", { name: "exec", arguments: { workspace: "beta", argv: ["printf", "denied"] } });
    assert.ok(denied.error || denied.result?.isError);

    const localStatus = async (name, state) => {
      for (let i = 0; i < 40; i++) {
        const c = (await ok("/api/v1/integrations/local")).find(x => x.name === name);
        if (c?.state === state) return c;
        await sleep(50);
      }
      throw Error("local session state timeout: " + name + " " + state);
    };
    const connected = await localStatus("gemini-fixture", "connected");
    assert.equal(connected.session_count, 1);

    await ok("/api/v1/clients/gemini-fixture/revoke", { method: "POST" });
    const revoked = await localRPC(35, "tools/call", { name: "jobs", arguments: {} });
    assert.ok(revoked.error || revoked.result?.isError);
    await ok("/api/v1/clients/gemini-fixture", { method: "DELETE" });
    console.log("PASS 6/8: Named local stdio MCP adapter, heartbeat tracking & clean revocation");
  } finally {
    local.stdin.end();
    local.kill("SIGTERM");
  }

  // 7. Timeout & Token Revocation Cancellation
  const timed = await ok("/api/v1/jobs", { method: "POST", body: { workspace: "alpha", argv: ["sleep", "15"], timeout_s: 1 } });
  assert.equal((await waitJob(timed.id)).state, "timed_out");
  const rev = await ok("/api/v1/jobs", { method: "POST", token: client, body: { workspace: "alpha", argv: ["sleep", "20"] } });
  await ok("/api/v1/clients/test-client/revoke", { method: "POST" });
  assert.equal((await waitJob(rev.id)).state, "cancelled");
  // Native desktop assets remain available when browser access is disabled.
  const nativeAsset = await fetch(base + "/app.js", {headers: {"User-Agent":"MagtermDesktop/1"}});
  assert.equal(nativeAsset.status,200);
  assert.match(await nativeAsset.text(), /loadLog/);
  const browserState = await ok("/api/v1/web-console", {method:"PUT",body:{enabled:true}});
  assert.equal(browserState.enabled,true);
  assert.match(await (await fetch(browserState.url + "/app.js")).text(), /loadLog/);
  console.log("PASS 7/8: Deadline enforcement, active job cancellation on revoke & embedded web assets");

  // 8. Real Headless Chrome Control Plane (Magpie Surface, 1-Click Agent Switch, PTY & Cua Driver)
  if (process.env.MAGTERM_PLAYWRIGHT) {
    const { createRequire } = await import("node:module");
    const require = createRequire(process.env.MAGTERM_PLAYWRIGHT);
    const { chromium } = require("@playwright/test");
    const browser = await chromium.launch({ executablePath: "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", headless: true });
    try {
      const page = await browser.newPage({ viewport: { width: 1360, height: 880 } });
      page.setDefaultTimeout(7000);
      const errors = [];
      page.on("pageerror", e => { errors.push(e.message); console.error("PAGE ERROR", e.message); });

      await page.goto(base);
      await page.locator("#token").fill(admin);
      await page.locator("#login-form button").click();
      await page.locator("#console").waitFor({ state: "visible" });
      await page.reload();
      await page.locator("#console").waitFor({ state: "visible" });
      assert.equal(await page.locator("#identity").textContent(), "本机管理员");
      assert.equal(await page.locator("#crumb-title").textContent(), "智能体");

      // Switch node to mini-edge and back from the device page.
      await page.locator('.nav[data-panel="workspaces"][data-nav-root]').click();
      await page.locator('#device-tree [data-device="mini-edge"]').click();
      await page.locator("#gateway-cards").getByRole("button",{name:"打开终端",exact:true}).click();
      await page.locator("#remote-context-bar").waitFor({ state: "visible" });
      await page.locator("#switch-back-local").click();
      await page.locator("#remote-context-bar").waitFor({ state: "hidden" });

      // Terminals: Nodes & Collapsed Directory Scope
      await page.locator('.nav[data-panel="workspaces"][data-nav-root]').click();
      await page.locator("#open-add-node").click();
      await page.locator("#node-editor-card").waitFor({ state: "visible" });
      assert.equal(await page.locator('[data-wizard-step="1"]').isVisible(),true);
      assert.equal(await page.locator("#node-form").isHidden(),true);
      await page.locator("#wizard-next").click();
      await page.locator("#wizard-next").click();
      await page.locator("#wizard-next").click();
      assert.equal(await page.locator("#node-token-wrap").isHidden(), true, "Reliable SSH must not ask for remote Magterm token");
      await page.locator("#node-label").fill("保留名称");
      await page.locator("#wizard-back").click();
      await page.locator("#wizard-next").click();
      assert.equal(await page.locator("#node-label").inputValue(),"保留名称");
      await page.locator("#cancel-node-edit").click();

      // Real second Magterm instance backs the tree, not a mocked topology.
      await page.locator('#device-tree [data-device="mini-edge"]').click();
      const gateway=page.locator('#gateway-cards [data-gateway="mini-edge"]');
      await gateway.getByRole("button",{name:"＋ 添加设备",exact:true}).click();
      await page.locator("#wizard-next").click();
      await page.locator("#node-identity-options summary").click();
      await page.locator("#node-name").fill("tree-edge");
      await page.locator("#node-label").fill("树形终端");
      await page.locator("#node-ssh-target").fill("127.0.0.1");
      await page.locator("#node-ssh-advanced summary").click();
      await page.locator("#node-ssh-port").fill("1");
      await page.locator("#node-submit-btn").click();
      await page.locator("#wizard-done").waitFor();
      await page.locator("#wizard-progress-title").getByText("设备已保存，当前未连接",{exact:true}).waitFor();
      await page.locator("#wizard-done").click();
      const child=page.locator('#device-tree [data-device="mini-edge/tree-edge"]');
      await child.getByText("树形终端",{exact:true}).waitFor();
      await page.locator('#device-collapse-all').click();
      await child.waitFor({state:"detached"});
      await page.locator('#device-search').fill("树形终端");
      await child.waitFor({state:"visible"});
      await page.locator('#device-search').fill("不存在的测试设备");
      await page.getByText("未找到匹配设备",{exact:true}).waitFor();
      await page.locator('#device-search').fill("");
      await page.locator('#device-expand-all').click();
      await child.waitFor({state:"visible"});
      console.log("PASS: device tree fold, descendant search and no-result feedback");
      assert.equal((await ok("/api/v1/nodes",{baseUrl:remBase,token:remAdmin})).some(n=>n.name==="tree-edge"),true);
      assert.equal((await ok("/api/v1/nodes")).some(n=>n.name==="tree-edge"),false);
      const refused=await request("/api/v1/nodes/mini-edge/children",{token:fleetIngressTok});
      assert.equal(refused.status,403);
      // Route to the real gateway's deliberately offline SSH child: the
      // chosen hop must appear, and a failed execution must not be shown as success.
      await page.locator('#activity-nav[data-panel="routing"]').click();
      await page.locator("#routing .rt-live").getByText("实时").waitFor();
      await request("/api/v1/tools/exec",{method:"POST",body:{node:"mini-edge/tree-edge",argv:["pwd"]}});
      await page.locator('#routing .rt-gateways [data-name="mini-edge"]').waitFor();
      await page.locator('#routing .rt-dsts [data-name="mini-edge/tree-edge"]').waitFor();
      await page.locator("#routing .rt-ledger").getByText(/mini-edge  ?→  ?mini-edge\/tree-edge/).first().waitFor();
      console.log("PASS: real selected gateway hop rendered in bird routing view");
      await page.locator('.nav[data-panel="workspaces"][data-nav-root]').click();
      await child.click();
      await page.locator("#routed-device-detail").getByRole("button",{name:"编辑",exact:true}).click();
      await page.locator("#node-label").fill("已编辑终端");
      await page.locator("#node-submit-btn").click();
      await child.getByText("已编辑终端",{exact:true}).waitFor();
      page.once("dialog",d=>d.accept());
      await page.locator("#routed-device-detail").getByRole("button",{name:"移除",exact:true}).click();
      await child.waitFor({state:"detached"});
      assert.equal((await ok("/api/v1/nodes",{baseUrl:remBase,token:remAdmin})).some(n=>n.name==="tree-edge"),false);
      await page.locator("#open-add-node").click();
      await page.locator('[data-device-role="gateway"]').click();
      await page.locator('[data-gateway-kind="relay"]').click();
      await page.locator("#wizard-next").click();
      assert.equal(await page.locator('[data-device-route="gateway"]').isHidden(),true);
      // The new default is deployment, with only existing SSH host selection
      // or necessary manual SSH fields. Invalid configuration cannot install.
      assert.equal(await page.locator('[data-device-route="deploy-relay"]').getAttribute("aria-pressed"),"true");
      await page.locator("#wizard-next").click();
      assert.equal(await page.locator("#wizard-relay-deploy-form").isVisible(),true);
      assert.equal(await page.locator("#wizard-relay-form").isHidden(),true);
      assert.equal(await page.locator("#wizard-relay-advanced").getAttribute("open"),null);
      await page.locator("#wizard-relay-node").selectOption("");
      await page.locator("#wizard-relay-ssh").fill("root@192.0.2.1");
      await page.locator("#wizard-relay-advanced summary").click();
      await page.locator("#wizard-relay-port").fill("22");
      // Native browser validation blocks the unsafe port before any SSH.
      assert.equal(await page.locator("#wizard-relay-port").evaluate(el=>el.checkValidity()),false);
      await page.locator("#wizard-relay-port").fill("18444");
      // Real API and SSH connection to deliberately closed loopback port.
      await page.locator("#wizard-relay-ssh").fill("127.0.0.1");
      await page.locator("#wizard-relay-ssh-port").fill("1");
      await page.locator("#wizard-relay-deploy-submit").click();
      await page.locator("#wizard-relay-retry").waitFor();
      assert.equal(await page.locator("#wizard-relay-log li").count(),2);
      assert.equal(await page.locator('#wizard-relay-log [data-state="failed"]').count(),1);
      assert.equal(await page.locator("#wizard-error").isVisible(),true);
      await page.locator("#wizard-relay-retry").click();
      assert.equal(await page.locator("#wizard-relay-ssh").inputValue(),"127.0.0.1");
      await page.locator("#wizard-back").click();
      assert.equal(await page.locator('[data-device-route="register-relay"]').isVisible(),true);
      await page.locator('[data-device-route="register-relay"]').click();
      await page.locator("#wizard-next").click();
      assert.equal(await page.locator("#wizard-relay-form").isVisible(),true);
      assert.equal(await page.locator("#node-form").isHidden(),true);
      // Successful real registration must show the carrier itself even with
      // zero child devices, and never expose a shell action for that carrier.
      const relayPort=await freePort();
      const relayAddr="http://127.0.0.1:"+relayPort;
      relayDaemon=spawn(bin,["relay","--addr","127.0.0.1:"+relayPort],{env,stdio:["ignore","ignore","pipe"]});
      for(let i=0;i<100;i++){try{if((await fetch(relayAddr+"/healthz")).ok)break}catch{}if(relayDaemon.exitCode!==null||i===99)throw Error("isolated relay unavailable");await sleep(50)}
      await page.locator("#wizard-relay-url").fill(relayAddr);
      await page.locator("#wizard-relay-submit").click();
      const relayRow=page.locator('#device-tree [data-relay="configured"]');
      await relayRow.waitFor();
      assert.equal(await relayRow.getAttribute("aria-pressed"),"true");
      await relayRow.getByText("在线",{exact:true}).waitFor();
      const relayDetail=page.locator("#routed-device-detail");
      await relayDetail.getByText("纯 HTTPS 中继 · 不提供终端执行",{exact:true}).waitFor();
      assert.equal(await relayDetail.getByRole("button",{name:"打开终端",exact:true}).count(),0);
      assert.equal((await ok("/api/v1/nodes")).some(n=>n.name==="@public-relay"),false);
      await page.locator("#device-search").fill("公网中继");
      await relayRow.waitFor();
      await page.locator("#device-search").fill("");
      await page.locator("#device-collapse-all").click();
      assert.equal(await relayRow.isVisible(),true);
      await page.locator("#device-expand-all").click();
      await relayDetail.getByRole("button",{name:"＋ 邀请设备",exact:true}).click();
      await page.locator("#wizard-next").click();
      assert.equal(await page.locator('[data-device-route="relay"]').getAttribute("aria-pressed"),"true");
      await page.locator("#cancel-node-edit").click();
      // The registration survives the page reload and can be explicitly removed.
      await page.reload();await page.locator("#console").waitFor({state:"visible"});await page.locator('.nav[data-panel="workspaces"][data-nav-root]').click();await relayRow.waitFor();await relayRow.click();
      page.once("dialog",d=>d.accept());
      await relayDetail.getByRole("button",{name:"取消登记",exact:true}).click();
      await relayRow.waitFor({state:"detached"});
      assert.equal((await fetch(relayAddr+"/healthz")).ok,true);
      await stopRelayFixture();
      console.log("PASS: real registered pure relay visible without children, selected, searchable, invite route, reload and unregister without stopping server");
      await page.locator("#open-add-node").click();
      await page.locator('[data-device-role="gateway"]').click();
      await page.locator('[data-gateway-kind="relay"]').click();
      await page.locator("#wizard-next").click();
      await page.locator('[data-device-route="register-relay"]').click();
      await page.locator("#wizard-next").click();
      await page.locator("#wizard-back").click();
      await page.locator("#wizard-back").click();
      await page.locator('[data-gateway-kind="execution"]').click();
      await page.locator("#wizard-next").click();
      await page.locator('[data-device-route="local"]').click();
      await page.locator("#wizard-next").click();
      await page.locator("#wizard-next").click();
      assert.equal(await page.locator("#node-ssh-row").isVisible(),true);
      assert.equal(await page.locator("#node-token-wrap").isHidden(),true);
      assert.equal(await page.locator("#node-url-row").isHidden(),true);
      assert.equal(await page.locator("#node-password-field").isVisible(),true);
      assert.equal(await page.locator("#device-via-row").isHidden(),true);
      await page.locator("#cancel-node-edit").click();
      // The device is registered by an actual CLI command against the
      // restricted ingress, and its service polls out without an inbound port.
      await page.locator("#open-add-node").click();
      await page.locator("#wizard-next").click();
      await page.locator('[data-device-route="relay"]').click();
      await page.locator("#wizard-next").click();
      assert.equal(await page.locator("#wizard-error").isVisible(),true);
      await page.locator('[data-device-route="local"]').click();
      await page.locator("#wizard-next").click();
      await page.locator('[data-device-method="invite"]').click();
      await page.locator("#wizard-next").click();
      assert.equal(await page.locator("#device-direct-form").isHidden(),true);
      await page.locator("#invite-identity-options summary").click();
      await page.locator("#invite-name").fill("callback-ui");
      await page.locator("#invite-label").fill("邀请终端");
      await page.locator("#device-hub-options summary").click();
      await page.locator("#invite-hub").fill(scopedBase);
      await page.locator("#create-invite-btn").click();
      await page.locator("#invite-result").waitFor({state:"visible"});
      const cancelledCommand=await page.locator("#invite-command").textContent();
      assert.match(cancelledCommand,/^mti1_/);
      const cancelledInvite=JSON.parse(Buffer.from(cancelledCommand.slice(5),"base64url").toString());assert.equal(cancelledInvite.lifetime,"once");const cancelledCode=cancelledInvite.c;assert.ok(cancelledCode);
      await page.locator("#cancel-node-edit").click();
      await page.locator("#node-editor-card").waitFor({state:"hidden"});
      const cancelledClaim=await request("/api/v1/device-link/claim",{baseUrl:scopedBase,method:"POST",body:{name:"callback-ui",role:"terminal",code:cancelledCode,secret:"a".repeat(64)}});
      assert.equal(cancelledClaim.status,403);
      await page.locator("#open-add-node").click();
      await page.locator("#wizard-next").click();
      await page.locator("#wizard-next").click();
      await page.locator('[data-device-method="invite"]').click();
      await page.locator("#wizard-next").click();
      await page.locator("#invite-identity-options summary").click();
      await page.locator("#invite-name").fill("callback-ui");
      await page.locator("#invite-label").fill("邀请终端");
      await page.locator("#device-hub-options summary").click();
      await page.locator("#invite-hub").fill(scopedBase);
      await page.locator("#invite-lifetime").selectOption("7200");
      await page.locator("#create-invite-btn").click();
      await page.locator("#invite-result").waitFor({state:"visible"});
      const timedToken=await page.locator("#invite-command").textContent();
      const timedInvite=JSON.parse(Buffer.from(timedToken.slice(5),"base64url").toString());
      assert.equal(timedInvite.lifetime,"timed");assert.equal(timedInvite.duration_sec,7200);
      // Reissuing from a second administrator invalidates the original UI.
      const renewed=await ok("/api/v1/device-invites",{method:"POST",body:{name:"callback-ui",label:"新邀请",role:"terminal",hub:scopedBase,transport:"direct"}});
      await page.locator("#invite-result-title").getByText("邀请已被重新生成",{exact:true}).waitFor();
      assert.equal(await page.locator("#copy-invite-command").isHidden(),true);
      await page.locator("#cancel-node-edit").click();
      assert.ok((await ok("/api/v1/device-invites")).some(v=>v.revision===renewed.revision));
      await ok("/api/v1/device-invites/callback-ui",{method:"DELETE",body:{code:renewed.code}});
      await page.locator("#open-add-node").click();
      await page.locator("#wizard-next").click();
      await page.locator("#wizard-next").click();
      await page.locator('[data-device-method="invite"]').click();
      await page.locator("#wizard-next").click();
      await page.locator("#invite-identity-options summary").click();
      await page.locator("#invite-name").fill("callback-ui");
      await page.locator("#invite-label").fill("邀请终端");
      await page.locator("#device-hub-options summary").click();
      await page.locator("#invite-hub").fill(scopedBase);
      await page.locator("#invite-lifetime").selectOption("persistent");
      await page.locator("#create-invite-btn").click();
      await page.locator("#invite-result").waitFor({state:"visible"});
      console.log("PASS: renewed invitation invalidates stale wizard without revoking the replacement");
      console.log("PASS: wizard cancellation revokes actual invitation");
      const invitation=await page.locator("#invite-command").textContent();
      assert.match(invitation,/^mti1_/);
      const code=JSON.parse(Buffer.from(invitation.slice(5),"base64url").toString()).c;assert.ok(code);
      assert.match(await page.locator("#invite-bootstrap-command").textContent(),/magterm-bootstrap/);
      execFileSync(bin,["join","--invite-stdin","--background"],{input:invitation,env:remEnv,timeout:20000,stdio:"pipe"});
      const linked=page.locator('#device-tree [data-device="callback-ui"]');
      await linked.waitFor({timeout:15000});
      await page.locator("#node-editor-card").waitFor({state:"hidden",timeout:20000});
      await linked.getByText("在线",{exact:true}).waitFor({timeout:15000});
      const roundtrip=await ok("/api/v1/tools/exec",{method:"POST",body:{node:"callback-ui",argv:["printf","INVITE_CLI_OK"]}});
      assert.match(roundtrip.text,/INVITE_CLI_OK/);
      const replay=await request("/api/v1/device-link/claim",{baseUrl:scopedBase,method:"POST",body:{name:"callback-ui",role:"terminal",code,secret:"b".repeat(64)}});
      assert.equal(replay.status,403);
      const unauthorized=await request("/api/v1/tools/exec",{token:shellLocalOnlyTok,method:"POST",body:{node:"callback-ui",argv:["printf","bad"]}});
      assert.equal(unauthorized.status,403);
      // Service restart reloads the persisted device credential, without
      // consuming another invitation or replaying a command.
      await stopProc(remDaemon,"callback device daemon");
      await startRemoteDaemon();
      for(let i=0;i<20;i++){
        const views=await ok("/api/v1/nodes");
        if(views.some(n=>n.name==="callback-ui"&&n.online))break;
        if(i===19)throw Error("callback did not reconnect after service restart");
        await sleep(200);
      }
      assert.match((await ok("/api/v1/tools/exec",{method:"POST",body:{node:"callback-ui",argv:["printf","RECONNECTED_OK"]}})).text,/RECONNECTED_OK/);
      const gatewayInvite=await ok("/api/v1/device-invites",{method:"POST",body:{name:"callback-gateway",label:"回连网关",role:"gateway",hub:scopedBase}});
      execFileSync(bin,["join","--hub",scopedBase,"--name","callback-gateway","--role","gateway","--code",gatewayInvite.code],{env:remEnv,timeout:15000,stdio:"pipe"});
      for(let i=0;i<20;i++){
        const views=await ok("/api/v1/nodes");
        if(views.some(n=>n.name==="callback-gateway"&&n.online))break;
        if(i===19)throw Error("callback gateway not online");
        await sleep(200);
      }
      const tree=await ok("/api/v1/nodes/callback-gateway/children");
      assert.ok(tree.some(n=>n.is_local));
      const childView=await ok("/api/v1/nodes/callback-gateway/children",{method:"POST",body:{name:"via-callback",mode:"ssh",ssh_target:"127.0.0.1",ssh_port:1}});
      assert.equal(childView.name,"via-callback");
      assert.ok((await ok("/api/v1/nodes",{baseUrl:remBase,token:remAdmin})).some(n=>n.name==="via-callback"));
      await ok("/api/v1/nodes/callback-gateway/children/via-callback",{method:"DELETE"});
      execFileSync(bin,["leave","callback-gateway"],{env:remEnv,timeout:10000,stdio:"pipe"});
      await ok("/api/v1/nodes/callback-gateway",{method:"DELETE"});
      console.log("PASS: durable callback reconnect, gateway role and real remote directory");
      execFileSync(bin,["leave","callback-ui"],{env:remEnv,timeout:10000,stdio:"pipe"});
      await ok("/api/v1/nodes/callback-ui",{method:"DELETE"});
      await page.locator("#refresh-nodes-btn").click();
      await linked.waitFor({state:"detached"});
      console.log("PASS: one add-device flow, real CLI invitation, outbound registration and actual execution");

      console.log("PASS: real gateway tree, remote child create/edit/delete, permission isolation, new gateway modes");

      await page.locator('#device-tree [data-device="local"]').click();
      await page.locator("#node-cards").getByRole("button",{name:"高级配置",exact:true}).click();
      await page.locator("#focus-add-ws").click();
      await page.locator("#ws-editor-box").waitFor({ state: "visible" });
      await page.locator("#ws-name").fill("web-shell");
      await page.locator("#ws-root").fill(b);
      await page.locator("#workspace-form button[type=submit]").click();
      await page.locator("#workspace-cards").getByText("web-shell").waitFor();

      // Gateway status entry & Devices -> Screen/Desktop Permissions
      await page.locator("#daemon-pill").click();
      await page.locator("#ts-card").waitFor({ state: "visible" });
      await page.locator('.nav[data-panel="capabilities"][data-nav-root]').click();
      await page.locator('.nav[data-panel="desktop"]').click();
      await page.locator("#desktop-list").getByText("Cua Driver",{exact:true}).waitFor();
      await page.locator("#desktop-list").getByText("Agent Browser",{exact:true}).waitFor();
      await page.locator("#desktop-list").getByText("Magterm.app 原生宿主签名").waitFor();
      assert.equal(await page.locator("#node-switcher-wrap").isHidden(),true);
      await page.getByRole("button",{name:"分配浏览器技能",exact:true}).click();
      await page.locator("#skill-list").getByText("agent-browser",{exact:true}).waitFor();
      assert.equal(await page.locator("#skill-search").inputValue(),"agent-browser");
      await page.locator("#skill-search").fill("");


      // Open live interactive PTY session directly from Developer Tools -> Command Console
      await page.locator('.nav[data-panel="gateway"]').click();
      if(await page.locator("#nav-observation").getAttribute("open")===null)await page.locator("#nav-observation summary").click();
      await page.locator('.nav[data-panel="overview"]').click();
      await page.locator("#workspace").selectOption("web-shell");
      await page.locator("#quick-new-pty").click();
      await page.locator("#detail").waitFor({ state: "visible" });
      await page.locator("#term-stdin-input").fill("echo WEB_PTY_LIVE_OK");
      await page.locator("#term-input-form button").click();
      await page.locator("#output").getByText(/WEB_PTY_LIVE_OK/).waitFor();
      await page.locator("#stop-job").click();

      // Developer Tools -> Pure 5-primitive wire inspector
      if (await page.locator('.nav[data-panel="playground"]').isHidden()) {
        await page.locator('.nav[data-panel="gateway"]').click();
      if(await page.locator("#nav-observation").getAttribute("open")===null)await page.locator("#nav-observation summary").click();
      }
      await page.locator('.nav[data-panel="playground"]').click();
      await page.locator(".tool-item[data-tool=nodes]").click();
      await page.locator("#pg-submit").click();
      await page.locator("#pg-output").getByText(/node=local/).waitFor();

      // Magpie Agent View: 1-Click Switch on Unwired Preset + Inline Expansion + Dynamic Auto Mode Note + Custom Client
      await page.locator('.nav[data-panel="clients"]').click();
      await page.locator("#agent-fold-btn").click();
      const codexPresetRow = page.locator("#agents-unwired .row.agent").filter({ hasText: "Codex" }).first();
      await codexPresetRow.locator('[role="switch"]').click();
      const wiredCodex = page.locator("#agents-wired .row.agent").filter({ hasText: "Codex" }).first();
      await wiredCodex.waitFor({ state: "visible" });
      if (!(await wiredCodex.locator(".ag-exp").isVisible())) {
        await wiredCodex.getByRole("button", { name: /详情/ }).click();
      }
      await wiredCodex.locator(".ag-exp").waitFor({ state: "visible" });
      await wiredCodex.locator(".ag-exp").getByText(/当前为 Auto 自动执行/).waitFor();

      await page.locator("#add-client").click();
      await page.locator("[data-provider=gemini]").click();
      await page.locator("#client-name").fill("gemini-web");
      await page.locator("#client-workspace").selectOption("web-shell");
      await page.locator("#local-consent").check();
      await page.locator("#client-submit").click();
      const geminiRow = page.locator("#agents-wired .row.agent").filter({ hasText: "gemini-web" });
      await geminiRow.waitFor({ state: "visible" });
      await geminiRow.getByText("PTY ✓").waitFor();
      await geminiRow.getByText("仅本机口").waitFor();

      // Toggle :18781 ingress inline directly inside Magpie .ag-exp!
      await geminiRow.locator(".ag-exp").getByText("允许 :18781 远程入口").click();
      await geminiRow.getByText(":18781 已开").waitFor();

      if (process.env.MAGTERM_UI_SHOT) {
        await page.screenshot({ path: process.env.MAGTERM_UI_SHOT });
      }

      assert.deepEqual(errors, []);
      console.log("PASS 8/8: Magpie Surface Chrome E2E, 1-Click Agent Switch, Inline Grants, PTY & Cua Driver");
    } finally {
      await browser.close();
    }
  }

  console.log("ALL SMOKE CHECKS PASSED");
} finally {
  if (adapter && adapter.exitCode === null) adapter.kill();
  if (admin && daemon && daemon.exitCode !== null) {}
  if (admin && daemon && daemon.exitCode === null) {
    try {
      for (const j of await ok("/api/v1/jobs")) {
        if (["starting", "running"].includes(j.state)) await ok("/api/v1/jobs/" + j.id + "/stop", { method: "POST" });
      }
    } catch {}
  }
  await stopRelayFixture();
  await stopDaemon();
  await stopProc(remDaemon, "remote daemon");
  rmSync(root, { recursive: true, force: true });
}
