import assert from "node:assert/strict";
import {spawn} from "node:child_process";
import {once} from "node:events";
import {mkdtempSync,mkdirSync,readFileSync,rmSync,existsSync} from "node:fs";
import {tmpdir} from "node:os";
import {join,resolve} from "node:path";
import net from "node:net";
const bin=resolve(process.argv[2]||"bin/magterm");
const root=mkdtempSync(join(tmpdir(),"magterm-instance-isolation-"));
const home=join(root,"home");mkdirSync(home);
const children=[];
const sleep=ms=>new Promise(r=>setTimeout(r,ms));
async function start(name){
 const dir=join(root,name);mkdirSync(dir);
 const sock=net.createServer();sock.listen(0,"127.0.0.1");await once(sock,"listening");
 const port=sock.address().port;await new Promise(r=>sock.close(r));
 const base="http://127.0.0.1:"+port;
 const p=spawn(bin,["serve","--addr","127.0.0.1:"+port],{cwd:root,env:{HOME:home,PATH:process.env.PATH,LANG:"C",MAGTERM_HOME:dir,MAGTERM_NEARBY:"0",TMPDIR:root},stdio:"ignore",detached:true});
 children.push(p);
 for(let i=0;i<100;i++){
  try{if((await fetch(base+"/healthz",{signal:AbortSignal.timeout(300)})).ok){
    const token=readFileSync(join(dir,"admin.token"),"utf8").trim();
    return {p,dir,base,token,api:async(path,body)=>{const r=await fetch(base+"/api/v1"+path,{method:"POST",headers:{Authorization:"Bearer "+token,"Content-Type":"application/json"},body:JSON.stringify(body),signal:AbortSignal.timeout(8000)});assert.ok(r.ok,"HTTP "+r.status);return r.json()}};
  }}catch{}
  await sleep(80);
 }
 throw Error("fixture failed to start: "+name);
}
try{
 const a=await start("controller"),b=await start("temporary-endpoint");
 await a.api("/workspaces",{name:"bench",root:root});
 const run=async()=>{const r=await a.api("/tools/exec",{workspace:"bench",command:"printf INSTANCE_A_OK",yield_ms:3000});assert.match(r.text,/exit=0/);assert.match(r.text,/INSTANCE_A_OK/)};
 await run();
 const noExit=await b.api("/agent/self-uninstall",{no_exit:true});
 assert.equal(noExit.mode,"unbind_only");
 const result=await b.api("/agent/self-uninstall",{});
 assert.equal(result.mode,"unbind_only","unowned instance must not unregister or purge");
 await sleep(700);
 assert.ok(existsSync(b.dir),"unowned store must be retained");
 assert.equal(b.p.exitCode,null);
 await run();
 console.log("PASS: two real isolated daemons; unowned uninstall returns unbind_only, both stores/processes retained, controller executes after request");
}finally{
 for(const p of children)if(p.pid&&p.exitCode===null&&p.signalCode===null){try{process.kill(-p.pid,"SIGTERM")}catch{}}
 for(const p of children)if(p.exitCode===null&&p.signalCode===null)await Promise.race([once(p,"exit"),sleep(2000)]);
 for(const p of children)if(p.pid&&p.exitCode===null&&p.signalCode===null){try{process.kill(-p.pid,"SIGKILL")}catch{}}
 rmSync(root,{recursive:true,force:true});
}
