// Routing animation adapted from Magpie internal/gui/assets/plugins/routing/client.js
// (MIT; see docs/THIRD_PARTY_MAGPIE.txt). Real Magterm traces, no token business logic.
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
  // Selected logical hops, not inferred packet-level network telemetry.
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
  // Original Magpie principle: the carried dot is the beak tip; reverse
  // direction and bank gently using the path's tangent.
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
    // Each wing pivots independently around the anatomical shoulder.
    // All geometry is shared with the app, website, tray and Dock mark.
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
  // A receive event may be observed before the destination is selected.
  // Animate the remaining segment once; a completed response always returns
  // along the last actual selected route, never replaying a request.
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
  // Handle identity is exact; activity grouping is a display heuristic only.
  let activitySeeded=false;
  const groupMembership=new Map();
  const openKeys=new Set(), tabs=new Map(), selectedCalls=new Map(), detailsCache=new Map(), outputCache=new Map(), outputFlights=new Map(), liveReaders=new Map();
  const groupKey=(actor,node,handle)=>JSON.stringify([actor,node,handle]);
  const fmt=ms=>ms<1000?Math.max(0,ms)+" ms":(ms/1000).toFixed(1)+" 秒";
  const when=ts=>new Date(ts).toLocaleTimeString("zh-CN");
  function activityGroups(data){
    const all=new Map();
    for(const j of data.jobs){
      const k=groupKey(j.actor,j.node,j.id);
      all.set(k,{key:k,actor:j.actor,node:j.node,handle:j.id,job:j,command:j.command,cwd:j.cwd,started:j.created,calls:[]});
    }
    for(const r of data.calls){
      const k=groupKey(r.actor,r.node,r.handle||"call:"+key(r));
      let c=all.get(k);
      if(!c){c={key:k,actor:r.actor,node:r.node,handle:r.handle,command:"",cwd:"",started:r.started,calls:[]};all.set(k,c);}
      c.calls.push(r);c.started=Math.min(c.started,r.started);
      if(!c.command&&r.command)c.command=r.command;
      if(!c.cwd&&r.cwd)c.cwd=r.cwd;
    }
    const buckets=new Map();
    for(const c of all.values()){
      c.calls.sort((a,b)=>a.started-b.started||a.id-b.id);
      c.last=Math.max(c.job?.updated||c.started,...c.calls.map(r=>r.ended||r.started));
      const k=JSON.stringify([c.actor,c.node,c.cwd||""]);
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
          g={key:prior||"group:"+c.key,actor:c.actor,node:c.node,cwd:c.cwd,started:c.started,last:c.last,items:[]};groups.push(g);
        }
        groupMembership.set(c.key,g.key);
        g.items.push(c);g.last=Math.max(g.last,c.last);
      }
    }
    return groups.sort((a,b)=>Number(b.items.some(isActive))-Number(a.items.some(isActive))||b.last-a.last);
  }
  function isActive(c){return c.job?["starting","running","waiting_for_human"].includes(c.job.state):c.calls.some(r=>!r.ended);}
  function taskStatus(c){
    if(c.job){
      if(c.job.persistent&&isActive(c))return "会话在线";
      return ({starting:"启动中",running:"后台运行中",waiting_for_human:"等待输入",succeeded:"已完成",failed:"失败",cancelled:"已取消",lost:"已失联"}[c.job.state]||c.job.state)+(c.job.exit!==undefined?" · Exit "+c.job.exit:"");
    }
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
      const query=new URLSearchParams({cursor:String(v.cursor),actor:c.actor,node:c.node});
      const res=await ctx.api("/plugins/routing/output/"+encodeURIComponent(c.handle)+"?"+query);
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
      if(!reader.card.isConnected||!reader.card.open||tabs.get(k)&&tabs.get(k)!=="output"){liveReaders.delete(k);continue;}
      if(!reader.card.closest(".rt-activity-group")?.open||!shown()||reader.busy||Date.now()-reader.last<1000)continue;
      reader.busy=true;reader.last=Date.now();
      reader.refresh().catch(()=>{}).finally(()=>reader.busy=false);
    }
  }
  // Only insert/move/remove the children that actually changed. Replacing the
  // whole ledger detaches details, selection, scroll position and focused controls.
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
    if(!host||host.scrollTop<8)return null;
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
    const title=el("span","rt-command-title",c.command||(c.job?.persistent?"交互会话":c.calls[0]?.tool||"执行任务"));
    const right=el("span","rt-command-status "+(isActive(c)?"pending":c.job?.state==="succeeded"?"ok":c.job?.state==="failed"||c.calls.at(-1)?.phase==="failed"?"bad":"pending"),state+(duration?" · "+duration:""));
    const d=accordion(c.key,"rt-command",[title,right]);
    if(c.job&&isActive(c)){right.dataset.runningSince=String(c.job.created);right.dataset.state=state;}
    const content=el("div","rt-command-body");d.append(content);
    let revision=0, renderedTab="", renderedCall="", renderedCalls="", outputRefresh=null;
    async function show(force=false){
      if(!d.open){revision++;renderedTab="";liveReaders.delete(c.key);return;}
      const tab=tabs.get(c.key)||"output";
      const current=selectedCalls.get(c.key);
      const r=c.calls.find(x=>key(x)===current)||c.calls.find(x=>x.tool==="exec"||x.tool==="session")||c.calls[0];
      const callSignature=JSON.stringify(r||null);
      const callsSignature=JSON.stringify(c.calls);
      if(!force&&renderedTab===tab&&content.childElementCount){
        if(tab==="output"&&c.job&&!c.job.id.startsWith("mcpjob-")&&outputRefresh){
          if(isActive(c))liveReaders.set(c.key,{card:d,refresh:outputRefresh,last:0,busy:false});
          else {liveReaders.delete(c.key);outputRefresh().catch(()=>{});}
          return;
        }
        if(tab!=="calls"&&renderedCall===callSignature){
          if(renderedCalls===callsSignature)return;
          if(tab==="request"||tab==="response"||tab==="output"){
            const body=content.querySelector(".rt-tab-body");
            if(body){
              let select=body.querySelector(".rt-call-select");
              if(c.calls.length>1){
                if(!select){select=el("select","rt-call-select");body.prepend(select);}
                const options=c.calls.map(x=>{const o=el("option","",x.tool+" · "+when(x.started)+" · "+callLabel(x,c));o.value=key(x);return o;});
                reconcile(select,options);select.value=r?key(r):"";
                select.onchange=()=>{selectedCalls.set(c.key,select.value);show(true)};
              }else select?.remove();
              renderedCalls=callsSignature;
              return;
            }
          }
        }
        if(tab==="calls"&&renderedCalls===callsSignature)return;
      }
      const token=++revision;
      liveReaders.delete(c.key);
      renderedTab=tab;renderedCall=callSignature;renderedCalls=callsSignature;outputRefresh=null;
      // Keep existing call detail elements when only a new io arrives.
      const priorCalls=new Map([...content.querySelectorAll(".rt-invocation[data-key]")].map(n=>[n.dataset.key,n]));
      const priorBody=content.querySelector(".rt-tab-body");
      const preserveCalls=tab==="calls"&&priorBody&&priorCalls.size>0;

      const header=el("div","rt-meta",[(c.cwd||"工作目录未提供"),c.handle?"ID "+c.handle:"无执行 ID",c.job?"任务耗时 "+duration:""].filter(Boolean).join(" · "));
      const strip=el("div","rt-tabs");
      for(const [id,label] of [["output","终端输出"],["request","发送请求"],["response","返回结果"],["calls","底层调用"]]){
        const b=el("button","secondary"+(tab===id?" rt-tab-active":""),label);b.type="button";b.onclick=()=>{tabs.set(c.key,id);show(true)};strip.append(b);
      }
      const body=preserveCalls?priorBody:el("div","rt-tab-body");
      if(preserveCalls){content.firstElementChild.replaceWith(header);content.children[1].replaceWith(strip);}
      else content.replaceChildren(header,strip,body);
      try {
        if(tab==="output"&&c.job&&!c.job.id.startsWith("mcpjob-")){
          const stdout=pre(""),stderr=pre(""),ctrl=el("div","rt-tabs"),note=el("p","rt-note");
          body.replaceChildren(el("small","rt-meta","stdout"),stdout,el("small","rt-meta","stderr"),stderr,ctrl,note);
          const refresh=el("button","secondary","刷新输出"),next=el("button","secondary","读取更多");ctrl.append(refresh,next);
          const render=async(append=true)=>{
            const v=await loadOutput(c,append);
            if(token!==revision||!d.isConnected)return;
            const patch=(n,text)=>{const value=text||"（无文本内容）";if(n.textContent!==value){const bottom=n.scrollTop+n.clientHeight>=n.scrollHeight-8;n.textContent=value;if(bottom)n.scrollTop=n.scrollHeight;}};
            patch(stdout,v.stdout);patch(stderr,v.stderr);
            next.hidden=!v.more;
            note.hidden=!v.capped;note.textContent="界面仅保留最近 512 KB；原始任务日志不受影响。";
          };
          refresh.onclick=next.onclick=()=>render().catch(e=>{note.hidden=false;note.textContent=e.message;});
          outputRefresh=render;
          await render();
          if(token===revision&&isActive(c)&&d.isConnected)liveReaders.set(c.key,{card:d,refresh:render,last:Date.now(),busy:false});
          return;
        }
        if(tab==="calls"){
          if(!c.calls.length){body.append(el("p","rt-note","历史任务：本次网关运行期间没有调用明细。"));return;}
          const items=[];
          for(const r of c.calls){
            const k="call:"+key(r);
            const signature=JSON.stringify(r);
            const old=priorCalls.get(k);
            if(old?._signature===signature){items.push(old);continue;}
            const item=accordion(k,"rt-invocation",[el("span","",r.tool+(r.command?" · "+r.command:"")+" · "+when(r.started)),el("span","rt-meta",callLabel(r,c)+" · "+(r.ended?fmt(r.ended-r.started):"等待中"))]);
            const detail=el("div","rt-command-body");
            item.append(detail);
            let detailLoaded=false,detailLoading=false;
            const expand=async()=>{
              if(!item.open||detailLoaded||detailLoading)return;
              detailLoading=true;
              const timing=el("p","rt-meta","选择节点 "+(r.routed_at?fmt(r.routed_at-r.started):"未选择")+" · 调用总耗时 "+(r.ended?fmt(r.ended-r.started):"等待中")+" · 节点选择后 "+(r.ended&&r.routed_at?fmt(r.ended-r.routed_at):"—")+"（含执行与等待） · 本地等待 "+(r.waited_ms!==undefined?fmt(r.waited_ms):"未单独测量"));
              detail.replaceChildren(timing);
              if(!r.routed){detail.append(el("p","rt-note","未授权或未选择节点；没有请求内容。"));detailLoaded=true;detailLoading=false;return;}
              try{const v=await loadCall(r);if(!item.isConnected)return;detail.append(el("small","rt-meta","发送请求"),pre(JSON.stringify(v.request||{},null,2)),el("small","rt-meta","返回结果"),pre(v.response),...(v.response_truncated?[el("p","rt-note","返回预览已截断；终端原始日志另见输出。")]:[]));detailLoaded=true;}
              catch(e){detail.append(el("p","rt-note","调用明细不可用："+e.message));detailLoaded=true;}finally{detailLoading=false;}
            };
            item._signature=signature;
            item.addEventListener("toggle",expand);items.push(item);
            if(item.open)queueMicrotask(expand);
          }
          reconcile(body,items);
          return;
        }
        if(c.calls.length>1){
          const select=el("select","rt-call-select");
          for(const x of c.calls){const option=el("option","",x.tool+" · "+when(x.started)+" · "+callLabel(x,c));option.value=key(x);select.append(option);}
          select.value=r?key(r):"";select.onchange=()=>{selectedCalls.set(c.key,select.value);show(true)};body.append(select);
        }
        if(!r){body.append(el("p","rt-note","历史任务没有本次调用明细。"));return;}
        if(!r.routed){body.append(el("p","rt-note","未选择节点；请求未记录。"));return;}
        const v=await loadCall(r);if(token!==revision||!d.isConnected)return;
        if(tab==="request")body.append(pre(JSON.stringify(v.request||{},null,2)));
        else {if(tab==="output")body.append(el("p","rt-note","远端或 RPC 调用：显示已返回的文本预览，不代表完整终端日志。"));body.append(pre(v.response));if(v.response_truncated)body.append(el("p","rt-note","响应预览已截断（16 KB）。"));}
      }catch(e){if(token===revision)body.append(el("p","rt-note","读取失败："+e.message));}
    }
    d.addEventListener("toggle",()=>show());
    d.update=next=>{
      const before=JSON.stringify(c), wasActive=isActive(c);
      if(before===JSON.stringify(next))return;
      c=next;state=taskStatus(c);duration=c.job?fmt((isActive(c)?Date.now():c.job.updated)-c.job.created):"";
      title.textContent=c.command||(c.job?.persistent?"交互会话":c.calls[0]?.tool||"执行任务");
      right.textContent=state+(duration?" · "+duration:"");
      right.className="rt-command-status "+(isActive(c)?"pending":c.job?.state==="succeeded"?"ok":c.job?.state==="failed"||c.calls.at(-1)?.phase==="failed"?"bad":"pending");
      if(c.job&&isActive(c)){right.dataset.runningSince=String(c.job.created);right.dataset.state=state;}
      else {delete right.dataset.runningSince;delete right.dataset.state;}
      if(d.open){
        const meta=content.querySelector(":scope > .rt-meta");
        if(meta)meta.textContent=[c.cwd||"工作目录未提供",c.handle?"ID "+c.handle:"无执行 ID",c.job?"任务耗时 "+duration:""].filter(Boolean).join(" · ");
        if(renderedTab==="output"&&outputRefresh&&wasActive&&!isActive(c)){liveReaders.delete(c.key);outputRefresh().catch(()=>{});}
        else show();
      }
    };
    if(d.open)queueMicrotask(()=>show());
    return d;
  }
  function renderActivity(data){
    for(const n of ledger.querySelectorAll("[data-running-since]"))n.textContent=n.dataset.state+" · "+fmt(Date.now()-Number(n.dataset.runningSince));
    const groups=activityGroups(data);
    if(!activitySeeded&&groups.length){openKeys.add(groups[0].key);activitySeeded=true;}
    const lk=JSON.stringify(data);
    if(lk===ledgerKey){refreshVisibleOutputs();return;}
    ledgerKey=lk;
    // Preserve the user's disclosure state and selected tabs across snapshots.
    for(const d of ledger.querySelectorAll("details[data-key]")){if(d.open)openKeys.add(d.dataset.key);else openKeys.delete(d.dataset.key);}
    const anchor=readingAnchor();
    const existing=new Map([...ledger.children].map(n=>[n.dataset.key,n]));
    const cards=new Map([...ledger.querySelectorAll(".rt-command[data-key]")].map(n=>[n.dataset.key,n]));
    const next=[];
    const shownGroups=groups.filter((g,i)=>i<60||existing.get(g.key)?.open);
    for(const g of shownGroups){
      let d=existing.get(g.key);
      const gTitle=g.actor+" → "+g.node+(g.cwd?" · "+g.cwd:"");
      const gInfo=g.items.length+" 个执行实例 · "+g.items.filter(isActive).length+" 运行中 · "+when(g.started);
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
        if(old){old.update(c);return old;}
        return commandCard(c);
      });
      const body=d.querySelector(":scope > .rt-group-body");
      // Retain an explicitly opened historical item even if the recent-job
      // window advances past it. Its existing output stays readable.
      const present=new Set(items.map(n=>n.dataset.key));
      for(const old of [...body.children])if(old.open&&!present.has(old.dataset.key)&&!groups.some(x=>x.items.some(c=>c.key===old.dataset.key))){items.push(old);}
      reconcile(body,items);next.push(d);
    }
    for(const old of existing.values())if(old.dataset.key&&old.open&&!next.includes(old)&&old.querySelector(".rt-command[open]"))next.push(old);
    if(!next.length)next.push(row("还没有执行记录","从任意已接入 AI 发起调用后显示真实执行记录。"));
    reconcile(ledger,next);
    const currentKeys=new Set(groups.flatMap(g=>g.items.map(c=>c.key)));
    for(const n of ledger.querySelectorAll(".rt-command[data-key]"))currentKeys.add(n.dataset.key);
    for(const k of groupMembership.keys())if(!currentKeys.has(k))groupMembership.delete(k);
    restoreAnchor(anchor);
    refreshVisibleOutputs();
  }
  async function poll(g){
    if(!shown()||busy===g||g!==generation)return;
    busy=g;
    try{const data=await ctx.api("/plugins/routing/activity");if(g!==generation||!shown())return;render(data.calls);renderActivity(data);indicator.textContent="● 实时";indicator.className="rt-live";}
    catch(e){if(g===generation){indicator.textContent="连接异常";indicator.className="rt-live bad";summary.textContent=e.message;}}
    finally{if(busy===g)busy=0;if(g===generation&&shown())timer=setTimeout(()=>poll(g),500);}
  }
  function open(){if(!main||visible)return;visible=true;seeded=false;previous.clear();roster="";wireKey="";ledgerKey="";poll(++generation);}
  function close(){visible=false;generation++;clearTimeout(timer);timer=0;stopFlight();busy=0;}
  function mount(n){
    main=n;stage=n.querySelector(".rt-stage");agents=n.querySelector(".rt-srcs");terminals=n.querySelector(".rt-dsts");hub=n.querySelector(".rt-hub");carriers=n.querySelector(".rt-carriers");gateways=n.querySelector(".rt-gateways");wires=n.querySelector(".rt-wires");sky=n.querySelector(".rt-sky");
    ledger=n.querySelector(".rt-ledger");summary=n.querySelector(".rt-summary");indicator=n.querySelector(".rt-live");clock=n.querySelector(".rt-clock");delivery=n.querySelector(".rt-delivery");
    n.querySelector(".rt-refresh").onclick=()=>{close();open();};
    layoutObserver?.disconnect();layoutObserver=new ResizeObserver(relayout);layoutObserver.observe(stage);
  }
  const visibility=()=>{if(document.hidden)close();else if(main?.isConnected&&!main.hidden)open();};
  const resize=()=>relayout();
  const onConnections=e=>{connectionSnapshot={data:e.detail,received:Date.now()};};
  document.addEventListener("magterm:connection-snapshot",onConnections);
  document.addEventListener("visibilitychange",visibility);
  window.addEventListener("resize",resize);
  ctx.onDispose(()=>{close();detailsCache.clear();outputCache.clear();liveReaders.clear();groupMembership.clear();openKeys.clear();tabs.clear();selectedCalls.clear();layoutObserver?.disconnect(); document.removeEventListener("visibilitychange",visibility); window.removeEventListener("resize",resize);document.removeEventListener("magterm:connection-snapshot",onConnections);});
  ctx.slots.add("page",{
    key:"routing",title:"调用走向图",icon:'<path d="M3 10h5l4-5h5M8 10l4 5h5M14.5 3l2.5 2-2.5 2M14.5 13l2.5 2-2.5 2" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>',
    html:`<div class="ag-lead"><span>实时观察智能体与执行终端之间的调用。</span><button class="secondary rt-refresh">刷新</button></div>
      <section class="rt"><div class="rt-head"><strong>每一次调用，都有迹可循</strong><span class="rt-live">等待连接</span></div>
      <div class="rt-summary">正在读取网关调用记录…</div><p class="rt-note rt-delivery">隧道交付：等待统计</p><div class="rt-stage"><svg class="rt-wires"></svg><div class="rt-srcs"></div><div class="rt-node rt-hub"><span class="rt-bird"></span><b>Magterm</b><small>这台电脑</small></div><div class="rt-carriers" hidden></div><div class="rt-gateways" hidden></div><div class="rt-dsts"></div><svg class="rt-sky"></svg></div>
      <div class="rt-foot"><span><i class="rt-legend-dot"></i> 请求　<i class="rt-legend-dot returned"></i> 返回　<i class="rt-legend-dot failed"></i> 失败</span><span class="rt-clock"></span></div></section>
      <div class="ag-lead"><strong>执行记录</strong><span>按 AI、节点和工作目录归组 · 活动间隔 5 分钟 · 非 AI 待办</span></div><div class="rt-ledger"></div><p class="rt-note">命令和文本可能含敏感信息，仅管理员可查看。调用明细仅本次网关运行期间最近 256 条；环境变量、输入流、任意能力参数及非文本响应不记录。历史任务复用原有日志。</p>
      <p class="rt-note">飞行按实际选中的逻辑路由展示，并非逐包网络测量。节点已选择不代表进程已启动；调用已返回不代表后台任务已结束。任务生命周期见下方执行记录。</p>`,
    mount,open,close
  });
});
