magterm.plugin("routing", ctx => {
  const NS = "http://www.w3.org/2000/svg", { el, button, row } = ctx.ui;
  const svg = (tag, attrs={}) => { const n=document.createElementNS(NS,tag); for(const [k,v] of Object.entries(attrs)) n.setAttribute(k,v); return n; };
  const COLORS=["#5291f1","#34ae91","#c58a45","#9676d8","#cf6e9f"];
  const color = name => COLORS[[...name].reduce((a,c)=>(a+c.charCodeAt(0))>>>0,0)%COLORS.length];
  const status = r => ({received:"已接收",routed:"已选择节点",returned:"调用已返回",failed:"调用失败"}[r.phase] || r.phase);
  const key = r=>r.id+":"+r.started;
  let main,stage,agents,terminals,hub,carriers,gateways,wires,sky,ledger,summary,indicator,clock;
  let visible=false, timer=0, raf=0, generation=0, previous=new Map(), flights=new Map(), waiting=new Map(), roster="";
  const outbound=new Set();
  let rtLast=null,ledgerHovered=false,pendingActivity=null,actorTabsSig='';const rtFilter={q:'',st:'all',actor:'all'},groupOrder=[],rtAuto=new Set(),rtPins=new Set((()=>{try{return JSON.parse(localStorage.getItem('magterm.routing.pins')||'[]');}catch{return [];}})());
  const rtSavePins=()=>{try{localStorage.setItem('magterm.routing.pins',JSON.stringify([...rtPins]));}catch{}};
  const arrivals=new Map();
  let seeded=false, busy=0, connectionSnapshot=null, delivery, ledgerKey="", wireKey="", layoutObserver=null;
  const MAX_FLIGHTS=24;
  const MAX_WAITING=32;
  const motion=()=>!matchMedia("(prefers-reduced-motion: reduce)").matches;
  const shown=()=>visible && main && !main.hidden && !document.hidden;
  const stopFlight=()=>{ if(raf) cancelAnimationFrame(raf); raf=0; flights.clear(); waiting.clear(); outbound.clear(); arrivals.clear(); sky?.replaceChildren(); };
  function cards(rows) {
    const prioritized=[...rows].sort((a,b)=>Number(!b.ended)-Number(!a.ended)||b.id-a.id);
    const live=[...flights.values()].map(f=>f.r);
    const ordered=[...live,...prioritized];
    const stable=(col,values)=>{
      const desired=[...new Set(values)].slice(0,4);
      const existing=[...col.children].map(n=>n.dataset.name).filter(n=>desired.includes(n));
      return [...existing,...desired.filter(n=>!existing.includes(n))];
    };
    const left=stable(agents,ordered.map(r=>r.actor));
    const right=stable(terminals,ordered.filter(r=>r.routed).map(r=>r.node));
    const mid1=stable(carriers,ordered.flatMap(r=>(r.hops||[]).filter(h=>h==="中继"||h==="SSH 隧道")));
    const mid2=stable(gateways,ordered.flatMap(r=>(r.hops||[]).filter(h=>h!=="中继"&&h!=="SSH 隧道")));
    const next=JSON.stringify([left,right,mid1,mid2]); if(next===roster) return;
    roster=next;
    function card(name,kind) {
      const n=el("div","rt-node rt-"+kind); n.dataset.name=name;
      if(kind==="src") { const dot=el("i","rt-agent-dot"); dot.style.background=color(name); n.append(dot); }
      else n.append(el("span","rt-terminal-icon","⌘"));
      n.append(el("b","",name),el("small","",kind==="src"?"AI 软件":kind==="carrier"?"加密中转":kind==="gateway"?"异地总管":name==="local"?"这台电脑":"远端电脑")); return n;
    }
    function syncCards(col,names,kind,empty){
      const existing=new Map([...col.children].map(n=>[n.dataset.name,n]));
      const next=names.map(n=>existing.get(n)||card(n,kind));
      if(!next.length&&empty)next.push(el("span","rt-empty",empty));
      col.replaceChildren(...next);
    }
    syncCards(agents,left,"src","暂无调用");
    syncCards(terminals,right,"dst","暂无已选择节点");
    syncCards(carriers,mid1,"carrier");
    syncCards(gateways,mid2,"gateway");
    carriers.hidden=!mid1.length;gateways.hidden=!mid2.length;
    stage.classList.toggle("has-carrier",!!mid1.length);stage.classList.toggle("has-gateway",!!mid2.length);
    wireKey="";relayout();
  }
  function find(col,name){return [...col.children].find(n=>n.dataset.name===name);}
  function edge(n,side){
    if(!n)return null; const b=n.getBoundingClientRect(),s=stage.getBoundingClientRect();
    return {x:(side==="left"?b.left:b.right)-s.left,y:(b.top+b.bottom)/2-s.top};
  }
  function curve(a,b){const dx=(b.x-a.x)*.5;return `M${a.x} ${a.y} C${a.x+dx} ${a.y} ${b.x-dx} ${b.y} ${b.x} ${b.y}`;}
  function drawWires(){
    if(!shown())return;
    const paths=[];
    for(const n of agents.children){const a=edge(n,"right"),b=edge(hub,"left");if(n.dataset.name&&a&&b) paths.push(curve(a,b));}
    const seen=new Set();
    for(const r of previous.values()){
      if(!r.routed)continue;
      const chain=routeNodes(r);
      if(!chain)continue;
      for(let i=0;i<chain.length-1;i++){
        const k=[chain[i].dataset.name||"@root",chain[i+1].dataset.name||"@root"].join("\u0000");if(seen.has(k))continue;seen.add(k);
        const a=edge(chain[i],"right"),b=edge(chain[i+1],"left");
        if(a&&b)paths.push(curve(a,b));
      }
    }
    const k=paths.join("|");if(k!==wireKey){wireKey=k;wires.replaceChildren(...paths.map(d=>svg("path",{d})));}
  }
  function routeNodes(r){
    const hops=(r.hops||[]).map(h=>find(carriers,h)||find(gateways,h));
    const end=find(terminals,r.node);
    const chain=[hub,...hops,end];return chain.every(Boolean)?chain:null;
  }
  function routeGeometry(r,through,fromHub=false){
    const src=find(agents,r.actor),chain=through?routeNodes(r):[hub];
    if(!src||!chain)return null;
    const points=fromHub?chain:[src,...chain];let d="";
    if(points.length<2)return null;
    for(let i=0;i<points.length-1;i++){
      const a=edge(points[i],"right"),b=edge(points[i+1],"left");
      if(i>0){
        const l=edge(points[i],"left"),top=points[i].getBoundingClientRect().top-stage.getBoundingClientRect().top-8;
        d+=` C${l.x} ${top} ${a.x} ${top} ${a.x} ${a.y}`;
      }
      d+=(i===0?curve(a,b):" "+curve(a,b).replace(/^M[^C]+/,""));
    }
    return d;
  }
  function pose(f,t){
    const len=f.length, pos=f.back?1-t:t, at=x=>f.path.getPointAtLength(Math.max(0,Math.min(len,x)));
    const d=6+pos*Math.max(0,len-12), pt=at(d), a=at(d-3),b=at(d+3),vx=(b.x-a.x)*(f.back?-1:1),vy=(b.y-a.y)*(f.back?-1:1);
    const bank=Math.max(-24,Math.min(24,Math.atan2(vy,Math.abs(vx))*180/Math.PI));
    f.dot.setAttribute("cx",pt.x);f.dot.setAttribute("cy",pt.y);
    f.bird.setAttribute("transform",`translate(${pt.x.toFixed(1)} ${pt.y.toFixed(1)}) scale(${vx<0?-1:1} 1) rotate(${bank.toFixed(1)})`);
  }
  function relayout(){
    if(!shown())return;
    drawWires();
    for(const f of flights.values()){
      const d=routeGeometry(f.r,f.through,f.fromHub);
      if(d&&d!==f.geometry){f.geometry=d;f.path.setAttribute("d",d);f.length=f.path.getTotalLength();}
    }
    for(const [k,{dot,r}] of waiting){
      const p=edge(find(terminals,r.node),"left");if(p){dot.setAttribute("cx",p.x-6);dot.setAttribute("cy",p.y);}else clearWait(k);
    }
  }
  function carrier(){
    const b=svg("g",{class:"rt-flier"});
    const lift=svg("g",{class:"rt-lift"});
    const mark=svg("g",{transform:"scale(.64) translate(-62 -31)",fill:"currentColor"});
    for(const part of ["far","tail","body","near"]){
      const group=svg("g",{class:part==="near"||part==="far"?"wing "+part:"tern-"+part});
      group.append(svg("use",{href:"/favicon.svg#tern-"+part,fill:"currentColor"}));
      mark.append(group);
    }
    lift.append(mark);b.append(lift);
    return b;
  }
  function clearWait(k){const w=waiting.get(k);w?.dot.remove();waiting.delete(k);}
  function hold(r){
    if(r.ended || !r.routed)return;
    const k=key(r), n=find(terminals,r.node),p=edge(n,"left");if(!p)return;
    if(waiting.has(k)||waiting.size>=MAX_WAITING)return;
    const dot=svg("circle",{class:"pkt held",r:4.5,cx:p.x-6,cy:p.y});dot.style.setProperty("--agent",color(r.actor));sky.append(dot);waiting.set(k,{dot,r});
  }
  function animate(r,back,through,onEnd,fromHub=false){
    const geometry=routeGeometry(r,through,fromHub);
    if(!geometry||!motion()||flights.size>=MAX_FLIGHTS){onEnd?.();return;}
    const path=svg("path",{d:geometry,visibility:"hidden",fill:"none"});sky.append(path);
    const dot=svg("circle",{r:4.5,class:"pkt"+(back?" back":"")+(r.phase==="failed"?" err":"")});
    dot.style.setProperty("--agent",color(r.actor));const bird=carrier();sky.append(bird,dot);
    const length=path.getTotalLength();
    const f={r,back,through,fromHub,path,geometry,length,dot,bird,t0:performance.now(),ms:Math.max(through?720:440,Math.min(2100,length*2.15)),onEnd};
    flights.set(f,f);pose(f,0);if(!raf)raf=requestAnimationFrame(frame);
  }
  function frame(ts){
    raf=0;if(!shown()){stopFlight();return;}
    for(const f of flights.values()){
      const t=Math.max(0,Math.min(1,(ts-f.t0)/f.ms));
      pose(f,(1-Math.cos(Math.PI*t))/2);
      if(t>=1){flights.delete(f);f.path.remove();f.dot.remove();f.bird.remove();f.onEnd?.();}
    }
    if(flights.size&&!raf)raf=requestAnimationFrame(frame);
  }
  function arrive(r,through){
    const k=key(r);outbound.delete(k);arrivals.set(k,through?"terminal":"hub");
    const latest=previous.get(k)||r;
    if(!through&&latest.routed){
      outbound.add(k);animate(latest,false,true,()=>arrive(latest,true),true);return;
    }
    if(latest.ended){clearWait(k);arrivals.delete(k);animate(latest,true,latest.routed);}
    else if(latest.routed)hold(latest);
  }
  function play(r,old){
    const k=key(r);
    if(!old){outbound.add(k);animate(r,false,r.routed,()=>arrive(r,r.routed));return;}
    if(outbound.has(k))return;
    if(!old.routed&&r.routed&&arrivals.get(k)==="hub"){
      outbound.add(k);animate(r,false,true,()=>arrive(r,true),true);return;
    }
    if(!old.ended&&r.ended){clearWait(k);arrivals.delete(k);animate(r,true,r.routed);}
    else if(r.routed&&!r.ended)hold(r);
  }
  function render(rows){
    const next=new Map(rows.map(r=>[key(r),r]));
    const previousForRender = previous;
    previous = next;
    cards(rows);drawWires();
    summary.textContent="最近 "+rows.length+" 次调用 · "+rows.filter(r=>!r.ended).length+" 次等待返回";
    clock.textContent=new Date().toLocaleTimeString("zh-CN");
    if(delivery){
      const fresh=connectionSnapshot&&Date.now()-connectionSnapshot.received<15000&&!connectionSnapshot.data.tunnel_error;
      const ts=fresh?connectionSnapshot.data.tunnels:[];
      delivery.textContent=ts.length? "官方隧道累计交付 "+ts.reduce((n,t)=>n+(t.evidence?.delivered||0),0)+" 次 · 终止失败 "+ts.reduce((n,t)=>n+(t.evidence?.delivery_failures||0),0)+" 次（不与单次动画强行关联）": "隧道交付：暂无新鲜统计";
    }
    if(!seeded){for(const r of rows)if(!r.ended){arrivals.set(key(r),r.routed?"terminal":"hub");hold(r)}seeded=true;}
    else for(const r of rows) {
      const old=previousForRender.get(key(r));if(!old||old.phase!==r.phase)play(r,old);
    }
    for(const [k] of waiting)if(!next.has(k)||next.get(k).ended)clearWait(k);
    for(const r of rows)if(!r.ended&&arrivals.get(key(r))==="terminal")hold(r);
    for(const [k] of arrivals)if(!next.has(k))arrivals.delete(k);
    previous=next;
  }
  let activitySeeded=false;
  const groupMembership=new Map();
  const openKeys=new Set(), detailsCache=new Map(), outputCache=new Map(), outputFlights=new Map(), liveReaders=new Map();
  const remoteJobCache=new Map(), remoteJobFlights=new Map(), remoteJobAt=new Map(), remoteJobErr=new Map();
  const REMOTE_CACHE_MAX=200;
  function evictRemoteKey(key){remoteJobCache.delete(key);remoteJobAt.delete(key);remoteJobErr.delete(key);}
  function touchRemoteAt(key, now){
    remoteJobAt.delete(key);
    remoteJobAt.set(key, now);
    while(remoteJobAt.size>REMOTE_CACHE_MAX)evictRemoteKey(remoteJobAt.keys().next().value);
  }
  function putRemoteCache(key, norm){
    const hadErr=remoteJobErr.has(key);
    touchRemoteAt(key, Date.now());
    remoteJobCache.delete(key);
    remoteJobCache.set(key, norm);
    remoteJobErr.delete(key);
    while(remoteJobCache.size>REMOTE_CACHE_MAX)evictRemoteKey(remoteJobCache.keys().next().value);
    return hadErr;
  }
  function putRemoteErr(key, msg){
    touchRemoteAt(key, Date.now());
    const changed=remoteJobErr.get(key)!==msg;
    remoteJobErr.delete(key);
    remoteJobErr.set(key, msg);
    while(remoteJobErr.size>REMOTE_CACHE_MAX)evictRemoteKey(remoteJobErr.keys().next().value);
    return changed;
  }
  function normalizeRemoteJob(j, node){
    if(!j||!j.id)return null;
    return {
      id:j.id,
      actor:j.actor||"",
      node:node||(j.node&&j.node!=="local"?j.node:"local"),
      command:j.command||j.spec?.command||(Array.isArray(j.spec?.argv)?j.spec.argv.join(" "):"")||j.spec?.initial_command||"",
      cwd:j.cwd||"",
      state:j.state||"",
      created:Number(j.created)||0,
      updated:Number(j.updated)||0,
      exit:j.exit!==undefined?j.exit:j.exit_code,
      persistent:Boolean(j.persistent),
      pid:Number(j.pid)||0,
    };
  }
  function syncRemoteJob(c){
    if(!c?.handle||c.handle.startsWith("call:")||!c.node||c.node==="local")return;
    if(remoteJobFlights.has(c.key))return;
    const last=remoteJobAt.get(c.key)||0;
    if(Date.now()-last<5000)return;
    touchRemoteAt(c.key, Date.now());
    const p=ctx.api("/jobs/"+encodeURIComponent(c.handle)+"?node="+encodeURIComponent(c.node)).then(res=>{
      const norm=normalizeRemoteJob(res,c.node);
      if(!norm)return;
      const prev=remoteJobCache.get(c.key);
      const hadErr=putRemoteCache(c.key,norm);
      if(rtLast&&(hadErr||!prev||prev.state!==norm.state||prev.exit!==norm.exit||prev.updated!==norm.updated))renderActivity(rtLast);
    }).catch(err=>{
      const msg=String(err?.message||"远端不可达");
      if(putRemoteErr(c.key,msg)&&rtLast)renderActivity(rtLast);
    }).finally(()=>remoteJobFlights.delete(c.key));
    remoteJobFlights.set(c.key,p);
  }
  const groupKey=(actor,node,handle)=>JSON.stringify([actor,node,handle]);
  const fmt=ms=>ms<1000?Math.max(0,ms)+" ms":(ms/1000).toFixed(1)+" 秒";
  const when=ts=>new Date(ts).toLocaleTimeString("zh-CN");
  function activityGroups(data){
    const all=new Map();
    for(const j of data.jobs){
      const k=groupKey(j.actor,j.node,j.id);
      all.set(k,{key:k,actor:j.actor,worker:j.worker||"",workerLabel:j.worker_label||"",node:j.node,handle:j.id,job:j,command:j.command,task:j.task||"",done:"",cwd:j.cwd,started:j.created,calls:[]});
    }
    for(const r of data.calls){
      const k=groupKey(r.actor,r.node,r.handle||"call:"+key(r));
      let c=all.get(k);
      if(!c){c={key:k,actor:r.actor,worker:r.worker||"",workerLabel:r.worker_label||"",node:r.node,handle:r.handle,command:"",task:"",done:"",cwd:"",started:r.started,calls:[]};all.set(k,c);}
      c.calls.push(r);c.started=Math.min(c.started,r.started);
      if(!c.worker&&r.worker)c.worker=r.worker;
      if(!c.workerLabel&&r.worker_label)c.workerLabel=r.worker_label;
      if(!c.command&&r.command)c.command=r.command;
      if(!c.task&&r.task)c.task=r.task;
      if(!c.done&&r.done)c.done=r.done;
      if(!c.timeout&&r.timeout_s)c.timeout=r.timeout_s;
      if(!c.yieldMs&&r.yield_ms)c.yieldMs=r.yield_ms;
      if(!c.cwd&&r.cwd)c.cwd=r.cwd;
    }
    const buckets=new Map();
    for(const c of all.values()){
      if(!c.job&&c.node&&c.node!=="local"&&c.handle&&!c.handle.startsWith("call:")){
        const cached=remoteJobCache.get(c.key);
        if(cached)c.job=cached;
        if(!cached||["starting","running","waiting_for_human"].includes(cached.state))syncRemoteJob(c);
      }
      c.player=c.worker||c.actor;
      c.playerLabel=c.workerLabel||c.worker||c.actor;
      c.calls.sort((a,b)=>a.started-b.started||a.id-b.id);
      c.last=Math.max(c.job?.updated||c.started,...c.calls.map(r=>r.ended||r.started));
      const k=JSON.stringify([c.player,c.node,c.cwd||""]);
      if(!buckets.has(k))buckets.set(k,[]);
      buckets.get(k).push(c);
    }
    const groups=[];
    for(const items of buckets.values()){
      items.sort((a,b)=>a.started-b.started);
      let g;
      for(const c of items){
        const prior=groupMembership.get(c.key);
        const matched=prior&&groups.find(x=>x.key===prior);
        if(matched){g=matched;}
        else if(!g||c.started-g.last>300000||prior&&g.key!==prior){
          g={key:prior||"group:"+c.player+":"+c.key,actor:c.actor,player:c.player,playerLabel:c.playerLabel,node:c.node,cwd:c.cwd,started:c.started,last:c.last,items:[]};groups.push(g);
        }
        if(c.workerLabel)g.playerLabel=c.workerLabel;
        groupMembership.set(c.key,g.key);
        g.items.push(c);g.last=Math.max(g.last,c.last);
      }
    }
    const unseen=groups.filter(g=>!groupOrder.includes(g.key)).sort((a,b)=>Number(b.items.some(isActive))-Number(a.items.some(isActive))||b.last-a.last);
    for(const g of unseen)groupOrder.push(g.key);
    const rank=new Map(groupOrder.map((k,i)=>[k,i]));
    return groups.sort((a,b)=>(rank.get(a.key)??999999)-(rank.get(b.key)??999999));
  }
  function isActive(c){return c.job?["starting","running","waiting_for_human"].includes(c.job.state):c.calls.some(r=>!r.ended);}
  function needsAttn(c){const s=c.job?.state;return c.job?(s==='waiting_for_human'||isFailed(c)):c.calls.at(-1)?.phase==='failed';}
  function isFailed(c){const s=c.job?.state;return c.job?(['failed','lost','timed_out','interrupted'].includes(s)):c.calls.at(-1)?.phase==='failed';}
  function matches(c){
    if(rtFilter.actor!=='all'&&(c.player||c.actor)!==rtFilter.actor)return false;
    if(rtFilter.st==='run'&&!isActive(c))return false;
    if(rtFilter.st==='attn'&&!needsAttn(c))return false;
    if(rtFilter.st==='fail'&&!isFailed(c))return false;
    if(!rtFilter.q)return true;
    return [c.task,c.command,c.handle,c.cwd,c.playerLabel,c.worker,c.actor,c.node,c.job?.pid].filter(v=>v!==undefined&&v!==null).join(' ').toLowerCase().includes(rtFilter.q);
  }
  function taskStatus(c){
    const remErr=remoteJobErr.get(c.key);
    if(c.job){
      const stale=remErr?" · 远端暂不可达（显示缓存）":"";
      if(c.job.persistent&&isActive(c))return "会话在线"+stale;
      return ({starting:"启动中",running:"后台运行中",waiting_for_human:"等待输入",succeeded:"已完成",failed:"失败",cancelled:"已取消",lost:"已失联",timed_out:"已超时",interrupted:"已中断"}[c.job.state]||c.job.state)+(c.job.exit!==undefined?" · Exit "+c.job.exit:"")+stale;
    }
    if(remErr)return "远端状态未知 · "+remErr;
    if(isActive(c))return "调用等待中";
    const last=c.calls.at(-1);
    if(last?.return_state==="running"||last?.return_state==="starting")return "上次返回时仍在运行 · 远端状态待续读";
    if(last?.return_state==="waiting_for_human")return "上次返回时等待输入";
    if(last?.return_state==="succeeded")return "已返回成功"+(last.exit_code!==undefined?" · Exit "+last.exit_code:"");
    if(last?.phase==="failed"||last?.return_state==="failed")return "调用失败";
    if(last?.return_state==="cancelled")return "已取消";
    return "调用已返回 · 任务状态未同步";
  }
  function accordion(k,cls,header){
    const d=el("details",cls);d.dataset.key=k;d.open=openKeys.has(k);
    const head=el("summary","rt-accordion-head");head.append(...header);d.append(head);
    d.addEventListener("toggle",()=>{if(!d.isConnected)return;if(d.open)openKeys.add(k);else openKeys.delete(k);});
    return d;
  }
  function callLabel(r,c){
    if(!r.ended)return status(r);
    if(r.phase==="failed"&&r.exit_code===undefined)return "调用失败"+(r.return_state==="running"?" · 任务仍运行":"");
    if(r.return_state==="running"||r.return_state==="starting")return (r.tool==="io"?"续读返回":"让出")+" · 任务继续";
    if(r.tool==="io")return "续读返回";
    if(r.exit_code!==undefined)return "Exit "+r.exit_code;
    return "调用已返回";
  }
  function pre(value){return el("pre","rt-payload",value||"（无文本内容）");}
  async function loadCall(r){
    const k=key(r)+":"+String(r.ended||0);
    if(detailsCache.has(k))return detailsCache.get(k);
    const v=await ctx.api("/plugins/routing/calls/"+r.id+"?started="+r.started);
    if(detailsCache.size>=256)detailsCache.delete(detailsCache.keys().next().value);
    detailsCache.set(k,v);return v;
  }
  async function loadOutput(c,more=false){
    if(outputFlights.has(c.key))return outputFlights.get(c.key);
    const promise=(async()=>{
      let v=more?outputCache.get(c.key):null;
      if(!v)v={stdout:"",stderr:"",cursor:0,more:false};
      const isRemote=Boolean(c.node&&c.node!=="local"&&!c.handle.startsWith("mcpjob-"));
      let res;
      if(isRemote){
        const rq=new URLSearchParams({node:c.node,cursor:String(v.cursor),stream:"all"});
        res=await ctx.api("/jobs/"+encodeURIComponent(c.handle)+"/logs?"+rq);
        const norm=normalizeRemoteJob(res?.job,c.node);
        if(norm){
          const prev=remoteJobCache.get(c.key);
          const hadErr=putRemoteCache(c.key,norm);
          c.job=norm;
          if(rtLast&&(hadErr||!prev||prev.state!==norm.state||prev.exit!==norm.exit))renderActivity(rtLast);
        }
      }else{
        const query=new URLSearchParams({cursor:String(v.cursor),actor:c.actor,node:c.node});
        res=await ctx.api("/plugins/routing/output/"+encodeURIComponent(c.handle)+"?"+query);
      }
      const cap=512*1024;
      v={stdout:v.stdout+(res.stdout||""),stderr:v.stderr+(res.stderr||""),cursor:res.next_cursor,more:res.more,capped:v.capped};
      if(v.stdout.length+v.stderr.length>cap){v.capped=true;v.stdout=v.stdout.slice(-cap/2);v.stderr=v.stderr.slice(-cap/2);}
      if(!outputCache.has(c.key)&&outputCache.size>=20)outputCache.delete(outputCache.keys().next().value);
      outputCache.set(c.key,v);return v;
    })().finally(()=>outputFlights.delete(c.key));
    outputFlights.set(c.key,promise);return promise;
  }
  function refreshVisibleOutputs(){
    for(const [k,reader] of liveReaders){
      if(!reader.card.isConnected||!reader.card.open){liveReaders.delete(k);continue;}
      if(!reader.card.closest(".rt-activity-group")?.open||!shown()||reader.busy||Date.now()-reader.last<1000)continue;
      reader.busy=true;reader.last=Date.now();
      reader.refresh().catch(()=>{}).finally(()=>reader.busy=false);
    }
  }
  function reconcile(parent, children){
    const wanted=new Set(children);
    for(const n of [...parent.children])if(!wanted.has(n))n.remove();
    let cursor=parent.firstElementChild;
    for(const n of children){
      if(n===cursor){cursor=cursor.nextElementSibling;continue;}
      if(n.parentNode===parent&&typeof parent.moveBefore==="function")parent.moveBefore(n,cursor);
      else parent.insertBefore(n,cursor);
    }
  }
  function readingAnchor(){
    const host=ledger.closest(".view-host");
    if(!host)return null;
    const hasOpen=!!ledger.querySelector(".rt-command[open], .rt-invocation[open]");
    if(host.scrollTop<8&&!hasOpen)return null;
    const rect=host.getBoundingClientRect();
    const open=[...ledger.querySelectorAll(".rt-command[open], .rt-invocation[open]")].filter(n=>n.getClientRects().length);
    const visible=open.filter(n=>{const r=n.getBoundingClientRect();return r.bottom>rect.top&&r.top<rect.bottom;});
    const node=visible.at(-1)||[...ledger.querySelectorAll(".rt-command,.rt-activity-group")].find(n=>{const r=n.getBoundingClientRect();return r.bottom>rect.top&&r.top<rect.bottom;});
    return node?{host,node,top:node.getBoundingClientRect().top}:null;
  }
  function restoreAnchor(anchor){
    if(anchor?.node.isConnected){const delta=anchor.node.getBoundingClientRect().top-anchor.top;if(Math.abs(delta)>0.5)anchor.host.scrollTop+=delta;}
  }
  function commandCard(c){
    let state=taskStatus(c), duration=c.job?fmt((isActive(c)?Date.now():c.job.updated)-c.job.created):"";
    const title=el("span","rt-command-title"+(c.task?" rt-task-title":""),c.task||c.command||(c.job?.persistent?"交互会话":c.calls[0]?.tool||"执行任务"));
    title.title=c.command||"";
    const right=el("span","rt-command-status "+(isActive(c)?"pending":c.job?.state==="succeeded"?"ok":isFailed(c)?"bad":"pending"),state+(duration?" · "+duration:""));
    const pinBtn=el('button','quiet rt-pin','置顶');pinBtn.type='button';
    const d=accordion(c.key,'rt-command',[title,right,pinBtn]);
    d.syncPin=()=>{const on=rtPins.has(c.key);pinBtn.disabled=!on&&(!c.job||rtPins.size>=32);pinBtn.textContent=on?'已置顶':'置顶';pinBtn.classList.toggle('pinned',on);pinBtn.title=on?'取消置顶':'固定在最上方';};
    pinBtn.onclick=e=>{e.preventDefault();e.stopPropagation();if(rtPins.has(c.key))rtPins.delete(c.key);else{if(!c.job||rtPins.size>=32)return;rtPins.add(c.key);}rtSavePins();d.syncPin();if(rtLast)renderActivity(rtLast);scheduleRefresh(0);};
    d.syncPin();
    if(c.job&&isActive(c)){right.dataset.runningSince=String(c.job.created);right.dataset.state=state;}
    const content=el("div","rt-command-body");d.append(content);
    let revision=0, rendered=false, renderedCalls="", outputRefresh=null, callsBox=null, actionsBox=null;
    function syncActions(){
      if(!actionsBox)return;
      const j=c.job,btns=[];
      if(j){
        const mcp=j.id.startsWith('mcpjob-'),live=isActive(c);
        if(!mcp&&(j.persistent||live))btns.push(button(live?'接入终端':'查看终端',()=>document.dispatchEvent(new CustomEvent('magterm:open-job',{detail:{id:j.id,node:c.node}})),live?'primary':'secondary'));
        if(!mcp){const cp=button('复制输出',()=>{const t=[...content.querySelectorAll('.rt-output pre')].map(p=>p.textContent).join(String.fromCharCode(10));navigator.clipboard.writeText(t).then(()=>{cp.textContent='已复制';setTimeout(()=>{cp.textContent='复制输出';},1200);}).catch(()=>{});},'secondary');btns.push(cp);}
        if(live){const st=button(mcp?'取消这次调用':'强制结束任务',async()=>{st.disabled=true;try{await ctx.api('/jobs/'+encodeURIComponent(j.id)+'/stop'+(c.node&&c.node!=='local'?'?node='+encodeURIComponent(c.node):''),'POST');}catch(e){actionsBox.append(el('p','rt-note','操作失败：'+e.message));st.disabled=false;}},'danger');btns.push(st);}
      }
      actionsBox.replaceChildren(...btns);
    }
    const metaText=()=>c.job?"任务耗时 "+duration:"";
    const kvBox=()=>{const box=el("div","rt-kv");for(const [k,v,mono] of [["工牌",c.worker?(c.workerLabel&&c.workerLabel!==c.worker?c.workerLabel+" · "+c.worker:c.worker):""],["任务",c.task],["完成标准",c.done],["节点",c.node||"local"],["ID",c.handle||"无执行 ID",1],["工作目录",c.cwd||"工作目录未提供",1],["超时",c.timeout?c.timeout+" 秒":"",1],["等待",c.yieldMs?c.yieldMs+" ms":"",1]]){if(!v)continue;box.append(el("span","rt-kv-k",k),el("span","rt-kv-v"+(mono?" rt-kv-mono":""),String(v)));}return box;};
    const inputBox=()=>{const box=el("div","rt-input");box.hidden=!c.command;if(c.command)box.append(el("small","rt-meta","输入"),pre(c.command));return box;};
    async function fillCall(detail,r,alive){
      detail.replaceChildren(el("p","rt-meta","选择节点 "+(r.routed_at?fmt(r.routed_at-r.started):"未选择")+" · 调用总耗时 "+(r.ended?fmt(r.ended-r.started):"等待中")+" · 节点选择后 "+(r.ended&&r.routed_at?fmt(r.ended-r.routed_at):"—")+"（含执行与等待） · 本地等待 "+(r.waited_ms!==undefined?fmt(r.waited_ms):"未单独测量")));
      if(!r.routed){detail.append(el("p","rt-note","未授权或未选择节点；没有请求内容。"));return;}
      try{
        const v=await loadCall(r);
        if(!alive())return;
        detail.append(el("small","rt-meta","发送请求"),pre(JSON.stringify(v.request||{},null,2)),el("small","rt-meta","返回结果"),pre(v.response),...(v.response_truncated?[el("p","rt-note","返回预览已截断；终端原始日志另见输出。")]:[]));
      }catch(e){if(alive())detail.append(el("p","rt-note","调用明细不可用："+e.message));}
    }
    function renderCalls(){
      if(!c.calls.length){callsBox.replaceChildren(el("p","rt-note","历史任务：本次网关运行期间没有调用明细。"));return;}
      const prior=new Map([...callsBox.querySelectorAll(":scope > [data-key]")].map(n=>[n.dataset.key,n]));
      const items=[];
      for(const r of c.calls){
        const k="call:"+key(r),signature=JSON.stringify(r),old=prior.get(k);
        if(old?._signature===signature&&old.classList.contains("rt-call-inline")===(c.calls.length===1)){items.push(old);continue;}
        let item;
        if(c.calls.length===1){
          item=el("div","rt-call-inline");
          item.dataset.key=k;
          fillCall(item,r,()=>item.isConnected);
        }else{
          item=accordion(k,"rt-invocation",[el("span","",r.tool+((r.task||r.command)?" · "+(r.task||r.command):"")+" · "+when(r.started)),el("span","rt-meta",callLabel(r,c)+" · "+(r.ended?fmt(r.ended-r.started):"等待中"))]);
          item.dataset.key=k;
          const detail=el("div","rt-command-body");
          item.append(detail);
          let loaded=false;
          const expand=()=>{if(!item.open||loaded)return;loaded=true;fillCall(detail,r,()=>item.isConnected);};
          item.addEventListener("toggle",expand);
          if(item.open)queueMicrotask(expand);
        }
        item._signature=signature;
        items.push(item);
      }
      reconcile(callsBox,items);
    }
    async function buildOutput(token){
      const stdout=pre(""),stderr=pre(""),next=el("button","secondary","读取更多"),note=el("p","rt-note"),out=el("div","rt-output");
      next.type="button";next.hidden=true;note.hidden=true;
      out.append(el("small","rt-meta","输出"),stdout,el("small","rt-meta","错误"),stderr,next,note);
      content.append(out);
      const render=async(append=true)=>{
        const v=await loadOutput(c,append);
        if(token!==revision||!d.isConnected)return;
        const patch=(n,text)=>{const value=text||"（无文本内容）";if(n.textContent!==value){const bottom=n.scrollTop+n.clientHeight>=n.scrollHeight-8;n.textContent=value;if(bottom)n.scrollTop=n.scrollHeight;}};
        patch(stdout,v.stdout);patch(stderr,v.stderr);
        next.hidden=!v.more;
        note.hidden=!v.capped;note.textContent="界面仅保留最近 512 KB；原始任务日志不受影响。";
      };
      next.onclick=()=>render().catch(e=>{note.hidden=false;note.textContent=e.message;});
      outputRefresh=render;
      try{await render();}catch(e){if(token===revision){note.hidden=false;note.textContent="读取失败："+e.message;}}
      if(token===revision&&isActive(c)&&d.isConnected)liveReaders.set(c.key,{card:d,refresh:render,last:Date.now(),busy:false});
    }
    async function show(){
      if(!d.open){revision++;rendered=false;outputRefresh=null;liveReaders.delete(c.key);return;}
      if(!rendered){
        rendered=true;
        const token=++revision;
        outputRefresh=null;
        liveReaders.delete(c.key);
        callsBox=el("div","rt-calls");
        actionsBox=el('div','rt-actions');content.replaceChildren(kvBox(),inputBox(),el('div','rt-meta',metaText()),actionsBox,callsBox);syncActions();
        renderedCalls=JSON.stringify(c.calls);
        renderCalls();
        if(c.job&&!c.job.id.startsWith("mcpjob-"))await buildOutput(token);
        return;
      }
      const signature=JSON.stringify(c.calls);
      if(renderedCalls!==signature){renderedCalls=signature;renderCalls();}
      syncActions();
      if(outputRefresh&&isActive(c))liveReaders.set(c.key,{card:d,refresh:outputRefresh,last:0,busy:false});
    }
    d.addEventListener("toggle",()=>show());
    d.update=next=>{
      const before=JSON.stringify(c), wasActive=isActive(c);
      if(before===JSON.stringify(next))return;
      c=next;state=taskStatus(c);duration=c.job?fmt((isActive(c)?Date.now():c.job.updated)-c.job.created):"";
      title.textContent=c.task||c.command||(c.job?.persistent?"交互会话":c.calls[0]?.tool||"执行任务");
      title.title=c.command||"";title.classList.toggle("rt-task-title",Boolean(c.task));
      right.textContent=state+(duration?" · "+duration:"");
      right.className="rt-command-status "+(isActive(c)?"pending":c.job?.state==="succeeded"?"ok":isFailed(c)?"bad":"pending");
      if(c.job&&isActive(c)){right.dataset.runningSince=String(c.job.created);right.dataset.state=state;}
      else {delete right.dataset.runningSince;delete right.dataset.state;}
      if(d.open){
        const meta=content.querySelector(":scope > .rt-meta");
        if(meta)meta.textContent=metaText();
        const kv=content.querySelector(":scope > .rt-kv");if(kv)kv.replaceWith(kvBox());
        const inp=content.querySelector(":scope > .rt-input");if(inp)inp.replaceWith(inputBox());
        if(outputRefresh&&wasActive&&!isActive(c)){liveReaders.delete(c.key);outputRefresh().catch(()=>{});}
        show();
      }
    };
    if(d.open)queueMicrotask(()=>show());
    return d;
  }
  function renderActivity(data){
    rtLast=data;
    const metric=main?.querySelector(".rt-metrics");
    if(metric){
      const mv=data.metrics, m=mv?.metrics;
      if(m){
        const cov=data.coverage||mv;
        const parts=[
          "进程累计 "+Number(m.calls||0).toLocaleString()+" 次完成调用（发现 "+Number(m.discover||0)+" · 执行 "+Number(m.execute||0)+" · 续读 "+Number(m.resume||0)+" · 失败 "+Number(m.failed||0)+"）",
          "请求 "+Number(m.argument_bytes||0).toLocaleString()+" B",
          "文本 "+Number(m.text_bytes||0).toLocaleString()+" B",
        ];
        if(m.structured_bytes)parts.push("结构化 "+Number(m.structured_bytes).toLocaleString()+" B");
        if(m.binary_bytes)parts.push("非文本 "+Number(m.binary_bytes).toLocaleString()+" B");
        const windowNote=cov&&typeof cov.retained_completed==="number"
          ?(" · 明细窗口保留 "+cov.retained_completed+" 条"+(cov.evicted_completed?("，已淘汰 "+cov.evicted_completed+" 条"):""))
          :"";
        metric.textContent=parts.join(" · ")+"（非模型 Token）"+windowNote;
      }else{
        const done=data.calls.filter(r=>r.ended);
        const args=done.reduce((a,r)=>a+(r.argument_bytes||0),0),text=done.reduce((a,r)=>a+(r.response_text_bytes||0),0);
        metric.textContent="最近 "+done.length+" 次调用 · 发现 "+done.filter(r=>r.discovery).length+" 次 · 请求 "+args.toLocaleString()+" B · 文本返回 "+text.toLocaleString()+" B（非模型 Token）";
      }
    }
    for(const n of ledger.querySelectorAll("[data-running-since]"))n.textContent=n.dataset.state+" · "+fmt(Date.now()-Number(n.dataset.runningSince));
    const groups=activityGroups(data);
    const playerMap=new Map();
    for(const g of groups){
      const pk=g.player||g.actor;
      if(pk&&!playerMap.has(pk))playerMap.set(pk,g.playerLabel||pk);
    }
    const players=[...playerMap.entries()];
    if(rtFilter.actor!=='all'&&!playerMap.has(rtFilter.actor))rtFilter.actor='all';
    const actorBox=main?.querySelector('.rt-actor-tabs');
    if(actorBox){
      const nextSig=players.map(([k,l])=>k+'='+l).join('|')+'::'+rtFilter.actor;
      if(nextSig!==actorTabsSig){
        actorTabsSig=nextSig;
        actorBox.hidden=players.length<=1&&rtFilter.actor==='all';
        const mk=(val,label)=>{
          const b=el('button','seg'+(rtFilter.actor===val?' active':''),label);
          b.type='button';
          b.onclick=()=>{rtFilter.actor=val;actorTabsSig='';pendingActivity=null;if(rtLast)renderActivity(rtLast);};
          return b;
        };
        actorBox.replaceChildren(mk('all','全部工牌'),...players.map(([k,l])=>mk(k,l)));
      }
    }
    if(!activitySeeded&&groups.length){openKeys.add(groups[0].key);activitySeeded=true;}
    const lk=JSON.stringify(data)+'|'+rtFilter.q+'|'+rtFilter.st+'|'+rtFilter.actor+'|'+[...rtPins].join(',');
    if(lk===ledgerKey){refreshVisibleOutputs();return;}
    const cards=new Map([...ledger.querySelectorAll(".rt-command[data-key]")].map(n=>[n.dataset.key,n]));
    if(ledgerHovered&&activitySeeded){
      for(const g of groups)for(const c of g.items){const old=cards.get(c.key);if(old){old.update(c);old.syncPin?.();}}
      pendingActivity=data;
      if(indicator&&!indicator.classList.contains("bad"))indicator.textContent="● 实时 · 悬停稳态";
      refreshVisibleOutputs();
      return;
    }
    pendingActivity=null;
    ledgerKey=lk;
    for(const d of ledger.querySelectorAll("details[data-key]")){if(d.open)openKeys.add(d.dataset.key);else openKeys.delete(d.dataset.key);}
    const anchor=readingAnchor();
    const existing=new Map([...ledger.children].map(n=>[n.dataset.key,n]));
    const next=[];
    const filtering=!!rtFilter.q||rtFilter.st!=='all'||rtFilter.actor!=='all';
    const pinnedItems=[],filteredGroups=[];
    for(const g of groups){
      const kept=g.items.filter(matches);
      pinnedItems.push(...kept.filter(x=>rtPins.has(x.key)));
      const rest=kept.filter(x=>!rtPins.has(x.key));
      if(rest.length)filteredGroups.push({...g,items:rest});
    }
    const view=pinnedItems.length?[{key:'pinned',actor:'',node:'',title:'置顶',info:pinnedItems.length+' 个',started:Date.now(),items:pinnedItems},...filteredGroups]:filteredGroups;
    const shownGroups=view.filter((g,i)=>i<60||existing.get(g.key)?.open);
    for(const g of shownGroups){
      let d=existing.get(g.key);
      const gTitle=g.title||((g.playerLabel||g.player||g.actor)+' → '+g.node+(g.cwd?' · '+g.cwd:''));
      const attn=g.items.filter(needsAttn).length;
      const gInfo=g.info||(g.items.length+' 个执行实例 · '+g.items.filter(isActive).length+' 运行中'+(attn?' · 需处理 '+attn:'')+' · '+when(g.started));
      if(attn&&!rtAuto.has(g.key)){rtAuto.add(g.key);openKeys.add(g.key);if(d)d.open=true;}
      if(!d){
        d=accordion(g.key,"rt-activity-group",[el("span","rt-group-title",gTitle),el("span","rt-meta",gInfo)]);
        d.append(el("div","rt-group-body"));
      }else{
        const head=d.firstElementChild;
        if(head.children[0].textContent!==gTitle)head.children[0].textContent=gTitle;
        if(head.children[1].textContent!==gInfo)head.children[1].textContent=gInfo;
      }
      const items=g.items.slice().reverse().map(c=>{
        const old=cards.get(c.key);
        if(old){old.update(c);old.syncPin?.();return old;}
        return commandCard(c);
      });
      const body=d.querySelector(":scope > .rt-group-body");
      const present=new Set(items.map(n=>n.dataset.key));
      for(const old of [...body.children])if(old.open&&!present.has(old.dataset.key)&&!groups.some(x=>x.items.some(c=>c.key===old.dataset.key))){items.push(old);}
      reconcile(body,items);next.push(d);
    }
    for(const old of existing.values())if(!filtering&&old.dataset.key!=='pinned'&&old.dataset.key&&old.open&&!next.includes(old)&&old.querySelector('.rt-command[open]'))next.push(old);
    if(!next.length)next.push(groups.length?row('没有符合条件的记录','换个关键词或状态试试。'):row('还没有执行记录','从任意已接入 AI 发起调用后显示真实执行记录。'));
    reconcile(ledger,next);
    const currentKeys=new Set(groups.flatMap(g=>g.items.map(c=>c.key)));
    for(const n of ledger.querySelectorAll(".rt-command[data-key]"))currentKeys.add(n.dataset.key);
    for(const k of groupMembership.keys())if(!currentKeys.has(k))groupMembership.delete(k);
    restoreAnchor(anchor);
    refreshVisibleOutputs();
  }
  let dirty=false,lastPoll=0,outputTick=0;
  function scheduleRefresh(delay=250){
    if(!shown())return;
    if(dirty)return;
    dirty=true;
    if(busy===generation)return;
    clearTimeout(timer);
    timer=setTimeout(()=>poll(generation),Math.max(delay,250-(Date.now()-lastPoll)));
  }
  async function poll(g){
    if(!shown()||busy===g||g!==generation)return;
    busy=g;dirty=false;lastPoll=Date.now();
    try{const data=await ctx.api("/plugins/routing/activity"+(rtPins.size?"?pins="+encodeURIComponent(JSON.stringify([...rtPins].slice(0,32))):""));if(g!==generation||!shown())return;render(data.calls);renderActivity(data);indicator.textContent="● 实时";indicator.className="rt-live";}
    catch(e){if(g===generation){indicator.textContent="连接异常";indicator.className="rt-live bad";summary.textContent=e.message;}}
    finally{if(busy===g)busy=0;if(g===generation&&shown())timer=setTimeout(()=>poll(g),dirty?250:10000);}
  }
  function open(){if(!main||visible)return;visible=true;seeded=false;previous.clear();roster="";wireKey="";ledgerKey="";poll(++generation);outputTick=setInterval(()=>{if(!shown())return;for(const n of ledger.querySelectorAll("[data-running-since]"))n.textContent=n.dataset.state+" · "+fmt(Date.now()-Number(n.dataset.runningSince));refreshVisibleOutputs();},1000);}
  function close(){visible=false;generation++;clearTimeout(timer);timer=0;clearInterval(outputTick);outputTick=0;stopFlight();busy=0;dirty=false;}
  function mount(n){
    main=n;stage=n.querySelector(".rt-stage");agents=n.querySelector(".rt-srcs");terminals=n.querySelector(".rt-dsts");hub=n.querySelector(".rt-hub");carriers=n.querySelector(".rt-carriers");gateways=n.querySelector(".rt-gateways");wires=n.querySelector(".rt-wires");sky=n.querySelector(".rt-sky");
    ledger=n.querySelector(".rt-ledger");summary=n.querySelector(".rt-summary");indicator=n.querySelector(".rt-live");clock=n.querySelector(".rt-clock");delivery=n.querySelector(".rt-delivery");
    n.querySelector(".rt-refresh").onclick=()=>{groupOrder.length=0;pendingActivity=null;close();open();};
    ledger.addEventListener("pointerenter",()=>{ledgerHovered=true;});
    ledger.addEventListener("pointerleave",()=>{
      ledgerHovered=false;
      if(indicator&&!indicator.classList.contains("bad"))indicator.textContent="● 实时";
      if(pendingActivity){const d=pendingActivity;pendingActivity=null;renderActivity(d);}
    });
    const sq=n.querySelector('.rt-search'),tabs=[...n.querySelectorAll('.rt-state-tabs .seg')];
    if(sq)sq.oninput=()=>{rtFilter.q=String(sq.value||'').trim().toLowerCase();pendingActivity=null;if(rtLast)renderActivity(rtLast);};
    for(const b of tabs)b.onclick=()=>{rtFilter.st=b.dataset.st;for(const x of tabs)x.classList.toggle('active',x===b);pendingActivity=null;if(rtLast)renderActivity(rtLast);};
    layoutObserver?.disconnect();layoutObserver=new ResizeObserver(relayout);layoutObserver.observe(stage);
  }
  const visibility=()=>{if(document.hidden)close();else if(main?.isConnected&&!main.hidden)open();};
  const resize=()=>relayout();
  const scheduleRefreshEvent=()=>scheduleRefresh();
  const onConnections=e=>{connectionSnapshot={data:e.detail,received:Date.now()};};
  document.addEventListener("magterm:connection-snapshot",onConnections);
  document.addEventListener("magterm:activity-changed",scheduleRefreshEvent);
  document.addEventListener("visibilitychange",visibility);
  window.addEventListener("resize",resize);
  ctx.onDispose(()=>{close();detailsCache.clear();outputCache.clear();liveReaders.clear();remoteJobCache.clear();remoteJobFlights.clear();remoteJobAt.clear();remoteJobErr.clear();groupMembership.clear();groupOrder.length=0;pendingActivity=null;ledgerHovered=false;actorTabsSig='';openKeys.clear();layoutObserver?.disconnect(); document.removeEventListener("visibilitychange",visibility); window.removeEventListener("resize",resize);document.removeEventListener("magterm:connection-snapshot",onConnections);document.removeEventListener("magterm:activity-changed",scheduleRefreshEvent);});
  ctx.slots.add("page",{
    key:"routing",title:"调用走向图",icon:'<path d="M3 10h5l4-5h5M8 10l4 5h5M14.5 3l2.5 2-2.5 2M14.5 13l2.5 2-2.5 2" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>',
    html:`<div class="ag-lead"><span>实时观察智能体与执行终端之间的调用。</span><button class="secondary rt-refresh">刷新</button></div>
      <section class="rt"><div class="rt-head"><strong>每一次调用，都有迹可循</strong><span class="rt-live">等待连接</span></div>
      <div class="rt-summary">正在读取网关调用记录…</div><p class="rt-note rt-delivery">隧道交付：等待统计</p><div class="rt-stage"><svg class="rt-wires"></svg><div class="rt-srcs"></div><div class="rt-node rt-hub"><span class="rt-bird"></span><b>Magterm</b><small>这台电脑</small></div><div class="rt-carriers" hidden></div><div class="rt-gateways" hidden></div><div class="rt-dsts"></div><svg class="rt-sky"></svg></div>
      <div class="rt-foot"><span><i class="rt-legend-dot"></i> 请求　<i class="rt-legend-dot returned"></i> 返回　<i class="rt-legend-dot failed"></i> 失败</span><span class="rt-clock"></span></div></section>
      <div class="ag-lead"><strong>执行记录</strong><span>按独立工牌、节点和工作目录归组 · 活动间隔 5 分钟 · 点开查看终端输出与每次调用</span></div><div class="rt-tools"><input type="search" class="rt-search" placeholder="搜索命令、任务号、PID、目录、AI 或节点…" aria-label="搜索执行记录"><div class="seg-tabs rt-actor-tabs" hidden aria-label="按 AI 筛选"></div><div class="seg-tabs rt-state-tabs"><button type="button" class="seg active" data-st="all">全部</button><button type="button" class="seg" data-st="run">运行中</button><button type="button" class="seg" data-st="attn">需处理</button><button type="button" class="seg" data-st="fail">失败</button></div></div><p class="rt-note rt-metrics"></p><div class="rt-ledger"></div><p class="rt-note">命令和文本可能含敏感信息，仅管理员可查看。调用明细仅本次网关运行期间最近 256 条；环境变量、输入流、任意能力参数及非文本响应不记录。历史任务复用原有日志。</p>
      <p class="rt-note">飞行按实际选中的逻辑路由展示，并非逐包网络测量。节点已选择不代表进程已启动；调用已返回不代表后台任务已结束。任务生命周期见下方执行记录。</p>`,
    mount,open,close
  });
});
