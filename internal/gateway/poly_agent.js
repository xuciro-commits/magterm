const net=require("node:net"),tls=require("node:tls"),stream=require("node:stream"),crypto=require("node:crypto"),cp=require("node:child_process"),os=require("node:os");
const CFG=JSON.parse(process.env.MT_CFG),JOBS=new Map(),HOME=os.homedir()||"/tmp",SH=process.env.SHELL||"/bin/sh";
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
function startJob(a,pers){
 const id=crypto.randomBytes(12).toString("hex"),cwd=(a.cwd||HOME).replace(/^~(?=\/|$)/,HOME);
 const argv=a.argv||(a.command?[SH,"-lc",a.command]:[SH]);
 const p=cp.spawn(argv[0],argv.slice(1),{cwd,env:{...process.env,...(a.env||{})},detached:true});
 const j={id,persistent:pers,state:"running",buf:Buffer.alloc(0),code:null,proc:p,waiters:[]};
 const notify=()=>{for(const w of j.waiters.splice(0))w();};
 p.stdout.on("data",d=>{j.buf=Buffer.concat([j.buf,d]);notify();});
 p.stderr.on("data",d=>{j.buf=Buffer.concat([j.buf,d]);notify();});
 p.on("close",c=>{j.code=c??0;j.state=j.code===0?"succeeded":"failed";notify();});
 if(a.stdin)p.stdin.write(a.stdin);
 if(a.stdin_base64)p.stdin.write(Buffer.from(a.stdin_base64,"base64"));
 if(!pers&&!a.keep_stdin)p.stdin.end();
 JOBS.set(id,j);return j;
}
async function waitJob(j,cur,ms,settle=0){
 if(j.state==="running"&&j.buf.length<=cur)await new Promise(r=>{const t=setTimeout(r,ms);j.waiters.push(()=>{clearTimeout(t);r();});});
 if(settle>0&&j.state==="running")await new Promise(r=>setTimeout(r,settle));
 const ch=j.buf.subarray(cur,cur+262144),nxt=cur+ch.length;
 return[j.state,j.code,ch,nxt,j.buf.length>nxt];
}
async function handleTool(t,a){
 if(t==="exec"){
  const j=startJob(a,false),ms=Math.min(Number(a.yield_ms||a.wait_ms||15000),20000);
  if(j.state==="running")await new Promise(r=>{const tm=setTimeout(r,ms);const chk=()=>{if(j.state!=="running"){clearTimeout(tm);r();}else j.waiters.push(chk);};j.waiters.push(chk);});
  const out=j.buf.subarray(0,524288).toString("utf8");
  return j.state==="running"?{text:"state=running job="+j.id+" next_cursor="+j.buf.length+"\n"+out}:{text:"exit="+j.code+" job="+j.id+"\n"+out,is_error:j.code!==0};
 }
 if(t==="session"){
  const act=a.action||"open";
  if(act==="open"){const j=startJob(a,true);return{text:"session="+j.id+" state="+j.state};}
  if(act==="list")return{text:[...JOBS.values()].filter(x=>x.persistent&&x.state==="running").map(x=>"session="+x.id+" state="+x.state).join("\n")||"no active sessions"};
  const j=JOBS.get(a.id||"");if(!j)return{text:"session not found",is_error:true};
  if(act==="close"){try{process.kill(-j.proc.pid,"SIGTERM");}catch{}return{text:"session="+j.id+" closed"};}
  if(act==="exec"){const cur=j.buf.length;j.proc.stdin.write((a.command||"")+"\n");const[,,ch,nxt]=await waitJob(j,cur,Number(a.yield_ms||1500),60);return{text:"session="+j.id+" next_cursor="+nxt+"\n"+ch.toString("utf8")};}
  return{text:"session="+j.id+" ok"};
 }
 if(t==="io"){
  const j=JOBS.get(a.id||"");if(!j)return{text:"job not found",is_error:true};
  if(a.signal){try{process.kill(-j.proc.pid,a.signal);}catch{}}
  if(a.stdin)j.proc.stdin.write(a.stdin);
  if(a.eof)j.proc.stdin.end();
  const cur=Number(a.cursor||0),[st,ec,ch,nxt,more]=await waitJob(j,cur,Number(a.yield_ms||2000));
  return{text:"state="+st+" exit="+ec+" cursor="+cur+" next_cursor="+nxt+" more="+more+"\n"+ch.toString("utf8")};
 }
 return{text:[...JOBS.values()].map(x=>"id="+x.id+" state="+x.state).join("\n")||"no jobs"};
}
function serveStream(sid){
 dialUpgrade(CFG.gw,"/v2/bridge","magpiper-bridge",{"X-Magterm-Role":"endpoint","X-Magterm-Stream":sid,"X-Magpiper-Role":"endpoint","X-Magpiper-Stream":sid}).then(([raw,rest])=>{
  const dup=new stream.Duplex({read(){},write(c,e,cb){raw.write(c,e,cb);},final(cb){raw.end(cb);},destroy(err,cb){raw.destroy(err);cb(err);}});
  if(rest&&rest.length)dup.push(rest);
  raw.on("data",d=>dup.push(d));raw.on("end",()=>dup.push(null));raw.on("error",e=>dup.destroy(e));
  const ss=new tls.TLSSocket(dup,{isServer:true,cert:CFG.ec,key:CFG.ek,ca:[CFG.cp],requestCert:true,rejectUnauthorized:true});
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
   let out={status:"ok"};
   if(p==="/api/v1/runtime")out={hostname:os.hostname(),os:process.platform,arch:process.arch,cpus:os.cpus().length,shell:SH,version:"node-agent",max_active:32};
   else if(p==="/api/v1/workspaces")out=[{name:"remote",root:HOME}];
   else if(p.startsWith("/api/v1/tools/"))out=await handleTool(p.split("/").pop(),JSON.parse(body||"{}"));
   const pl=Buffer.from(JSON.stringify(out));
   ss.end("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nConnection: close\r\nContent-Length: "+pl.length+"\r\n\r\n"+pl);
  });
 }).catch(()=>{});
}
(async()=>{
 while(true){
  try{
   const compat=Boolean(CFG.ep);
   const[s,rest]=await dialUpgrade(CFG.gw,"/v2/agent",compat?"magpiper-agent":"magterm-agent",{});
   let buf=rest.toString(),stage=compat?1:0;
   if(compat)s.write(JSON.stringify({node_id:CFG.id,name:CFG.n,hostname:os.hostname(),os:process.platform,arch:process.arch,ep_pub:CFG.ep,ticket:CFG.t,proof_sig:CFG.k})+"\n");
   const hb=setInterval(()=>{try{s.write('{"type":"ping"}\n');}catch{}},20000);
   await new Promise((res)=>{
    const proc=()=>{
     let idx;
     while((idx=buf.indexOf("\n"))>=0){
      const ln=buf.slice(0,idx);buf=buf.slice(idx+1);if(!ln.trim())continue;
      const m=JSON.parse(ln);
      if(stage===0){stage=1;s.write(JSON.stringify({node_id:CFG.id,name:CFG.n,hostname:os.hostname(),os:process.platform,arch:process.arch,ticket:CFG.t,proof_sig:CFG.k})+"\n");}
      else if(stage===1){if(m.error)process.exit(1);stage=2;}
      else if(m.type==="revoke"){clearInterval(hb);s.destroy();process.exit(0);}
      else if(m.type==="open_stream")serveStream(m.stream_id);
     }
    };
    proc();s.on("data",d=>{buf+=d.toString();proc();});s.on("close",res);s.on("error",res);
   });
   clearInterval(hb);
  }catch{}
  await new Promise(r=>setTimeout(r,2000));
 }
})();
