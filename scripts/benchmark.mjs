import assert from "node:assert/strict";
import { spawn, execFileSync } from "node:child_process";
import { mkdtempSync, mkdirSync, readFileSync, readdirSync, statSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir, cpus, totalmem, arch, platform, release } from "node:os";
import { join, resolve } from "node:path";
import { once } from "node:events";
import { createHash } from "node:crypto";
import net from "node:net";

const bin = resolve(process.argv[2] || "bin/magterm");
const rounds = Number(process.argv[3] || 3);
const idleSeconds = Number(process.argv[4] || 60);
const samples = Number(process.argv[5] || 30);
for (const [n, min, max] of [[rounds,1,20],[idleSeconds,1,600],[samples,1,200]]) assert(Number.isInteger(n)&&n>=min&&n<=max);
const version = execFileSync(bin, ["--version"], {encoding:"utf8"}).trim();
const sleep = ms => new Promise(r => setTimeout(r,ms));
const ms = () => performance.now();
const round = n => Math.round(n*100)/100;
const quantile = (a,q) => a.length ? round(a.slice().sort((a,b)=>a-b)[Math.ceil(q*a.length)-1]) : null;
const emit = data => console.log(JSON.stringify(data));
const freePort = async () => {
  const s=net.createServer();
  s.listen(0,"127.0.0.1"); await once(s,"listening");
  const port=s.address().port;
  await new Promise((res,rej)=>s.close(e=>e?rej(e):res()));
  return port;
};
const dirBytes = p => readdirSync(p,{withFileTypes:true}).reduce((n,e)=>{
  const f=join(p,e.name);
  return n+(e.isDirectory()?dirBytes(f):e.isFile()?statSync(f).size:0);
},0);
function proc(pid){
  const [time,rss]=execFileSync("/bin/ps",["-p",String(pid),"-o","time=,rss="],{encoding:"utf8"}).trim().split(/\s+/);
  return { cpuSeconds: time.split(":").reduce((n,v)=>60*n+Number(v),0), rssMiB:round(Number(rss)/1024) };
}
function fds(pid){
  try{
    return execFileSync("lsof",["-nP","-a","-p",String(pid),"-Ff"],{encoding:"utf8",stdio:["ignore","pipe","ignore"]}).split("\n").filter(l=>/^f\d+$/.test(l)).length;
  }catch{return null}
}
async function observe(pid,home,seconds){
  const disk=dirBytes(home),beforeFD=fds(pid),a=proc(pid),start=ms();
  await sleep(seconds*1000);
  const b=proc(pid),elapsed=(ms()-start)/1000;
  return { seconds:round(elapsed), cpuCorePercent:round((b.cpuSeconds-a.cpuSeconds)/elapsed*100), rssMiB:b.rssMiB, rssStartMiB:a.rssMiB, fdStart:beforeFD, fdEnd:fds(pid), stateBytesDelta:dirBytes(home)-disk };
}
async function measure(label,count,parallel,fn){
  let durations=[],failedDurations=[],failures=0,firstError=null;
  const start=ms();
  for(let i=0;i<count;i+=parallel){
    await Promise.all(Array.from({length:Math.min(count-i,parallel)},async(_,j)=>{
      const t=ms();
      try{await fn(i+j);durations.push(ms()-t)}
      catch(e){failures++;failedDurations.push(ms()-t);firstError??=e.message}
    }));
  }
  const elapsed=ms()-start;
  if(failures)process.exitCode=1;
  return {label,count,parallel,ok:durations.length,failures,firstError,p50Ms:quantile(durations,.5),p95Ms:quantile(durations,.95),p99Ms:quantile(durations,.99),failureP95Ms:quantile(failedDurations,.95),successRate:durations.length/count,wallMs:round(elapsed),successPerSecond:round(durations.length/elapsed*1000)};
}
emit({type:"environment",version,binaryBytes:statSync(bin).size,binarySHA256:createHash("sha256").update(readFileSync(bin)).digest("hex"),platform:platform(),arch:arch(),os:release(),cpu:cpus()[0]?.model,cores:cpus().length,memoryBytes:totalmem(),rounds,idleSeconds,samples,node:process.version,smoke:idleSeconds<60||rounds<3});

