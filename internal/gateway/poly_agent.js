const net=require("node:net"),tls=require("node:tls"),stream=require("node:stream"),crypto=require("node:crypto"),cp=require("node:child_process"),os=require("node:os"),fs=require("node:fs"),dgram=require("node:dgram");
const IS_WIN=process.platform==="win32",OS_NAME=IS_WIN?"windows":process.platform;
const CFG=JSON.parse(process.env.MT_CFG),JOBS=new Map(),REQUESTS=new Map(),HOME=os.homedir()||os.tmpdir()||"/tmp";
const SH=IS_WIN?"powershell.exe":(process.env.SHELL||(fs.existsSync("/bin/sh")?"/bin/sh":(process.env.PREFIX?process.env.PREFIX+"/bin/sh":"/system/bin/sh")));
function killJobProc(proc,sig){
 if(!proc?.pid)return;
 if(IS_WIN){try{cp.spawn("taskkill.exe",["/T","/F","/PID",String(proc.pid)],{windowsHide:true,stdio:"ignore"}).on("error",()=>{try{proc.kill();}catch{}});}catch{try{proc.kill();}catch{}}return;}
 try{process.kill(-proc.pid,sig||"SIGTERM");}catch{try{proc.kill(sig||"SIGTERM");}catch{}}
}
function dialUpgrade(uStr,path,proto,hdrs){
 return new Promise((res,rej)=>{
  const u=new URL(uStr.split("#")[0]),isTls=u.protocol==="https:"||u.protocol==="wss:",port=Number(u.port)||(isTls?443:80);
  const s=isTls?tls.connect({host:u.hostname,port,...(net.isIP(u.hostname)?{}:{servername:u.hostname}),rejectUnauthorized:!uStr.includes("#")}):net.connect({host:u.hostname,port});
  s.once("error",rej);
  s.once(isTls?"secureConnect":"connect",()=>{
   let r="GET "+path+" HTTP/1.1\r\nHost: "+u.host+"\r\nUpgrade: "+proto+"\r\nConnection: Upgrade\r\n";
   for(const[k,v]of Object.entries(hdrs||{}))r+=k+": "+v+"\r\n";
   s.write(r+"\r\n");
   let b=Buffer.alloc(0);
   const onD=c=>{b=Buffer.concat([b,c]);const i=b.indexOf("\r\n\r\n");if(i>=0){s.off("data",onD);if(!b.subarray(0,i).toString().includes(" 101 "))return rej(Error("bad upgrade"));res([s,b.subarray(i+4)]);}};
   s.on("data",onD);
  });
 });
}
function startError(msg){return Object.assign(Error(msg),{effect:"none"});}
function execTimeout(a,pers){
 if(pers||a.no_timeout)return 0;
 const n=a.timeout_s??(a.background||a.keep_stdin?0:600);
 if(!Number.isSafeInteger(n)||n<0||n>9223372036)throw startError("invalid timeout_s");
 return n;
}
function launchArgs(a,pers){
 const argv=a.argv??(IS_WIN?(a.command?[SH,"-NoLogo","-NoProfile","-NonInteractive","-Command",a.command]:pers?[SH,"-NoLogo","-NoProfile","-NoExit","-Command","-"]:null):(a.command?[SH,"-lc",a.command]:pers?[SH]:null));
 if(!Array.isArray(argv)||!argv.length||argv.some(x=>typeof x!=="string"||x.includes("\0"))||!argv[0]||(a.command&&a.argv))throw startError("invalid command or argv");
 const cwd=(a.cwd||HOME).replace(/^~(?=[\\/]|$)/,HOME);
 if(a.workspace&&a.workspace!=="remote")throw startError("workspace not found");
 if(a.stdin&&a.stdin_base64)throw startError("choose stdin or stdin_base64");
 let input=Buffer.from(a.stdin||"","utf8");
 if(a.stdin_base64){
  const b=a.stdin_base64;
  if(typeof b!=="string"||!(/^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/).test(b))throw startError("invalid stdin_base64");
  input=Buffer.from(b,"base64");
 }
 const env=a.env||{};
 if(typeof env!=="object"||Array.isArray(env)||Object.entries(env).some(([k,v])=>typeof v!=="string"||k.includes("\0")||v.includes("\0")))throw startError("invalid env");
 const timeout=execTimeout(a,pers);
 const fingerprint=crypto.createHash("sha256").update(JSON.stringify([pers,a.workspace||"remote",a.command||"",a.argv??null,argv,cwd,Object.entries(env).sort(),input.toString("base64"),!!a.keep_stdin,!!a.pty,timeout,a.cols??null,a.rows??null])).digest("hex");
 return {argv,cwd,input,env,fingerprint,timeout};
}
function startOnce(a,pers,actor){
 const raw=a.request_id??"";
 if(typeof raw!=="string")throw startError("invalid request_id");
 const key=raw.trim();
 if(Buffer.byteLength(key)>128||Array.from(key).some(c=>c.charCodeAt(0)<32||c.charCodeAt(0)===127))throw startError("invalid request_id");
 const rid=key?actor+"|"+key:"";let launch;try{launch=launchArgs(a,pers);}catch(e){throw startError(e.message);}
 if(rid&&REQUESTS.has(rid)){
  const old=REQUESTS.get(rid);
  if(old.fingerprint!==launch.fingerprint)throw startError("request_id reused with different launch intent");
  return old.job;
 }
 const j=startJob(a,pers,launch);j.actor=actor;
 if(rid)REQUESTS.set(rid,{fingerprint:launch.fingerprint,job:j});
 return j;
}
class OutputBuffer{
 constructor(){this.chunks=[];this.length=0;}
 append(data){this.chunks.push({start:this.length,data});this.length+=data.length;}
 subarray(start,end){
  start=Math.max(0,Math.min(start,this.length));end=Math.max(start,Math.min(end,this.length));
  const out=Buffer.allocUnsafe(end-start);
  let lo=0,hi=this.chunks.length;
  while(lo<hi){const m=(lo+hi)>>1,c=this.chunks[m];if(c.start+c.data.length<=start)lo=m+1;else hi=m;}
  for(let i=lo;i<this.chunks.length;i++){const c=this.chunks[i];if(c.start>=end)break;
   const from=Math.max(start,c.start),to=Math.min(end,c.start+c.data.length);
   c.data.copy(out,from-start,from-c.start,to-c.start);
  }
  return out;
 }
}
function waitChange(j,ms){
 return new Promise(resolve=>{
  let timer;const done=()=>{clearTimeout(timer);j.waiters.delete(done);resolve();};
  j.waiters.add(done);timer=setTimeout(done,Math.max(0,ms));
 });
}
function waitBudget(a,def){const n=Number(a.yield_ms??a.wait_ms??def);if(!Number.isFinite(n)||n<0)throw startError("invalid wait");return Math.min(n,15000);}
function readCursor(a){const n=Number(a.cursor??0);if(!Number.isSafeInteger(n)||n<0)throw startError("invalid cursor");return n;}
function startJob(a,pers,launch){
 const id=crypto.randomBytes(12).toString("hex"),{cwd,argv,input,env,timeout}=launch;
 let p;
 try{p=cp.spawn(argv[0],argv.slice(1),{cwd,env:{...process.env,...env},detached:!IS_WIN,windowsHide:true});}catch(e){throw startError(e.message);}
 const j={id,persistent:pers,state:"running",buf:new OutputBuffer(),code:null,proc:p,waiters:new Set()};
 const notify=()=>{for(const w of [...j.waiters])w();};
 let timer, timedOut=false;
 const deadline=performance.now()+timeout*1000;
 function arm(){timer=setTimeout(()=>{if(j.state!=="running"||p.exitCode!==null||p.signalCode!==null)return;const left=deadline-performance.now();if(left>0){arm();return;}timedOut=true;killJobProc(p,"SIGKILL");},Math.min(2147483647,Math.max(1,deadline-performance.now()))); }
 if(timeout>0)arm();
 p.stdout.on("data",d=>{j.buf.append(d);notify();});
 p.stderr.on("data",d=>{j.buf.append(d);notify();});
 p.on("error",e=>{clearTimeout(timer);j.error=e.message;j.effect=p.pid?"unknown":"none";j.state="failed";notify();});
 p.stdin.on("error",()=>{});
 p.on("close",c=>{clearTimeout(timer);j.code=c??-1;j.state=timedOut?"timed_out":c===0&&!j.error?"succeeded":"failed";if(j.state!=="succeeded"&&!j.effect)j.effect="unknown";notify();});
 JOBS.set(id,j);
 if(input.length)p.stdin.write(input);
 if(!pers&&!a.keep_stdin)p.stdin.end();
 return j;
}
async function waitJob(j,cur,ms,settle=0){
 const end=performance.now()+ms;
 while(j.state==="running"&&j.buf.length<=cur&&performance.now()<end)await waitChange(j,end-performance.now());
 if(settle>0&&j.state==="running"&&performance.now()<end)await new Promise(r=>setTimeout(r,Math.min(settle,end-performance.now())));
 cur=Math.min(cur,j.buf.length);
 const ch=j.buf.subarray(cur,cur+262144),nxt=cur+ch.length;
 return[j.state,j.code,ch,nxt,j.buf.length>nxt,cur];
}
async function handleTool(t,a,actor="owner",allowPTY=true){
 if(!allowPTY&&(a.pty||(t==="session"&&(a.action||"open")==="open"&&(a.pty??true))))throw startError("PTY denied");
 if(!["exec","session","io","jobs"].includes(t))throw startError("unknown tool");
 if(t==="exec"){
  const ms=a.background?0:waitBudget(a,15000),j=startOnce(a,false,actor),end=performance.now()+ms;
  while(j.state==="running"&&performance.now()<end)await waitChange(j,end-performance.now());
  const raw=j.buf.subarray(0,524288),out=raw.toString("utf8"),tail=" next_cursor="+raw.length+" more="+(j.buf.length>raw.length)+"\n"+out;
  return j.state==="running"?{text:"state=running job="+j.id+tail}:{text:"exit="+j.code+" state="+j.state+" job="+j.id+tail,is_error:j.state!=="succeeded",process_exit:j.code,...(j.state!=="succeeded"?{effect:j.effect||"unknown"}:{})};
 }
 if(t==="session"){
  const act=a.action||"open";
  if(act==="open"){const j=startOnce(a,true,actor);return{text:"session="+j.id+" state="+j.state};}
  if(act==="list")return{text:[...JOBS.values()].filter(x=>(actor==="owner"||x.actor===actor)&&x.persistent&&x.state==="running").map(x=>"session="+x.id+" state="+x.state).join("\n")||"no active sessions"};
  const j=JOBS.get(a.id||"");if(!j||(actor!=="owner"&&j.actor!==actor))return{text:"session not found",is_error:true,effect:"none"};
  if(act==="close"){killJobProc(j.proc,"SIGTERM");return{text:"session="+j.id+" closed"};}
  if(act==="exec"){const budget=waitBudget(a,1500),cur=j.buf.length;j.proc.stdin.write((a.command||"")+"\n");const[,,ch,nxt]=await waitJob(j,cur,budget,60);return{text:"session="+j.id+" next_cursor="+nxt+"\n"+ch.toString("utf8")};}
  return{text:"session="+j.id+" ok"};
 }
 if(t==="io"){
  const j=JOBS.get(a.id||"");if(!j||(actor!=="owner"&&j.actor!==actor))return{text:"job not found",is_error:true,effect:"none"};
  if(a.stream==="status"){
   if(a.cursor!=null||a.encoding||a.stdin||a.stdin_base64||a.eof||a.signal)throw startError("io stream=status is read-only; omit cursor, encoding, stdin and signal");
   const end=performance.now()+waitBudget(a,0);
   while(j.state==="running"&&performance.now()<end)await waitChange(j,end-performance.now());
   return{text:"state="+j.state+(j.code!=null?" exit="+j.code:"")+" id="+j.id+" output=not_read",effect:"none",process_exit:j.code};
  }
  const cursor=readCursor(a),budget=waitBudget(a,2000);
  if(a.signal){killJobProc(j.proc,a.signal);}
  if(a.stdin)j.proc.stdin.write(a.stdin);
  if(a.eof)j.proc.stdin.end();
  const [st,ec,ch,nxt,more,cur]=await waitJob(j,cursor,budget);
  return{text:"state="+st+" exit="+ec+" cursor="+cur+" next_cursor="+nxt+" more="+more+"\n"+ch.toString("utf8"),process_exit:ec};
 }
 const state=String(a.state||"").trim().toLowerCase();
 if(!["","*","all","active","starting","running","waiting_for_human","succeeded","failed","cancelled","timed_out","lost","interrupted"].includes(state))throw startError("invalid jobs state");
 const limit=Number.isInteger(a.limit)&&a.limit>0&&a.limit<=100?a.limit:30;
 return{text:[...JOBS.values()].reverse().filter(x=>(actor==="owner"||x.actor===actor)&&(["","*","all"].includes(state)||state===x.state||state==="active"&&["starting","running","waiting_for_human"].includes(x.state))).slice(0,limit).map(x=>"id="+x.id+" state="+x.state).join("\n")||"no matching jobs"};
}
function serveStream(sid){
 dialUpgrade(CFG.gw,"/v2/bridge","magpiper-bridge",{"X-Magterm-Role":"endpoint","X-Magterm-Stream":sid,"X-Magpiper-Role":"endpoint","X-Magpiper-Stream":sid}).then(([raw,rest])=>{
  const dup=new stream.Duplex({read(){},write(c,e,cb){raw.write(c,e,cb);},final(cb){raw.end(cb);},destroy(err,cb){raw.destroy(err);cb(err);}});
  if(rest&&rest.length)dup.push(rest);
  raw.on("data",d=>dup.push(d));raw.on("end",()=>dup.push(null));raw.on("error",e=>dup.destroy(e));
  const ss=new tls.TLSSocket(dup,{isServer:true,...TLS_OPTIONS});
  serveHTTP(ss);
 }).catch(()=>{});
}
const TLS_OPTIONS={cert:CFG.ec,key:CFG.ek,ca:[CFG.cp],requestCert:true,rejectUnauthorized:true};
function serveHTTP(ss){
  ss.on("error",()=>ss.destroy());
  let b=Buffer.alloc(0),handled=false,authed=false;
  ss.on("data",async c=>{
   if(!authed){
    const peer=ss.getPeerCertificate(true);
    if(!peer?.raw||"fp_"+crypto.createHash("sha256").update(peer.raw).digest("hex")!==CFG.cf){ss.destroy();return;}
    authed=true;
   }
   if(handled)return;
   b=Buffer.concat([b,c]);const i=b.indexOf("\r\n\r\n");if(i<0)return;
   const hd=b.subarray(0,i).toString(),lines=hd.split("\r\n"),[,pPath]=lines[0].split(" ");
   const m=hd.match(/content-length:\s*(\d+)/i),cl=m?Number(m[1]):0;
   if(b.length<i+4+cl)return;
   handled=true;
   const body=b.subarray(i+4,i+4+cl).toString(),p=pPath.split("?")[0];
   if(p.startsWith("/api/v1/preview-stream/")){
    if(pPath.includes("?")){ss.end("HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n");return;}
    const part=p.split("/").pop(),port=Number(part);
    if(!/^\d+$/.test(part)||port<1||port>65535||!/^upgrade:\s*magterm-port\s*$/im.test(hd)){ss.destroy();return;}
    let connected=false;
    const target=net.connect({host:"127.0.0.1",port});
    target.setTimeout(5000,()=>target.destroy());
    target.once("connect",()=>{
     connected=true;target.setTimeout(0);
     ss.write("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: magterm-port\r\n\r\n");
     const extra=b.subarray(i+4+cl);if(extra.length)target.write(extra);
     ss.pipe(target);target.pipe(ss);
    });
    target.on("error",()=>{if(!connected)ss.end("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n");else ss.destroy();});
    target.on("close",()=>{if(!ss.destroyed)ss.end();});ss.on("close",()=>target.destroy());
    return;
   }
   let out={status:"ok"};
   if(p==="/api/v1/runtime")out={hostname:os.hostname(),os:OS_NAME,arch:process.arch,cpus:os.cpus().length,shell:SH,version:"node-agent",max_active:32};
   else if(p==="/api/v1/workspaces")out=[{name:"remote",root:HOME}];
   else if(p.startsWith("/api/v1/tools/")||p.startsWith("/api/v1/delegated-tools/")){
    let args;
    try{args=JSON.parse(body||"{}");}catch(e){out={text:"invalid request",is_error:true,effect:"none"};}
    if(args!==undefined)try{
     let actor="owner",pty=true;
     if(p.startsWith("/api/v1/delegated-tools/")){
      actor=hd.match(/(?:^|\r\n)x-magterm-execution-actor:\s*(delegate-[0-9a-f]{64})\s*(?:\r\n|$)/i)?.[1];
      const flag=hd.match(/(?:^|\r\n)x-magterm-execution-pty:\s*([01])\s*(?:\r\n|$)/i)?.[1];
      if(!actor||flag===undefined)throw startError("invalid execution delegation");
      pty=flag==="1";
     }
     out=await handleTool(p.split("/").pop(),args,actor,pty);
    }catch(e){out={text:String(e.message),is_error:true,effect:e.effect||"unknown"};}
   }
   const pl=Buffer.from(JSON.stringify(out));
   ss.end("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nConnection: close\r\nContent-Length: "+pl.length+"\r\n\r\n"+pl);
  });
}
function localIPs(){
 const privateIP=a=>{const p=a.split(".").map(Number);return p[0]===10||p[0]===192&&p[1]===168||p[0]===172&&p[1]>=16&&p[1]<=31||p[0]===100&&p[1]>=64&&p[1]<=127;};
 return [...new Set(Object.values(os.networkInterfaces()).flat().filter(a=>a&&(a.family==="IPv4"||a.family===4)&&!a.internal&&privateIP(a.address)).map(a=>a.address))].sort();
}
function signedHint(addresses){
 const payload="mt-direct-v1\n"+CFG.id+"\n"+addresses.join("\n");
 return {addresses,cert:new crypto.X509Certificate(CFG.ec).raw.toString("base64"),signature:crypto.sign("sha256",Buffer.from(payload),CFG.ek).toString("hex")};
}
function nearbyResponder(port,initial){
 const group="224.0.0.251",sock=dgram.createSocket({type:"udp4",reuseAddr:true});
 const question=Buffer.concat([...(CFG.id+"._magterm._tcp.local").split(".").map(p=>Buffer.concat([Buffer.from([p.length]),Buffer.from(p)])),Buffer.from([0,0,16,0,1])]);
 let hint=initial,joined=new Set(),timer,closed=false;
 const stop=()=>{if(closed)return;closed=true;clearInterval(timer);try{sock.close();}catch{}};
 const refresh=()=>{
  const ips=new Set(localIPs());
  for(const ip of joined)if(!ips.has(ip)){try{sock.dropMembership(group,ip);}catch{}joined.delete(ip);}
  for(const ip of ips)if(!joined.has(ip)){try{sock.addMembership(group,ip);joined.add(ip);}catch{}}
  const addresses=[...joined].sort().slice(0,16).map(a=>a+":"+port);
  if(!addresses.length)hint=null;
  else if(!hint||hint.addresses.join(",")!==addresses.join(","))hint=signedHint(addresses);
 };
 sock.on("error",stop);
 sock.on("message",(b,src)=>{
  if(closed||!hint||src.port===5353||b.length!==12+question.length||!b.subarray(2,12).equals(Buffer.from([0,0,0,1,0,0,0,0,0,0]))||!b.subarray(12).equals(question))return;
  const p=src.address.split(".").map(Number);
  if(!(p[0]===10||p[0]===192&&p[1]===168||p[0]===172&&p[1]>=16&&p[1]<=31||p[0]===100&&p[1]>=64&&p[1]<=127))return;
  const raw=Buffer.from(JSON.stringify(hint)),parts=[];
  for(let i=0,j=0;i<raw.length;i+=230,j++){const item=Buffer.concat([Buffer.from("c"+j+"="),raw.subarray(i,i+230)]);parts.push(Buffer.from([item.length]),item);}
  const txt=Buffer.concat(parts),head=Buffer.from([b[0],b[1],0x84,0,0,1,0,1,0,0,0,0]),rr=Buffer.alloc(12);
  rr.writeUInt16BE(0xc00c,0);rr.writeUInt16BE(16,2);rr.writeUInt16BE(1,4);rr.writeUInt32BE(5,6);rr.writeUInt16BE(txt.length,10);
  const answer=Buffer.concat([head,question,rr,txt]);if(answer.length<=1400)sock.send(answer,src.port,src.address,()=>{});
 });
 sock.bind(5353,()=>{if(closed)return;try{refresh();timer=setInterval(()=>{try{refresh();}catch{stop();}},2000);}catch{stop();}});
 return stop;
}
async function directListener(){
 const sockets=new Set();let stopNearby=()=>{};
 const server=tls.createServer({...TLS_OPTIONS,handshakeTimeout:3000},ss=>serveHTTP(ss));
 server.on("connection",s=>{
  if(sockets.size>=32){s.destroy();return;}
  sockets.add(s);s.on("close",()=>sockets.delete(s));
 });
 server.on("tlsClientError",(_,s)=>s.destroy());
 const stop=()=>{stopNearby();server.close();for(const s of sockets)s.destroy();};
 try{
  await new Promise((ok,fail)=>{server.once("error",fail);server.listen(0,"0.0.0.0",ok);});
  const port=server.address().port;
  const addresses=localIPs().slice(0,16).map(a=>a+":"+port);
  if(!addresses.length){stop();return {stop:()=>{}};}
  const candidates=signedHint(addresses);
  if((process.env.MAGTERM_NEARBY??CFG.nearby??"0")==="1")stopNearby=nearbyResponder(port,candidates);
  return {candidates,stop};
 }catch{stop();return {stop:()=>{}};}
}

