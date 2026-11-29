import {spawn,execFileSync} from "node:child_process";
import {mkdtempSync,writeFileSync,readFileSync,existsSync,rmSync} from "node:fs";
import {tmpdir,homedir} from "node:os";
import {join,resolve} from "node:path";
import {createServer} from "node:http";
import assert from "node:assert/strict";

// Local-only fixture: never contacts the OpenAI production endpoint.
const dir=mkdtempSync(join(tmpdir(),"quickrun-tunnel-smoke-"));
const pause=ms=>new Promise(r=>setTimeout(r,ms));
const binary=resolve("bin/quickrun");
const official="/opt/homebrew/bin/tunnel-client";
const mockRequests=[];
let daemon,client,token="";
const mock=createServer((req,res)=>{mockRequests.push(req.method+" "+req.url.split("?")[0]);req.resume();res.writeHead(401,{"Content-Type":"application/json"});res.end(JSON.stringify({error:{message:"fixture unauthorized"}}))});
const env={HOME:homedir(),PATH:"/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin",QUICKRUN_HOME:join(dir,"state")};
try{
 await new Promise(r=>mock.listen(0,"127.0.0.1",r));
 const control="http://127.0.0.1:"+mock.address().port;
 const probe=createServer();await new Promise(r=>probe.listen(0,"127.0.0.1",r));const addr="127.0.0.1:"+probe.address().port;await new Promise(r=>probe.close(r));
 env.QUICKRUN_URL="http://"+addr;
 daemon=spawn(binary,["serve","--addr",addr],{env,stdio:"ignore"});
 let ready=false;for(let i=0;i<50;i++){try{ready=(await fetch(env.QUICKRUN_URL+"/healthz")).ok;if(ready)break}catch{}await pause(100)}assert.ok(ready);
 const admin=readFileSync(join(env.QUICKRUN_HOME,"admin.token"),"utf8").trim();
 async function post(p,b){const r=await fetch(env.QUICKRUN_URL+p,{method:"POST",headers:{Authorization:"Bearer "+admin,"Content-Type":"application/json"},body:JSON.stringify(b)});assert.equal(r.status,200);return r.json()}
 await post("/api/v1/workspaces",{name:"fixture",root:dir,programs:["printf"],shell:false});
 token=(await post("/api/v1/clients",{name:"fixture",workspace:"fixture"})).token;
 const keyPath=join(dir,"runtime.key"),tokenPath=join(dir,"mcp.token"),healthPath=join(dir,"health.url"),profile=join(dir,"profile.yaml");
 writeFileSync(keyPath,"sk-fixture-local-only-not-real\n",{mode:0o600});
 writeFileSync(tokenPath,token+"\n",{mode:0o600});
 writeFileSync(profile,["config_version: 1","control_plane:","  base_url: "+JSON.stringify(control),"  tunnel_id: tunnel_test_0123456789abcdef0123456789abcdef","  api_key: "+JSON.stringify("file:"+keyPath),"health:","  listen_addr: \"127.0.0.1:0\"","  url_file: "+JSON.stringify(healthPath),"admin_ui:","  open_browser: false","log:","  level: warn","  format: json","mcp:","  commands:","    - channel: main","      command: "+JSON.stringify("'"+binary+"' mcp"),""].join("\n"),{mode:0o600});
 client=spawn(official,["run","--profile-file",profile,"--control-plane.base-url",control],{env:{...env,QUICKRUN_TOKEN_FILE:tokenPath},stdio:["ignore","pipe","pipe"]});
 let log="";client.stdout.on("data",d=>log+=d);client.stderr.on("data",d=>log+=d);
 for(let i=0;i<80&&client.exitCode===null;i++){if(existsSync(healthPath)&&mockRequests.length)break;await pause(100)}
 if(!mockRequests.length||!existsSync(healthPath)){throw Error("official binary fixture startup failed: "+log.replaceAll(token,"[redacted]").slice(-1500))}
 const healthURL=readFileSync(healthPath,"utf8").trim();
 assert.ok(healthURL.startsWith("http://127.0.0.1:"));
 const r=await fetch(healthURL+"/healthz");assert.equal(r.status,200);
 const health=await fetch(healthURL+"/readyz");
 const officialHealth=JSON.parse(cpHealth());
 function cpHealth(){try{return execFileSync(official,["health","--json","--require-control-plane-poll","--url",healthURL,"--pid",String(client.pid)],{env,encoding:"utf8",timeout:3000})}catch(e){return e.stdout}}
 assert.equal(officialHealth.control_plane_poll.ok,false,"unauthorized mock must not pass control-plane readiness");
 const proc=execFileSync("ps",["-axo","pid,ppid,comm"],{encoding:"utf8"}).split("\n").filter(l=>l.trim().split(/\s+/)[1]===String(client.pid));
 console.log("PASS actual OpenAI tunnel-client parsed profile, launched private health endpoint, attempted local-only control-plane request");
 console.log("Mock request paths:",mockRequests.slice(0,4).join(", "));
 console.log("Local health",r.status,"readiness",health.status,"successful control-plane poll",officialHealth.control_plane_poll.ok,"child processes",proc.length);
 const output=await fetch(healthURL+"/metrics").then(r=>r.text());assert.ok(output.length>0);
 // A deliberately unauthorized mock must never be described as a real connected account.
 assert.ok(mockRequests.length);
}finally{
 if(client&&client.exitCode===null){client.kill("SIGTERM");await pause(300);if(client.exitCode===null)client.kill("SIGKILL")}
 if(daemon&&daemon.exitCode===null){daemon.kill("SIGTERM");await pause(200)}
 mock.close();rmSync(dir,{recursive:true,force:true});
}