for(let iteration=1;iteration<=rounds;iteration++){
  const root=mkdtempSync(join(tmpdir(),"magterm-bench-"));
  const home=join(root,"ctrl"),ws=join(root,"ws"),userHome=join(root,"home");
  for(const d of [home,ws,userHome]) mkdirSync(d,{recursive:true,mode:0o700});
  const env={HOME:userHome,USER:process.env.USER||"benchmark",LOGNAME:process.env.LOGNAME||"benchmark",PATH:process.env.PATH||"/usr/bin:/bin:/usr/sbin",SHELL:"/bin/sh",LANG:"C",MAGTERM_HOME:home,TMPDIR:root,MAGTERM_NEARBY:"0"};
  const children=[];
  function start(program,args,extra={}){
    const p=spawn(program,args,{cwd:root,env:{...env,...extra},stdio:"ignore",detached:true});
    p.on("error",()=>{});
    children.push(p);
    return p;
  }
  async function health(url){
    for(let i=0;i<100;i++){
      try{if((await fetch(url+"/healthz",{signal:AbortSignal.timeout(500)})).ok)return}catch{}
      await sleep(80);
    }
    throw Error("fixture health timeout");
  }
  try{
    const ctrlPort=await freePort(),relayPort=await freePort();
    const base="http://127.0.0.1:"+ctrlPort,relay="http://127.0.0.1:"+relayPort;
    const ctrl=start(bin,["serve","--addr","127.0.0.1:"+ctrlPort]);
    await health(base);
    const token=readFileSync(join(home,"admin.token"),"utf8").trim();
    async function api(path,method="GET",body){
      const r=await fetch(base+"/api/v1"+path,{method,headers:{Authorization:"Bearer "+token,"Content-Type":"application/json"},body:body===undefined?undefined:JSON.stringify(body),signal:AbortSignal.timeout(25000)});
      const data=await r.json();
      if(!r.ok||data.is_error)throw Error(path+" rejected (HTTP "+r.status+")");
      return data;
    }
    const out=(type,data)=>emit({type,version,iteration,...data});
    await api("/workspaces","POST",{name:"bench",root:ws});
    const invoke=(tool,args)=>api("/tools/"+tool,"POST",args);
    const cmd=async(target,marker)=>{
      const args={argv:["/usr/bin/printf",marker],timeout_s:8,yield_ms:8000};
      if(target==="local")args.workspace="bench";else args.node=target;
      const r=await invoke("exec",args);
      const [header,...body]=String(r.text||"").split("\n");
      assert(/(?:^|\s)exit=0(?:\s|$)/.test(header)&&!/(?:^|\s)state=(?:failed|lost|running|starting|interrupted|cancelled|timed_out)(?:\s|$)/.test(header)&&body.join("\n").trim()===marker,"short exec did not return successful terminal output");
      return r;
    };
    await sleep(3000);
    out("idle",await observe(ctrl.pid,home,idleSeconds));
    out("workload",await measure("local-first",1,1,i=>cmd("local","BENCH_COLD_"+i)));
    for(let i=0;i<3;i++)await cmd("local","BENCH_WARMUP_"+i);
    for(const p of [1,16,64]){
      out("workload",await measure("local-exec",p===1?samples:Math.max(p,samples),p,i=>cmd("local","BENCH_"+p+"_"+i)));
    }
    out("workload",await measure("local-yield-io",Math.min(samples,5),1,async()=>{
      const r=await invoke("exec",{workspace:"bench",command:"sleep 0.3; printf BENCH_YIELD_OK",yield_ms:20,timeout_s:4});
      const id=r.text?.match(/\bjob=([a-f0-9]+)/)?.[1];
      assert(id&&/state=(starting|running)/.test(r.text),"missing yielded job");
      const reply=await invoke("io",{id,cursor:0,wait_ms:2000});
      const [header,...body]=String(reply.text||"").split("\n");
      assert(/\bstate=succeeded\b/.test(header)&&/\bexit=0\b/.test(header)&&body.join("\n").trim()==="BENCH_YIELD_OK","yielded terminal output missing");
    }));
    out("workload",await measure("local-pty",Math.min(samples,5),1,async()=>{
      const s=await invoke("session",{action:"open",workspace:"bench",pty:true});
      const id=s.text?.match(/session=([a-f0-9]+)/)?.[1];assert(id,"missing PTY session");
      try{
        const r=await invoke("session",{action:"exec",id,command:"printf '%s%s' BENCH_ PTY_OK",yield_ms:800});
        assert(r.text?.includes("BENCH_PTY_OK"),"PTY output missing");
      }finally{await invoke("session",{action:"close",id})}
    }));
    start(bin,["relay","--addr","127.0.0.1:"+relayPort]);await health(relay);
    await api("/relay-settings","PUT",{address:relay});
    for(const [name,key] of [["native","bundle"],["python","python_cmd"],["nodejs","node_cmd"]]){
      try{
        const invite=await api("/relay/join","POST",{name,label:name,default_cwd:ws});
        if(name==="native"){
          const epHome=join(root,"endpoint");mkdirSync(epHome,{mode:0o700});
          assert(invite.bundle?.startsWith("mtjoin1_"),"invalid fixture bundle");
          writeFileSync(join(epHome,"joined_relay.json"),Buffer.from(invite.bundle.slice(8),"base64url"),{mode:0o600});
          const epPort=await freePort();
          start(bin,["serve","--addr","127.0.0.1:"+epPort],{MAGTERM_HOME:epHome});
          await health("http://127.0.0.1:"+epPort);
        }else{
          assert(typeof invite[key]==="string","missing script fixture");
          start("/bin/sh",["-c",invite[key]]);
        }
        let view;
        for(let i=0;i<50;i++){
          view=(await api("/nodes")).find(n=>n.name===name);
          if(view?.online)break;
          await sleep(100);
        }
        assert(view?.online,"endpoint did not become online");
        out("path",{endpoint:name,transport:view.path?.transport||"unreported",connectMs:view.path?.connect_ms??null});
        out("workload",await measure(name+"-exec",samples,1,i=>cmd(name,"BENCH_REMOTE_"+i)));
        out("workload",await measure(name+"-exec",16,16,i=>cmd(name,"BENCH_PAR_"+i)));
        out("workload",await measure(name+"-probe",Math.min(samples,10),1,async()=>{
          const v=(await api("/nodes")).find(n=>n.name===name);
          assert(v?.online,"probe offline");
        }));
      }catch(e){out("fixture-error",{endpoint:name,error:e.message});process.exitCode=1}
      // Published older endpoints may unregister a host-global service on
      // DELETE/revocation. Never send uninstall or revoke to fixture binaries.
      // The outer finally owns their exact process groups and temporary home.
    }
    // Register an actual offline direct node in the isolated controller.
    // A missing-node or rejected registration is not an offline-path pass.
    const offlinePort=await freePort();
    const offlineURL="http://127.0.0.1:"+offlinePort;
    const added=await api("/nodes","POST",{name:"offline-bench",mode:"direct",url:offlineURL,token:"fixture-offline-token",default_cwd:ws});
    const registered=(await api("/nodes")).find(n=>n.name==="offline-bench");
    assert(added.name==="offline-bench"&&registered?.url===offlineURL&&registered.online===false,"offline fixture not registered and offline");
    out("workload",await measure("registered-offline-rejection",Math.min(samples,10),1,async()=>{
      const r=await fetch(base+"/api/v1/tools/exec",{method:"POST",headers:{Authorization:"Bearer "+token,"Content-Type":"application/json"},body:JSON.stringify({node:"offline-bench",command:"printf SHOULD_NOT_RUN",yield_ms:1000}),signal:AbortSignal.timeout(10000)});
      const data=await r.json();
      assert(!r.ok&&data.effect==="none"&&!/不存在|not found|未授权|denied/i.test(data.error||""),"offline rejection must be genuine pre-dispatch failure");
    }));
    out("offline",{registered:true,online:false});
    out("resource-after",{...proc(ctrl.pid),fd:fds(ctrl.pid),stateBytes:dirBytes(home)});
  }finally{
    for(const p of children.reverse())if(p.pid&&p.exitCode===null&&p.signalCode===null){try{process.kill(-p.pid,"SIGTERM")}catch{}}
    for(const p of children)if(p.exitCode===null&&p.signalCode===null)await Promise.race([once(p,"exit"),sleep(2000)]);
    for(const p of children)if(p.pid&&p.exitCode===null&&p.signalCode===null){try{process.kill(-p.pid,"SIGKILL")}catch{}}
    rmSync(root,{recursive:true,force:true,maxRetries:5,retryDelay:100});
  }
}
