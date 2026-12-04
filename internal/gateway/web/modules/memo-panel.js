// Shared owner memo UI, explicit refresh only. No new polling or HTML injection.
export function createMemoPanel({root, request, notify=()=>{}}) {
  if (!root) return {reset(){},refresh(){}};
  const el=(tag,text,cls)=>{const n=document.createElement(tag);if(text!==undefined)n.textContent=text;if(cls)n.className=cls;return n;};
  const kinds={followup:"待办",idea:"灵感",ops:"运维",bug:"问题",research:"研究"};
  const states={open:"待处理",triaged:"已排期",done:"已完成",archived:"已归档"};
  const form=el("form",undefined,"memo-capture");
  const title=el("input");title.placeholder="记一件事…";title.required=true;title.maxLength=200;title.setAttribute("aria-label","备忘标题");
  const body=el("textarea");body.placeholder="补充背景、验收要求（可选）";body.maxLength=4000;body.rows=2;body.setAttribute("aria-label","备忘内容");
  const select=(choices,label)=>{const x=el("select");x.setAttribute("aria-label",label);for(const [v,t] of Object.entries(choices))x.append(new Option(t,v));return x;};
  const kind=select(kinds,"备忘分类");
  const when=el("input");when.placeholder="什么时候处理（可选）";when.maxLength=120;when.setAttribute("aria-label","处理时机");
  const node=el("input");node.placeholder="节点（可选）";node.setAttribute("aria-label","备忘节点");
  const ws=el("input");ws.placeholder="工作区（可选）";ws.setAttribute("aria-label","备忘工作区");
  const cwd=el("input");cwd.placeholder="工作目录（可选）";cwd.setAttribute("aria-label","工作目录");
  const context=el("details",undefined,"memo-context");context.append(el("summary","分类与关联（可选）"),kind,when,node,ws,cwd);
  const save=el("button","记下来","primary");save.type="submit";
  const cancel=el("button","取消编辑","quiet");cancel.type="button";cancel.hidden=true;
  const actions=el("div",undefined,"memo-actions");actions.append(save,cancel);
  form.append(title,body,context,actions);
  const filters=el("form",undefined,"memo-filters");
  const status=select({active:"未结项",open:"待处理",triaged:"已排期",done:"已完成",archived:"已归档",all:"全部"},"备忘状态筛选");
  const query=el("input");query.type="search";query.placeholder="搜索备忘";query.setAttribute("aria-label","搜索备忘");
  const refreshBtn=el("button","刷新","quiet");refreshBtn.type="submit";
  filters.append(status,query,refreshBtn);
  const counts=el("p",undefined,"memo-counts");
  const list=el("div",undefined,"memo-list");
  const more=el("button","加载更多","quiet");more.type="button";more.hidden=true;
  const info=el("p",undefined,"memo-info");info.setAttribute("role","status");
  root.append(form,filters,counts,info,list,more);
  let epoch=0, version=0, next=0, editing="", loaded=false, busy=false, requestID="";
  function clearDraft(){editing="";requestID="";form.reset();save.textContent="记下来";cancel.hidden=true;}
  function reset(){const fold=root.closest("details");if(fold)fold.open=false;epoch++;version++;loaded=false;busy=false;save.disabled=false;list.replaceChildren();counts.textContent="";info.textContent="";more.hidden=true;next=0;filters.reset();clearDraft();}
  function fail(e){info.textContent=e.message||String(e);notify(info.textContent);}
  function button(text,fn){const b=el("button",text,"quiet");b.type="button";b.onclick=async()=>{b.disabled=true;try{await fn();}catch(e){fail(e);}finally{b.disabled=false;}};return b;}
  function render(m){
    const card=el("article",undefined,"memo-item");
    card.dataset.memoId=m.id;
    const header=el("div",undefined,"memo-item-header");
    header.append(el("strong",m.title),el("span",states[m.status]||m.status,"memo-state"));
    card.append(header);
    const meta=[kinds[m.kind]||m.kind,m.node,m.workspace,m.cwd,m.when_hint,m.source_worker||m.author_actor].filter(Boolean);
    card.append(el("p",meta.join(" · "),"memo-meta"));
    if(m.body)card.append(el("p",m.body,"memo-body"));
    if(m.resolution)card.append(el("p","处理结果："+m.resolution,"memo-meta"));
    const act=el("div",undefined,"memo-actions");
    const change=async(st)=>{const g=epoch;await request("/memos/"+encodeURIComponent(m.id),"PATCH",{status:st});if(g!==epoch)return;await load();};
    act.append(button("编辑",async()=>{editing=m.id;title.value=m.title;body.value=m.body||"";kind.value=m.kind;when.value=m.when_hint||"";node.value=m.node||"";ws.value=m.workspace||"";cwd.value=m.cwd||"";context.open=true;save.textContent="保存";cancel.hidden=false;title.focus();}));
    if(m.status==="open")act.append(button("排期",()=>change("triaged")));
    if(m.status==="open"||m.status==="triaged")act.append(button("结项",()=>change("done")));
    if(m.status==="done"||m.status==="archived")act.append(button("重新打开",()=>change("open")));
    if(m.status!=="archived")act.append(button("归档",()=>change("archived")));
    card.append(act);return card;
  }
  async function load(append=false){
    if(append&&!next)return;
    const g=epoch,t=++version;
    const params=new URLSearchParams({status:status.value,query:query.value,limit:"20"});
    if(append)params.set("before_seq",String(next));
    info.textContent="读取中…";
    try{
      const data=await request("/memos?"+params);
      if(g!==epoch||t!==version)return;
      if(!append){list.replaceChildren();counts.textContent="待处理 "+(data.counts?.open||0)+" · 已排期 "+(data.counts?.triaged||0)+" · 已完成 "+(data.counts?.done||0)+" · 已归档 "+(data.counts?.archived||0);}
      for(const m of data.items||[])list.append(render(m));
      if(!list.children.length)list.append(el("p","没有匹配的备忘","memo-meta"));
      next=data.next_before_seq||0;more.hidden=!data.has_more||!next;info.textContent="";loaded=true;
    }catch(e){if(g===epoch&&t===version)fail(e);}
  }
  form.addEventListener("input",()=>{requestID="";});
  form.onsubmit=async e=>{
    e.preventDefault();if(busy||!title.value.trim())return;
    busy=true;save.disabled=true;const g=epoch;
    try{
      const payload={title:title.value.trim(),body:body.value,kind:kind.value,when_hint:when.value,node:node.value,workspace:ws.value,cwd:cwd.value};
      if(editing){await request("/memos/"+encodeURIComponent(editing),"PATCH",payload);}
      else{requestID ||= "memo-ui-"+(globalThis.crypto?.randomUUID?.()||Date.now()+"-"+Math.random().toString(36).slice(2));await request("/memos","POST",{...payload,request_id:requestID});}
      if(g!==epoch)return;
      clearDraft();notify("已保存备忘");await load();
    }catch(e){if(g===epoch)fail(e);}finally{if(g===epoch){busy=false;save.disabled=false;}}
  };
  cancel.onclick=clearDraft;
  filters.onsubmit=e=>{e.preventDefault();load();};
  status.onchange=()=>load();
  more.onclick=()=>load(true);
  root.closest("details")?.addEventListener("toggle",e=>{if(e.currentTarget.open&&!loaded)load();});
  return {reset,refresh:()=>load()};
}
