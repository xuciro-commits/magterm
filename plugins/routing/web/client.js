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
  let seeded=false, busy=0, connectionSnapshot=null, delivery;
  const motion=()=>!matchMedia("(prefers-reduced-motion: reduce)").matches;
  const shown=()=>visible && main && !main.hidden && !document.hidden;
  const stopFlight=()=>{ if(raf) cancelAnimationFrame(raf); raf=0; flights.clear(); waiting.clear(); outbound.clear(); sky?.replaceChildren(); };
  function cards(rows) {
    const prioritized=[...rows].sort((a,b)=>Number(!b.ended)-Number(!a.ended)||b.id-a.id);
    const left=[...new Set(prioritized.map(r=>r.actor))].slice(0,4);
    const right=[...new Set(prioritized.filter(r=>r.routed).map(r=>r.node))].slice(0,4);
    const mid1=[...new Set(prioritized.flatMap(r=>(r.hops||[]).filter(h=>h==="中继"||h==="SSH 隧道")))].slice(0,4);
    const mid2=[...new Set(prioritized.flatMap(r=>(r.hops||[]).filter(h=>h!=="中继"&&h!=="SSH 隧道")))].slice(0,4);
    const next=JSON.stringify([left,right,mid1,mid2]); if(next===roster) return;
    roster=next;
    function card(name,kind) {
      const n=el("div","rt-node rt-"+kind); n.dataset.name=name;
      if(kind==="src") { const dot=el("i","rt-agent-dot"); dot.style.background=color(name); n.append(dot); }
      else n.append(el("span","rt-terminal-icon","⌘"));
      n.append(el("b","",name),el("small","",kind==="src"?"智能体":kind==="carrier"?"连接承载":kind==="gateway"?"远端网关":name==="local"?"本机执行终端":"远程执行终端")); return n;
    }
    agents.replaceChildren(...left.map(n=>card(n,"src")));
    terminals.replaceChildren(...right.map(n=>card(n,"dst")));
    carriers.replaceChildren(...mid1.map(n=>card(n,"carrier")));
    gateways.replaceChildren(...mid2.map(n=>card(n,"gateway")));
    carriers.hidden=!mid1.length;gateways.hidden=!mid2.length;
    stage.classList.toggle("has-carrier",!!mid1.length);stage.classList.toggle("has-gateway",!!mid2.length);
    if(!left.length) agents.append(el("span","rt-empty","暂无调用"));
    if(!right.length) terminals.append(el("span","rt-empty","暂无已选择节点"));
    drawWires();
  }
  function find(col,name){return [...col.children].find(n=>n.dataset.name===name);}
  function edge(n,side){
    if(!n)return null; const b=n.getBoundingClientRect(),s=stage.getBoundingClientRect();
    return {x:(side==="left"?b.left:b.right)-s.left,y:(b.top+b.bottom)/2-s.top};
  }
  function curve(a,b){const dx=(b.x-a.x)*.5;return `M${a.x} ${a.y} C${a.x+dx} ${a.y} ${b.x-dx} ${b.y} ${b.x} ${b.y}`;}
  function drawWires(){
    if(!shown())return;
    wires.replaceChildren();
    for(const n of agents.children){const a=edge(n,"right"),b=edge(hub,"left");if(n.dataset.name&&a&&b) wires.append(svg("path",{d:curve(a,b)}));}
    const seen=new Set();
    for(const r of previous.values()){
      if(!r.routed)continue;
      const chain=routeNodes(r);
      if(!chain)continue;
      for(let i=0;i<chain.length-1;i++){
        const k=[chain[i].dataset.name||"@root",chain[i+1].dataset.name||"@root"].join("\u0000");if(seen.has(k))continue;seen.add(k);
        const a=edge(chain[i],"right"),b=edge(chain[i+1],"left");
        if(a&&b)wires.append(svg("path",{d:curve(a,b)}));
      }
    }
  }
  function routeNodes(r){
    const hops=(r.hops||[]).map(h=>find(carriers,h)||find(gateways,h));
    const end=find(terminals,r.node);
    const chain=[hub,...hops,end];return chain.every(Boolean)?chain:null;
  }
  // Selected logical hops, not inferred packet-level network telemetry.
  function routePath(r,back,through){
    const src=find(agents,r.actor),chain=through?routeNodes(r):[hub];
    if(!src||!chain)return null;
    const points=[src,...chain];let d="";
    for(let i=0;i<points.length-1;i++){
      const a=edge(points[i],"right"),b=edge(points[i+1],"left");
      if(i>0){
        const l=edge(points[i],"left"),top=points[i].getBoundingClientRect().top-stage.getBoundingClientRect().top-8;
        d+=` C${l.x} ${top} ${a.x} ${top} ${a.x} ${a.y}`;
      }
      d+=(i===0?curve(a,b):" "+curve(a,b).replace(/^M[^C]+/,""));
    }
    const path=svg("path",{d,visibility:"hidden",fill:"none"});sky.append(path);return {path,back};
  }
  // Original Magpie principle: the carried dot is the beak tip; reverse
  // direction and bank gently using the path's tangent.
  function pose(f,t){
    const len=f.path.getTotalLength(), pos=f.back?1-t:t, at=x=>f.path.getPointAtLength(Math.max(0,Math.min(len,x)));
    const d=6+pos*Math.max(0,len-12), pt=at(d), a=at(d-3),b=at(d+3),vx=(b.x-a.x)*(f.back?-1:1),vy=(b.y-a.y)*(f.back?-1:1);
    const bank=Math.max(-24,Math.min(24,Math.atan2(vy,Math.abs(vx))*180/Math.PI));
    f.dot.setAttribute("cx",pt.x);f.dot.setAttribute("cy",pt.y);
    f.bird.setAttribute("transform",`translate(${pt.x.toFixed(1)} ${pt.y.toFixed(1)}) scale(${vx<0?-1:1} 1) rotate(${bank.toFixed(1)})`);
  }
  function carrier(){
    const b=svg("g",{class:"rt-flier"});
    // Magterm's distinct tern silhouette; wing motion adapted from Magpie.
    b.innerHTML='<g class="rt-lift"><path class="tail" d="M-34 9 -25 -3 -35 -2 -17 -8 -15 3Z"/><path class="body" d="M-24 -3 Q-13 -10 -8 -5 Q-5 -10 -1 -5 L3 -2 -6 0 Q-10 6 -24 -3Z"/><g class="wing near"><path d="M-21 -1 Q-24 -14 -31 -28 Q-13 -19 -9 -6 L-11 0Z"/></g></g>';
    return b;
  }
  function clearWait(k){const w=waiting.get(k);w?.dot.remove();waiting.delete(k);}
  function hold(r){
    if(r.ended || !r.routed)return;
    const k=key(r), n=find(terminals,r.node),p=edge(n,"left");if(!p)return;
    if(waiting.has(k))return;
    const dot=svg("circle",{class:"pkt held",r:4.5,cx:p.x-6,cy:p.y});dot.style.setProperty("--agent",color(r.actor));sky.append(dot);waiting.set(k,{dot,r});
  }
  function animate(r,back,through,onEnd){
    const route=routePath(r,back,through);
    if(!route||!motion()){route?.path.remove();onEnd?.();return;}
    const dot=svg("circle",{r:4.5,class:"pkt"+(back?" back":"")+(r.phase==="failed"?" err":"")});
    dot.style.setProperty("--agent",color(r.actor));const bird=carrier();sky.append(bird,dot);
    const f={...route,dot,bird,t0:performance.now(),ms:through?1100+350*(r.hops||[]).length:560,onEnd};flights.set(f,f);
    pose(f,0); if(!raf)raf=requestAnimationFrame(frame);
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
  function play(r,old){
    const k=key(r);
    if(!old){
      outbound.add(k);
      animate(r,false,r.routed,()=>{
        outbound.delete(k);
        const latest=previous.get(k)||r;
        if(latest.ended){clearWait(k);animate(latest,true,latest.routed);}
        else if(latest.routed)hold(latest);
      });
    }else if(!old.ended&&r.ended){
      clearWait(k);if(!outbound.has(k))animate(r,true,r.routed);
    }else if(!old.routed&&r.routed&&!outbound.has(k)){
      outbound.add(k); animate(r,false,true,()=>{outbound.delete(k); const latest=previous.get(k)||r; if(latest.ended)animate(latest,true,true);else hold(latest);});
    }
  }
  function render(rows){
    const recent=rows.slice().reverse(), next=new Map(rows.map(r=>[key(r),r]));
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
    if(!seeded){for(const r of rows)if(!r.ended)hold(r);seeded=true;}
    else for(const r of rows) {
      const old=previousForRender.get(key(r));if(!old||old.phase!==r.phase)play(r,old);
    }
    for(const [k] of waiting)if(!next.has(k)||next.get(k).ended)clearWait(k);
    previous=next;
    ledger.replaceChildren(...recent.slice(0,50).map(r=>{
      const right=el("div","rt-result "+(r.phase==="failed"?"bad":r.ended?"ok":"pending"),status(r));
      if(r.ended)right.append(el("small","",(r.ended-r.started)+" ms"));
      const n=row(r.actor+"  →  "+(r.routed?[...(r.hops||[]),r.node].join(" → "):"网关"),r.tool+" · "+new Date(r.started).toLocaleTimeString("zh-CN"),right);
      return n;
    }));
    if(!recent.length)ledger.append(row("还没有路由记录","从任意已接入智能体发起 exec、session 或 io 调用后，这里会显示真实记录。"));
  }
  async function poll(g){
    if(!shown()||busy===g||g!==generation)return;
    busy=g;
    try{const rows=await ctx.api("/plugins/routing/trace");if(g!==generation||!shown())return;render(rows);indicator.textContent="● 实时";indicator.className="rt-live";}
    catch(e){if(g===generation){indicator.textContent="连接异常";indicator.className="rt-live bad";summary.textContent=e.message;}}
    finally{if(busy===g)busy=0;if(g===generation&&shown())timer=setTimeout(()=>poll(g),500);}
  }
  function open(){if(!main||visible)return;visible=true;seeded=false;previous.clear();roster="";poll(++generation);}
  function close(){visible=false;generation++;clearTimeout(timer);timer=0;stopFlight();busy=0;}
  function mount(n){
    main=n;stage=n.querySelector(".rt-stage");agents=n.querySelector(".rt-srcs");terminals=n.querySelector(".rt-dsts");hub=n.querySelector(".rt-hub");carriers=n.querySelector(".rt-carriers");gateways=n.querySelector(".rt-gateways");wires=n.querySelector(".rt-wires");sky=n.querySelector(".rt-sky");
    ledger=n.querySelector(".rt-ledger");summary=n.querySelector(".rt-summary");indicator=n.querySelector(".rt-live");clock=n.querySelector(".rt-clock");delivery=n.querySelector(".rt-delivery");
    n.querySelector(".rt-refresh").onclick=()=>{close();open();};
  }
  const visibility=()=>{if(document.hidden)close();else if(main?.isConnected&&!main.hidden)open();};
  const resize=()=>{if(shown()){drawWires();for(const {dot,r} of waiting.values()){const p=edge(find(terminals,r.node),"left");if(p){dot.setAttribute("cx",p.x-6);dot.setAttribute("cy",p.y);}}}};
  const onConnections=e=>{connectionSnapshot={data:e.detail,received:Date.now()};};
  document.addEventListener("magterm:connection-snapshot",onConnections);
  document.addEventListener("visibilitychange",visibility);
  window.addEventListener("resize",resize);
  ctx.onDispose(()=>{close(); document.removeEventListener("visibilitychange",visibility); window.removeEventListener("resize",resize);document.removeEventListener("magterm:connection-snapshot",onConnections);});
  ctx.slots.add("page",{
    key:"routing",title:"路由",icon:'<path d="M3 10h5l4-5h5M8 10l4 5h5M14.5 3l2.5 2-2.5 2M14.5 13l2.5 2-2.5 2" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>',
    html:`<div class="ag-lead"><span>实时观察智能体与执行终端之间的调用。</span><button class="secondary rt-refresh">刷新</button></div>
      <section class="rt"><div class="rt-head"><strong>Agent → Magterm → Terminal</strong><span class="rt-live">等待连接</span></div>
      <div class="rt-summary">正在读取网关调用记录…</div><p class="rt-note rt-delivery">隧道交付：等待统计</p><div class="rt-stage"><svg class="rt-wires"></svg><div class="rt-srcs"></div><div class="rt-node rt-hub"><span class="rt-bird"></span><b>Magterm</b><small>执行资源网关</small></div><div class="rt-carriers" hidden></div><div class="rt-gateways" hidden></div><div class="rt-dsts"></div><svg class="rt-sky"></svg></div>
      <div class="rt-foot"><span>实心 · 请求　空心 · 返回　红色 · 失败</span><span class="rt-clock"></span></div></section>
      <div class="ag-lead"><strong>最近调用</strong><span>仅记录调用元数据，不记录命令、凭证、输入或输出。</span></div><div class="list rt-ledger"></div>
      <p class="rt-note">飞行按实际选中的逻辑路由展示，并非逐包网络测量。节点已选择不代表进程已启动；调用已返回不代表后台任务已结束。任务生命周期请查看会话页面。</p>`,
    mount,open,close
  });
});
