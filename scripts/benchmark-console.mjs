/**
 * Real Chromium console load, using a disposable daemon and three independent
 * pages. Usage: MAGTERM_PLAYWRIGHT=... node scripts/benchmark-console.mjs BIN [seconds]
 * Numeric results only. Update checks are isolated from GitHub/network effects.
 */
import assert from "node:assert/strict";
import {spawn,execFileSync} from "node:child_process";
import {mkdtempSync,mkdirSync,readFileSync,rmSync,existsSync} from "node:fs";
import {tmpdir} from "node:os";
import {join,resolve} from "node:path";
import {createRequire} from "node:module";
import {once} from "node:events";
import net from "node:net";

const bin=resolve(process.argv[2]||"bin/magterm"),seconds=Number(process.argv[3]||45);
assert(Number.isInteger(seconds)&&seconds>=10&&seconds<=300);
const req=createRequire(process.env.MAGTERM_PLAYWRIGHT||import.meta.url);
const {chromium}=(()=>{try{return req("@playwright/test");}catch{return req("playwright");}})();
const root=mkdtempSync(join(tmpdir(),"magterm-console-bench-")),home=join(root,"state"),userHome=join(root,"home");
for(const dir of [home,userHome])mkdirSync(dir,{mode:0o700});
const env={HOME:userHome,USER:process.env.USER||"benchmark",LOGNAME:process.env.LOGNAME||"benchmark",PATH:process.env.PATH,SHELL:"/bin/sh",LANG:"C",MAGTERM_HOME:home,TMPDIR:root,MAGTERM_NEARBY:"0"};
const sock=net.createServer();sock.listen(0,"127.0.0.1");await once(sock,"listening");
const port=sock.address().port;await new Promise(r=>sock.close(r));
const base="http://127.0.0.1:"+port,sleep=ms=>new Promise(r=>setTimeout(r,ms));
const server=spawn(bin,["serve","--addr","127.0.0.1:"+port,"--web","--web-addr","127.0.0.1:0"],{env,cwd:root,stdio:"ignore",detached:true});
let browser;
function proc(){
 const [time,rss]=execFileSync("/bin/ps",["-p",String(server.pid),"-o","time=,rss="],{encoding:"utf8"}).trim().split(/\s+/);
 let fd=null;try{fd=execFileSync("lsof",["-nP","-a","-p",String(server.pid),"-Ff"],{encoding:"utf8",stdio:["ignore","pipe","ignore"]}).split("\n").filter(x=>/^f\d+$/.test(x)).length;}catch{}
 return {cpu:time.split(":").reduce((n,v)=>60*n+Number(v),0),rssMiB:Number(rss)/1024,fd};
}
const round=x=>Math.round(x*100)/100;
try{
 let health;
 for(let i=0;i<100;i++){try{const r=await fetch(base+"/healthz",{signal:AbortSignal.timeout(500)});if(r.ok){health=await r.json();break;}}catch{}await sleep(80);}
 assert(health,"fixture health timeout");
 const admin=readFileSync(join(home,"admin.token"),"utf8").trim();
 const chrome="/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
 browser=await chromium.launch({headless:true,...(existsSync(chrome)?{executablePath:chrome}:{})});
 const pages=[],contexts=[],counts=new Map(),errors=[];
 async function addPage(){
  const ctx=await browser.newContext();contexts.push(ctx);
  const p=await ctx.newPage();pages.push(p);
  p.on("pageerror",e=>errors.push(e.message));
  p.on("request",r=>{const path=new URL(r.url()).pathname;if(r.method()==="GET"&&(path.startsWith("/api/v1/")||path==="/healthz"))counts.set(path,(counts.get(path)||0)+1);});
  await p.route("**/api/v1/update**",r=>r.fulfill({status:200,contentType:"application/json",body:JSON.stringify({current:health.version,latest:health.version,state:"idle"})}));
  await p.goto(base);await p.locator("#token").fill(admin);await p.locator("#login-form button").click();await p.locator("#console:not([hidden])").waitFor();
  // The baseline has no modern console stream; allow both to reach steady state.
  await p.waitForTimeout(500);
 }
 for(const windows of [1,3]){
  while(pages.length<windows)await addPage();
  await sleep(5000);
  const visibility=await Promise.all(pages.map(p=>p.evaluate(()=>document.visibilityState)));
  assert(visibility.every(v=>v==="visible"),"all pages must be visible: "+visibility.join(","));
  counts.clear();const a=proc(),start=performance.now();
  await sleep(seconds*1000);
  const b=proc(),elapsed=(performance.now()-start)/1000;
  const after=await Promise.all(pages.map(p=>p.evaluate(()=>document.visibilityState)));
  assert(after.every(v=>v==="visible"),"page hidden during observation");
  console.log(JSON.stringify({windows,seconds:round(elapsed),cpuCorePercent:round((b.cpu-a.cpu)/elapsed*100),rssStartMiB:round(a.rssMiB),rssMiB:round(b.rssMiB),fdStart:a.fd,fdEnd:b.fd,requests:Object.fromEntries([...counts].sort()),errors:errors.length}));
 }
 await Promise.all(contexts.map(c=>c.close()));await sleep(3000);
 console.log(JSON.stringify({afterClose:proc(),errors:errors.length}));
 assert.deepEqual(errors,[]);
}finally{
 if(browser)await browser.close().catch(()=>{});
 if(server.pid&&server.exitCode===null&&server.signalCode===null){try{process.kill(-server.pid,"SIGTERM")}catch{}}
 if(server.exitCode===null&&server.signalCode===null)await Promise.race([once(server,"exit"),sleep(2000)]);
 if(server.pid&&server.exitCode===null&&server.signalCode===null){try{process.kill(-server.pid,"SIGKILL")}catch{}}
 rmSync(root,{recursive:true,force:true,maxRetries:5,retryDelay:100});
}
