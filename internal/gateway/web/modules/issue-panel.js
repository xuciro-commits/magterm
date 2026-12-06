import {createIssueMiningDrawer} from "./issue-mining.js";
// One local Issues surface for desktop and mobile. Text from users, agents and
// traces is always rendered as text; no report HTML is interpreted.
export function createIssuePanel({root,request,notify=()=>{}}){
 if(!root)return{reset(){},refresh(){}};
 const el=(tag,text,cls)=>{const e=document.createElement(tag);if(text!==undefined)e.textContent=text;if(cls)e.className=cls;return e;};
 const btn=(text,fn,cls="quiet")=>{const e=el("button",text,cls);e.type="button";e.onclick=async()=>{if(e.disabled)return;e.disabled=true;try{await fn();}catch(err){fail(err);}finally{e.disabled=false;}};return e;};
 const input=(name,placeholder="",value="",tag="input")=>{const e=el(tag);e.setAttribute("aria-label",name);e.placeholder=placeholder;e.value=value;if(tag==="textarea")e.rows=4;return e;};
 const select=(name,options,value="")=>{const e=el("select");e.setAttribute("aria-label",name);for(const [k,v] of options)e.append(new Option(v,k));e.value=value;return e;};
 const fmt=t=>t?new Date(t).toLocaleString():"";
 const types=[["followup","task"],["bug","bug"],["idea","enhancement"],["ops","ops"],["research","research"]];
 const reviewLabels={pending:"待审核",approved:"已准入",deferred:"已暂缓",rejected:"已拒绝"};
 const relationLabels={batch:"一起做",depends_on:"前置依赖",blocks:"前置阻塞",duplicate:"重复",duplicated_by:"被标重复",related:"相关"};
 const kindLabel=k=>types.find(x=>x[0]===k)?.[1]||k;
 const closed=m=>["done","archived"].includes(m.status);
 const labels=m=>[...new Set([kindLabel(m.kind),...(m.issue?.labels||[])])].filter(Boolean);
 const assigneeName=id=>!id?"未领取":id==="owner"?"我":id;
 const stateText=m=>closed(m)?"Closed":m.issue?.review_state==="pending"?"待审核":m.issue?.review_state==="deferred"?"已暂缓":m.issue?.fix_commit?"待发版":m.issue?.assignee?"处理中":"Open";
 const uuid=()=>globalThis.crypto?.randomUUID?.()||Date.now()+"-"+Math.random().toString(36).slice(2);
 const heading=el("div",undefined,"issue-heading"),headActions=el("div",undefined,"issue-heading-actions");
 heading.append(el("h2","Issues"),headActions);
 const mining=createIssueMiningDrawer({request,notify,onOpenIssue:id=>showDetail(id)});
 const mineBtn=btn("能力挖掘",()=>{mining.toggle();},"quiet");
 const newBtn=btn("New issue",()=>showCreate(),"primary issue-new");
 headActions.append(mineBtn,newBtn);
 const listView=el("div",undefined,"issue-list-view"),detail=el("div",undefined,"issue-detail");
 detail.hidden=true;
 const filters=el("form",undefined,"issue-filters");
 const search=input("搜索 Issues","搜索标题、内容或 #编号");search.type="search";
 const label=input("标签筛选","Label");
 const reviewFilter=select("审核状态筛选",[["","审核 · 全部"],["pending","待审核"],["approved","已准入"],["deferred","已暂缓"],["rejected","已拒绝"]]);
 const assignee=select("领取人筛选",[["","Assignee · 全部"]]);
 const filterBtn=el("button","搜索","quiet");filterBtn.type="submit";filters.append(search,label,reviewFilter,assignee,filterBtn);
 const box=el("div",undefined,"issue-list-box"),bar=el("div",undefined,"issue-list-bar");
 const open=btn("○ Open",()=>changeState("open"),"issue-tab"),done=btn("✓ Closed",()=>changeState("closed"),"issue-tab");
 const refresh=btn("刷新",()=>load(),"quiet");bar.append(open,done,el("span",undefined,"issue-spacer"),refresh);
 const list=el("div",undefined,"issue-rows"),more=btn("加载更多 Issues",()=>load(true)),reviewMore=btn("加载更多待审",()=>loadReviewMore());
 more.hidden=reviewMore.hidden=true;box.append(bar,list,more,reviewMore);listView.append(filters,box);
 const info=el("div",undefined,"issue-info");info.setAttribute("role","status");
 root.append(heading,info,mining.element,listView,detail);
 let epoch=0,revision=0,state="open",next=0,reviewNext=0,selected="",loaded=false,workers=[];
 function fail(err){info.textContent=err.message||String(err);notify(info.textContent);}
 function reset(){epoch++;revision++;loaded=false;selected="";state="open";next=reviewNext=0;workers=[];search.value=label.value=reviewFilter.value="";assignee.replaceChildren(new Option("Assignee · 全部",""));list.replaceChildren();detail.replaceChildren();info.textContent="";more.hidden=reviewMore.hidden=true;detail.hidden=true;listView.hidden=false;mineBtn.hidden=newBtn.hidden=false;mining.toggle(false);}
 function badge(t,cls="issue-label"){return el("span",t,cls);}
 function location(m){return [m.workspace,m.node,m.cwd].filter(Boolean).join(" · ");}
 function renderIssue(m){
  const row=el("article",undefined,"issue-row");row.dataset.issueId=m.id;
  const icon=el("span",closed(m)?"✓":"○","issue-icon "+(closed(m)?"closed":"open"));
  const body=el("div",undefined,"issue-row-body"),line=el("div",undefined,"issue-row-title");
  line.append(btn(m.title,()=>showDetail(m.id),"issue-title-link"));for(const x of labels(m))line.append(badge(x));
  if(m.issue?.review_state&&m.issue.review_state!=="approved")line.append(badge(reviewLabels[m.issue.review_state]||m.issue.review_state,"issue-label ready"));
  if(m.issue?.relations?.length)line.append(badge("关联×"+m.issue.relations.length,"issue-label"));
  if(!closed(m)&&m.issue?.fix_commit)line.append(badge("待发版","issue-label ready"));
  const meta=el("div","#"+m.seq+" · "+assigneeName(m.source_worker||m.author_actor||"owner")+" · "+fmt(m.created_at),"issue-meta");
  body.append(line,meta);const who=el("span",m.issue?.assignee?assigneeName(m.issue.assignee):"","issue-assignee");who.title=assigneeName(m.issue?.assignee);
  row.append(icon,body,who);return row;
 }
 const source=o=>o.gateway_context?.identity_kind==="auto_andon"?"自动安灯":"AI 反馈";
 const obsTitle=o=>(o.agent_report?.body||o.owner_triage?.signature_hint||o.id).trim().split("\n")[0].slice(0,140);
 function renderReview(o){
  const row=el("article",undefined,"issue-row review");row.dataset.observationId=o.id;
  const body=el("div",undefined,"issue-row-body"),line=el("div",undefined,"issue-row-title");
  line.append(btn(obsTitle(o),()=>showReview(o.id),"issue-title-link"),badge("待审"),badge(source(o)));
  if(o.owner_triage?.regressed_from_ref)line.append(badge("复发","issue-label ready"));
  if(["dismissed","verified"].includes(o.owner_triage?.status))line.replaceChildren(btn(obsTitle(o),()=>showReview(o.id),"issue-title-link"),badge("已归档反馈"),badge(source(o)));
  body.append(line,el("div",o.id+" · "+(o.gateway_context?.worker_id||o.gateway_context?.actor||"")+" · "+fmt(o.created_at),"issue-meta"));
  row.append(el("span",["dismissed","verified"].includes(o.owner_triage?.status)?"✓":"○","issue-icon review"),body);return row;
 }
 function queryParams(){return new URLSearchParams({status:state,query:search.value.trim(),label:label.value.trim(),review_state:reviewFilter.value,assignee:assignee.value,limit:"30",review:"1"});}
 async function load(append=false){
  if(append&&!next)return;
  const g=epoch,t=++revision,q=queryParams();if(append)q.set("before_seq",String(next));
  info.textContent="";if(!append&&!loaded)info.textContent="读取 Issues…";
  try{
   const data=await request("/issues?"+q);
   if(g!==epoch||t!==revision||selected)return;
   const counts=data.counts||{};
   if(!append){
    list.replaceChildren();open.textContent="○ "+((counts.open||0)+(counts.triaged||0))+" Open";done.textContent="✓ "+((counts.done||0)+(counts.archived||0))+" Closed";
    open.setAttribute("aria-pressed",String(state==="open"));done.setAttribute("aria-pressed",String(state==="closed"));
    reviewNext=data.review?.next_before||0;
    const reviews=data.review?.items||[];
    if(reviews.length){
     const summary=el("div",(state==="open"?"待审反馈":"已归档反馈")+" · "+(data.review?.total||reviews.length),"issue-review-summary");
     summary.dataset.reviewSummary="1";list.append(summary,...reviews.map(renderReview));
    }
    more.hidden=reviewMore.hidden=true;
   }
   list.append(...(data.items||[]).map(renderIssue));
   if(!list.children.length)list.append(el("p","没有匹配的 Issues","issue-empty"));
   next=data.next_before_seq||0;more.hidden=!data.has_more||!next;reviewMore.hidden=!reviewNext;loaded=true;info.textContent="";
   if(!append)refreshWorkers().catch(()=>{});
  }catch(e){if(g===epoch&&t===revision)fail(e);}
 }
 async function refreshWorkers(){
  const g=epoch;const data=await request("/issues/assignees");if(g!==epoch)return;
  workers=data||[];const value=assignee.value;
  assignee.replaceChildren(new Option("Assignee · 全部",""),...workers.map(x=>new Option(x.title===x.id?x.id:x.title+" · "+x.id,x.id)));
  if(value&&!workers.some(x=>x.id===value))assignee.append(new Option(value,value));assignee.value=value;
 }
 async function loadReviewMore(){
  const g=epoch,t=revision;if(!reviewNext)return;
  const q=new URLSearchParams({state,query:search.value.trim(),limit:"20",before_seq:String(reviewNext)});
  const r=await request("/issues/observations?"+q);if(g!==epoch||t!==revision||selected)return;
  const rows=(r.items||[]).map(renderReview),last=[...list.querySelectorAll("[data-observation-id]")].at(-1);
  if(last)last.after(...rows);else list.prepend(...rows);
  reviewNext=r.next_before||0;reviewMore.hidden=!reviewNext;
 }
 function changeState(v){state=v;return load();}
 function goBack(){selected="";revision++;detail.hidden=true;detail.replaceChildren();listView.hidden=false;mineBtn.hidden=newBtn.hidden=false;return load();}
 function beginDetail(id){selected=id;revision++;detail.hidden=false;listView.hidden=true;mineBtn.hidden=newBtn.hidden=true;mining.toggle(false);detail.replaceChildren();info.textContent="";}
 const field=(name,e)=>{const w=el("label",undefined,"issue-field");w.append(el("span",name),e);return w;};
 function formIssue(m={},submit){
  const f=el("form",undefined,"issue-form");
  const title=input("Issue 标题","Title",m.title||"");title.required=true;title.maxLength=200;
  const body=input("Issue 描述","描述问题、复现步骤和验收要求",m.body||"","textarea");body.maxLength=4000;
  const kind=select("Issue 类型",types,m.kind||"followup");
  const tags=input("Issue 标签","用逗号分隔标签",m.issue?.labels?.join(", ")||"");
  const ws=input("Issue 工作区","工作区（可选）",m.workspace||"");
  const node=input("Issue 节点","节点（可选）",m.node||"");
  const cwd=input("Issue 目录","工作目录（可选）",m.cwd||"");
  const when=input("Issue 处理时机","可选",m.when_hint||"");
  const optional=el("details",undefined,"issue-extra");optional.append(el("summary","关联工作区、节点与处理时机"),field("工作区",ws),field("节点",node),field("目录",cwd),field("处理时机",when));
  let assignMe=null;
  if(!m.id){
   assignMe=el("input");assignMe.type="checkbox";assignMe.setAttribute("aria-label","创建后挂给我");
   const wrap=el("label",undefined,"issue-check");wrap.append(assignMe,el("span"," 创建后直接挂给我"));
   f.append(field("Title",title),field("Description",body),field("Type",kind),field("Labels",tags),wrap,optional);
  }else{
   f.append(field("Title",title),field("Description",body),field("Type",kind),field("Labels",tags),optional);
  }
  const go=el("button",m.id?"保存":"Create issue","primary");go.type="submit";
  f.append(go);
  let requestID=uuid();f.addEventListener("input",()=>{requestID=uuid();});
  f.onsubmit=async e=>{e.preventDefault();if(go.disabled||!title.value.trim())return;go.disabled=true;
   try{await submit({title:title.value.trim(),body:body.value,kind:kind.value,labels:tags.value.split(/[,，]/).map(x=>x.trim()).filter(Boolean),workspace:ws.value.trim(),node:node.value.trim(),cwd:cwd.value.trim(),when_hint:when.value.trim(),...(assignMe?{assign_owner:assignMe.checked}:{})},requestID);}catch(err){fail(err);}finally{go.disabled=false;}
  };return f;
 }
 function showCreate(){
  beginDetail("new");
  detail.append(btn("← Issues",goBack),el("h2","New issue"),formIssue({},async({assign_owner,...payload},id)=>{
   const r=await request("/issues","POST",{...payload,request_id:"issue-ui-"+id});
   if(assign_owner)await request("/issues/"+encodeURIComponent(r.issue.id),"PATCH",{action:"assign",assignee:"owner"});
   notify("已创建 #"+r.issue.seq);await showDetail(r.issue.id);
  }));
 }
 function evidenceCard(o){
  const card=el("details",undefined,"issue-evidence");card.append(el("summary",o.id+" · "+source(o)+" · "+(o.owner_triage?.status||"")));
  const gw=o.gateway_context||{},ar=o.agent_report||{},tri=o.owner_triage||{};
  card.append(el("p",ar.body||"","issue-body"));
  const fields=[["来源",gw.worker_id||gw.actor],["版本",gw.product_version],["节点",gw.node],["目录已显式关联",gw.explicit_cwd_set?"是":""],["协议",gw.protocol_version],["目录状态",gw.catalog_state],["类型",ar.kind],["意图",ar.intent],["临时绕行",ar.workaround],["预期",ar.expectation],["假设",ar.hypothesis],["签名",tri.signature_hint],["聚类",tri.cluster_key],["备注",tri.notes],["关联事项",tri.resolution_ref],["时间",fmt(o.created_at)]];
  const dl=el("dl",undefined,"issue-evidence-fields");for(const [k,v] of fields){if(v)dl.append(el("dt",k),el("dd",String(v)));}
  card.append(dl);
  if(tri.scores&&Object.keys(tri.scores).length)card.append(el("p",Object.entries(tri.scores).map(([k,v])=>k+": "+v).join(" · "),"issue-meta"));
  const calls=o.sanitized_traces?.calls||[];
  if(calls.length){
   const trace=el("details",undefined,"issue-extra");trace.append(el("summary","调用轨迹 · "+calls.length+" 条"));
   for(const c of calls)trace.append(el("p",[c.offset_ms!=null?c.offset_ms+"ms":"",c.tool,[c.capability,c.operation].filter(Boolean).join("/"),c.node,c.phase,c.return_state,c.exit_code!=null?"exit="+c.exit_code:"",c.waited_ms!=null?"wait="+c.waited_ms+"ms":"",c.err_class].filter(Boolean).join(" · "),"issue-meta"));
   card.append(trace);
  }
  return card;
 }
 async function showReview(id){
  beginDetail("review:"+id);const g=epoch,t=revision;
  try{
   const o=await request("/issues/observations/"+encodeURIComponent(id));if(g!==epoch||t!==revision)return;
   detail.append(btn("← Issues",goBack),el("h2",obsTitle(o)),el("p",source(o)+" · "+o.id+" · 原始证据仅主人可见","issue-meta"));
   const card=evidenceCard(o);card.open=true;detail.append(card);
   const st=o.owner_triage?.status,ref=o.owner_triage?.resolution_ref,regRef=o.owner_triage?.regressed_from_ref;
   if(regRef)detail.append(btn("查看原已关闭 Issue（复发来源）",()=>showDetail(regRef),"quiet"));
   if(ref){detail.append(btn("查看关联 Issue",()=>showDetail(ref),"primary"));return;}
   if(["dismissed","verified"].includes(st)){
    detail.append(btn("重新打开",async()=>{await request("/issues/observations/"+encodeURIComponent(id),"PATCH",{status:"captured"});await showReview(id);},"primary"));return;
   }
   const title=input("反馈 Issue 标题","Title",obsTitle(o));title.required=true;title.maxLength=200;
   const body=input("反馈 Issue 描述","填写可共享的审阅后描述","","textarea");body.maxLength=4000;
   const ws=input("反馈工作区","工作区（可选）");
   const f=el("form",undefined,"issue-form"),go=el("button","Create issue","primary");go.type="submit";
   f.append(el("h3","建立 Issue"),field("Title",title),field("Description（仅共享你填写的内容）",body),field("Workspace",ws),go);
   f.onsubmit=async e=>{e.preventDefault();if(go.disabled||!title.value.trim())return;go.disabled=true;try{
    const r=await request("/issues/observations/"+encodeURIComponent(id),"POST",{title:title.value.trim(),body:body.value,workspace:ws.value.trim()});notify("已建立 #"+r.issue.seq);await showDetail(r.issue.id);
   }catch(err){fail(err);}finally{go.disabled=false;}};
   const link=input("归入已有 Issue","输入 #编号 或 Issue ID");
   const actions=el("div",undefined,"issue-actions");
   actions.append(link,btn("归入已有 Issue",async()=>{if(!link.value.trim())throw Error("请先填写 Issue 编号");await request("/issues/observations/"+encodeURIComponent(id),"PATCH",{issue_id:link.value.trim()});await showDetail(link.value.trim());}),btn("忽略反馈",async()=>{await request("/issues/observations/"+encodeURIComponent(id),"PATCH",{status:"dismissed"});await goBack();}));
   detail.append(f,actions);
  }catch(e){if(g===epoch&&t===revision)fail(e);}
 }
 const actionText={claimed:"领取",assigned:"指派",unclaimed:"取消领取",reviewed:"审核",linked:"建立关联",unlinked:"解除关联",comment:"评论",edited:"编辑",ready:"标记待发版",closed:"关闭",released:"正式发布关闭",reopened:"重新打开"};
 async function showDetail(id){
  beginDetail(id);const g=epoch,t=revision;
  try{
   const data=await request("/issues/"+encodeURIComponent(id));if(g!==epoch||t!==revision)return;
   const m=data.issue,meta=m.issue||{};selected=m.id;
   const head=el("div",undefined,"issue-detail-title");
   head.append(el("h2",m.title),el("span","#"+m.seq,"issue-number"));
   const strip=el("div",undefined,"issue-detail-meta");
   strip.append(badge(stateText(m),"issue-state "+(closed(m)?"closed":"open")),el("span",(m.source_worker||m.author_actor)+" opened · "+fmt(m.created_at),"issue-meta"));
   const update=async action=>{await request("/issues/"+encodeURIComponent(m.id),"PATCH",action);await showDetail(m.id);};
   const content=el("div",undefined,"issue-detail-columns"),main=el("div",undefined,"issue-main"),side=el("aside",undefined,"issue-side");
   const description=el("article",undefined,"issue-description");
   description.append(el("div",(m.source_worker||m.author_actor)+" · 描述","issue-comment-head"),el("p",m.body||"（暂无描述）","issue-body"));
   if(m.resolution)description.append(el("p","历史处理结果："+m.resolution,"issue-body"));
   if(location(m))description.append(el("p",location(m),"issue-meta"));
   if(m.when_hint)description.append(el("p","处理时机："+m.when_hint,"issue-meta"));
   if(meta.candidate_fingerprint)description.append(el("p","候选指纹："+meta.candidate_fingerprint,"issue-meta"));
   const edit=el("details",undefined,"issue-extra");edit.append(el("summary","Edit issue"),formIssue(m,async(payload)=>update({action:"edit",...payload})));description.append(edit);main.append(description);
   if(data.observations?.length){const group=el("section",undefined,"issue-evidence-group");group.append(el("h3","关联证据 · "+data.observations.length));for(const o of data.observations)group.append(evidenceCard(o));main.append(group);}
   const timeline=el("div",undefined,"issue-timeline");
   const eventNode=e=>{const row=el("article",undefined,"issue-event");row.append(el("div",assigneeName(e.actor)+" · "+(actionText[e.action]||e.action)+" · "+fmt(e.at),"issue-comment-head"));if(e.body)row.append(el("p",e.body,"issue-body"));return row;};
   timeline.append(...[...(data.events||[])].reverse().map(eventNode));
   if(data.next_before){
    let cursor=data.next_before;const older=btn("加载较早记录",async()=>{
     const r=await request("/issues/"+encodeURIComponent(m.id)+"?before_seq="+cursor);
     if(g!==epoch||t!==revision)return;older.after(...[...(r.events||[])].reverse().map(eventNode));cursor=r.next_before||0;older.hidden=!cursor;
    });timeline.prepend(older);
   }
   main.append(timeline);
   const comment=input("Issue 评论","Leave a comment","","textarea");comment.maxLength=4000;comment.required=true;
   const cf=el("form",undefined,"issue-form"),cb=el("button","Comment","primary");cb.type="submit";
   const cfBtns=el("div",undefined,"issue-actions");cfBtns.append(cb);
   if(!closed(m)&&!meta.fix_commit){
    cfBtns.append(btn("完成并关闭",()=>update({action:"close",reason:"completed",evidence:comment.value.trim()}),"quiet"));
   }
   cf.append(comment,cfBtns);
   cf.onsubmit=async e=>{e.preventDefault();if(cb.disabled||!comment.value.trim())return;cb.disabled=true;try{await update({action:"comment",comment:comment.value});}catch(err){fail(err);}finally{cb.disabled=false;}};
   main.append(cf);
   side.append(el("h3","审核状态"),el("p",reviewLabels[meta.review_state||"approved"]||"已准入","issue-meta"));
   const reviewBtns=el("div",undefined,"issue-actions");
   if(meta.review_state&&meta.review_state!=="approved")reviewBtns.append(btn("准入开发",()=>update({action:"review",review_state:"approved",evidence:comment.value.trim()}),"primary"));
   if(!closed(m)&&meta.review_state!=="deferred")reviewBtns.append(btn("暂缓",()=>update({action:"review",review_state:"deferred",evidence:comment.value.trim()}),"quiet"));
   if(!closed(m))reviewBtns.append(btn("拒绝不做",()=>update({action:"review",review_state:"rejected",evidence:comment.value.trim()}),"quiet"));
   if(reviewBtns.children.length)side.append(reviewBtns);
   side.append(el("h3","关联事项"));
   if(meta.relations?.length){
    for(const rel of meta.relations){
     const row=el("div",undefined,"issue-actions");
     const tagText=(relationLabels[rel.kind]||rel.kind)+" · #"+(rel.seq||rel.target)+(rel.title?" "+rel.title:"");
     row.append(btn(tagText,()=>showDetail(rel.target),"issue-title-link"),btn("解除",()=>update({action:"unlink",target_id:rel.target}),"quiet"));
     side.append(row);
    }
   }else side.append(el("p","暂无关联事项","issue-meta"));
   const relKind=select("关联类型",[["batch","一起做（同批开发）"],["depends_on","前置依赖"],["duplicate","重复事项"],["related","相关事项"]],"batch");
   const relTarget=input("关联 Issue 编号","输入 #编号（如 #18）");
   const relForm=el("div",undefined,"issue-form");
   relForm.append(relKind,relTarget,btn("添加关联",async()=>{if(!relTarget.value.trim())throw Error("请填写要关联的 Issue #编号");await update({action:"link",relation_kind:relKind.value,target_id:relTarget.value.trim()});},"quiet"));
   side.append(relForm);
   side.append(el("h3","Assignees"),el("p",assigneeName(meta.assignee),"issue-meta"));
   if(!closed(m)){
    const candidates=select("指派领取人",[["","未领取"],...workers.map(x=>[x.id,x.title===x.id?x.id:x.title+" · "+x.id])],meta.assignee||"");
    if(meta.assignee&&!workers.some(x=>x.id===meta.assignee)){candidates.append(new Option(assigneeName(meta.assignee),meta.assignee));candidates.value=meta.assignee;}
    side.append(candidates,btn("指派",()=>update({action:"assign",assignee:candidates.value})));
    if(meta.assignee!=="owner")side.append(btn("挂给我",()=>update({action:"assign",assignee:"owner"}),"primary"));
    if(meta.assignee)side.append(btn("取消领取",()=>update({action:"unclaim"})));
    if(!workers.length)refreshWorkers().then(()=>{if(g!==epoch||t!==revision)return;const val=candidates.value;candidates.replaceChildren(new Option("未领取",""),...workers.map(x=>new Option(x.title===x.id?x.id:x.title+" · "+x.id,x.id)));if(val&&!workers.some(x=>x.id===val))candidates.append(new Option(assigneeName(val),val));candidates.value=val;}).catch(fail);
   }
   side.append(el("h3","Labels"));const pills=el("div",undefined,"issue-labels");for(const l of labels(m))pills.append(badge(l));side.append(pills);
   side.append(el("h3","Release"),el("p",meta.release_tag|| (meta.fix_commit?"待正式发布":"未关联版本"),"issue-meta"));
   if(meta.fix_commit)side.append(el("p",meta.fix_commit,"issue-sha"));
   if(meta.evidence)side.append(el("p",meta.evidence,"issue-body"));
   if(meta.close_reason)side.append(el("p","关闭原因："+meta.close_reason,"issue-meta"));
   if(closed(m))side.append(btn("Reopen issue",()=>update({action:"reopen"}),"primary"));
   else{
    if(!meta.fix_commit){
     side.append(btn("完成并关闭",()=>update({action:"close",reason:"completed",evidence:comment.value.trim()}),"primary"));
    }
    if(meta.assignee){
     const rf=el("form",undefined,"issue-form"),sha=input("修复提交 SHA","40 位 commit SHA",meta.fix_commit||""),ev=input("验收证据","测试、复验结果",meta.evidence||"","textarea");
     sha.required=ev.required=true;sha.pattern="[0-9a-f]{40}";sha.maxLength=40;ev.maxLength=4000;
     const go=el("button","标记待发版","primary");go.type="submit";rf.append(field("Fix commit",sha),field("Evidence",ev),go);
     rf.onsubmit=async e=>{e.preventDefault();if(go.disabled)return;go.disabled=true;try{await update({action:"ready",fix_commit:sha.value.trim(),evidence:ev.value});}catch(err){fail(err);}finally{go.disabled=false;}};
     const det=el("details",undefined,"issue-extra");det.append(el("summary","关联修复提交"),rf);side.append(det);
    }
    const closeForm=el("form",undefined,"issue-form"),reason=select("关闭原因",meta.fix_commit?[["duplicate","重复"],["not_planned","不做"]]:[["completed","已完成（非代码事项）"],["duplicate","重复"],["not_planned","不做"]]),ev=input("关闭依据","填写验收结果或关联 #编号（已完成可留空）","","textarea");ev.maxLength=4000;
    const go=el("button","Close issue","quiet");go.type="submit";closeForm.append(reason,ev,go);
    closeForm.onsubmit=async e=>{e.preventDefault();if(go.disabled)return;go.disabled=true;try{await update({action:"close",reason:reason.value,evidence:ev.value});}catch(err){fail(err);}finally{go.disabled=false;}};
    const det=el("details",undefined,"issue-extra");det.append(el("summary","Close issue"),closeForm);side.append(det);
   }
   content.append(main,side);detail.append(btn("← Issues",goBack),head,strip,content);
  }catch(e){if(g===epoch&&t===revision)fail(e);}
 }
 filters.onsubmit=e=>{e.preventDefault();load();};assignee.onchange=()=>load();reviewFilter.onchange=()=>load();
 root.closest("details")?.addEventListener("toggle",e=>{if(e.currentTarget.open&&!loaded&&!selected)load();});
 return{reset,refresh:()=>selected?(selected.startsWith("review:")?showReview(selected.slice(7)):selected==="new"?Promise.resolve():showDetail(selected)):load()};
}
