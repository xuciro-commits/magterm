import assert from "node:assert/strict";
import { spawn, spawnSync, execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, existsSync, mkdirSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, dirname } from "node:path";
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
const agentBin = join(process.cwd(), "bin/magterm-agent");
let agentEnv;
const waitFor = async (predicate, label, ms=10000) => {
  const deadline=Date.now()+ms;
  while(Date.now()<deadline){if(await predicate())return; await new Promise(r=>setTimeout(r,100));}
  throw new Error("timeout: "+label);
};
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

  const epHome=join(root,"native"), fakeHome=join(root,"native-user");
  agentEnv={...process.env,HOME:fakeHome,XDG_CONFIG_HOME:join(fakeHome,".config"),MAGTERM_HOME:epHome};
  const serviceFile=process.platform==="darwin"
    ? join(fakeHome,"Library","LaunchAgents","dev.magterm.plist")
    : join(fakeHome,".config","systemd","user","magterm.service");
  mkdirSync(dirname(serviceFile),{recursive:true});
  const foreign="foreign controller service: do not touch";
  writeFileSync(serviceFile,foreign);
  const native=await api("/relay/join","POST",{name:"native-edge",label:"native-edge"});
  assert.equal(typeof native.bundle,"string");
  // The transactional Unix installer now refuses foreign service ownership
  // instead of silently falling back. Test both explicit modes on the
  // real binary; spawnSync avoids putting the invite into exception logs.
  const denied=spawnSync(agentBin,["join","--autostart",native.bundle],{env:agentEnv,encoding:"utf8",timeout:18000});
  assert.equal(denied.status,1,"foreign service autostart must fail");
  assert.match(denied.stderr,/已有其他服务配置/);
  assert.equal(existsSync(join(epHome,"joined_relay.json")),false,"rejected join persisted binding");
  assert.equal(readFileSync(serviceFile,"utf8"),foreign,"rejected join modified foreign service");
  const joined=spawnSync(agentBin,["join","--background",native.bundle],{env:agentEnv,encoding:"utf8",timeout:30000});
  assert.equal(joined.status,0,"explicit background join failed");
  assert.match(joined.stdout,/已在后台启动/);
  assert.equal(readFileSync(serviceFile,"utf8"),foreign,"join overwrote foreign service");
  const online=async()=> (await api("/nodes")).some(n=>n.name==="native-edge"&&n.online);
  await waitFor(online,"standalone endpoint join");
  assert.match((await api("/tools/exec","POST",{node:"native-edge",command:"printf NATIVE_ENDPOINT_OK"})).text,/NATIVE_ENDPOINT_OK/);
  assert.equal(existsSync(join(epHome,"magterm.db")),false,"pure endpoint created gateway database");
  const daemonInfo=join(epHome,"run","daemon.info");
  const pid=Number(readFileSync(daemonInfo,"utf8").split(" ")[0]);
  assert.ok(Number.isInteger(pid)&&pid>1);
  process.kill(pid,"SIGTERM");
  await waitFor(()=>!existsSync(daemonInfo),"standalone daemon shutdown");
  spawnBg(agentBin,["agent"],agentEnv);
  await waitFor(()=>existsSync(daemonInfo),"standalone daemon restart");
  await waitFor(online,"same identity reconnect");
  await waitFor(async()=>{
    try{return /NATIVE_RECONNECTED/.test((await api("/tools/exec","POST",{node:"native-edge",command:"printf NATIVE_RECONNECTED"})).text);}
    catch{return false;}
  },"real execution after reconnect");
  const rejectedUninstall=spawnSync(agentBin,["uninstall"],{env:agentEnv,encoding:"utf8",timeout:8000});
  assert.equal(rejectedUninstall.status,1,"foreign service uninstall must fail");
  assert.equal(readFileSync(serviceFile,"utf8"),foreign,"uninstall modified foreign service");
  assert.ok(existsSync(join(epHome,"joined_relay.json")),"rejected uninstall removed binding");
  const unbound=await api("/nodes/native-edge","DELETE");
  assert.equal(unbound.remote_uninstall,"unbind_only","remote request must report unbind_only when the service belongs to another installation");
  await waitFor(()=>!existsSync(join(epHome,"joined_relay.json")),"remote unbind removes only the pairing");
  assert.equal(readFileSync(serviceFile,"utf8"),foreign,"remote unbind changed the foreign service");
  // Remove the synthetic service and rejoin to exercise full uninstall separately.
  rmSync(serviceFile);
  const newInvite=await api("/relay/join","POST",{name:"native-edge",label:"native-edge"});
  const rejoined=spawnSync(agentBin,["join","--background",newInvite.bundle],{env:agentEnv,encoding:"utf8",timeout:30000});
  assert.equal(rejoined.status,0,"rejoin after remote unbind failed");
  await waitFor(online,"native endpoint rejoin after remote unbind");
  const removed=await api("/nodes/native-edge","DELETE");
  assert.equal(removed.remote_uninstall,"started","owned endpoint must begin full cleanup");
  await waitFor(()=>!existsSync(epHome),"remote self-uninstall removes endpoint runtime");
  assert.equal(existsSync(serviceFile),false,"background cleanup created a service");
  await waitHealth(baseUrl);
  console.log("✔ standalone endpoint smoke: real binary join, foreign service preserved, reconnect, remote uninstall, no gateway database or runtime residue");
  console.log("✔ smoke verification passed (local PTY, lossless binary, E2EE relay + native/Python/Node endpoints)");
} finally {
  if(agentEnv){try{execFileSync(agentBin,["uninstall"],{env:agentEnv,stdio:"ignore",timeout:8000});}catch{}}
  for (const p of procs) { try { p.kill("SIGTERM"); } catch {} }
  try { rmSync(root, { recursive: true, force: true, maxRetries: 5, retryDelay: 60 }); } catch {}
}