(async()=>{
 while(true){
  let direct;
  try{
   const compat=Boolean(CFG.ep);
   const[s,rest]=await dialUpgrade(CFG.gw,"/v2/agent",compat?"magpiper-agent":"magterm-agent",{});
   direct=await directListener();
   s.setTimeout(65000,()=>s.destroy());
   let buf=rest.toString(),stage=compat?1:0;
   const reg={node_id:CFG.id,name:CFG.n,hostname:os.hostname(),os:OS_NAME,arch:process.arch,ep_pub:CFG.ep,ticket:CFG.t,proof_sig:CFG.k,candidates:direct.candidates};
   if(compat)s.write(JSON.stringify(reg)+"\n");
   const hb=setInterval(()=>{try{s.write('{"type":"ping"}\n');}catch{}},20000);
   await new Promise((res)=>{
    const proc=()=>{
     let idx;
     while((idx=buf.indexOf("\n"))>=0){
      const ln=buf.slice(0,idx);buf=buf.slice(idx+1);if(!ln.trim())continue;
      const m=JSON.parse(ln);
      if(stage===0){stage=1;s.write(JSON.stringify(reg)+"\n");}
      else if(stage===1){if(m.error)process.exit(1);stage=2;}
      else if(m.type==="revoke"){clearInterval(hb);s.destroy();process.exit(0);}
      else if(m.type==="open_stream")serveStream(m.stream_id);
     }
    };
    proc();s.on("data",d=>{buf+=d.toString();proc();});s.on("close",res);s.on("error",res);
   });
   clearInterval(hb);
  }catch{}finally{direct?.stop();}
  await new Promise(r=>setTimeout(r,2000));
 }
})();
