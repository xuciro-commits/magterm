import {collabMsgStateInfo,collabBodyValid} from "./collab-state.js";
export function createOwnerInboxPanel({root,count,request,notify=()=>{},onChanged=()=>{}}){
 if(!root)return{reset(){},refreshIfOpen(){},setCounts(){}};
 const el=(tag,text,cls)=>{const e=document.createElement(tag);if(text!==undefined)e.textContent=text;if(cls)e.className=cls;return e;};
 const fold=root.closest("details");
 const modeBar=el("div",undefined,"memo-actions");
 const tabMail=el("button","消息待办","primary"),tabAndon=el("button","异常待审（安灯）","quiet");
 tabMail.type=tabAndon.type="button";modeBar.append(tabMail,tabAndon);

 const view=el("select");view.setAttribute("aria-label","消息待办筛选");
 for(const [k,v] of Object.entries({unacked:"待我确认",awaiting_reply:"待我回复",agent_pending:"等待 AI 处理",acknowledged:"已确认",replied:"已处理",all:"全部消息"}))view.append(new Option(v,k));
 const axStatus=el("select");axStatus.setAttribute("aria-label","异常待审筛选");axStatus.hidden=true;
 for(const [k,v] of Object.entries({captured:"待审",accepted:"已转需求",verified:"已复验结项",dismissed:"已忽略","":"全部异常"}))axStatus.append(new Option(v,k));
 const refresh=el("button","刷新","quiet");refresh.type="button";
 const filters=el("div",undefined,"memo-filters");filters.append(view,axStatus,refresh);
 const prev=el("button","上一页","quiet"),more=el("button","下一页","quiet");prev.type=more.type="button";prev.disabled=more.disabled=true;filters.append(prev,more);
 const summary=el("p",undefined,"memo-counts"),list=el("div",undefined,"memo-list"),info=el("p",undefined,"memo-info");
 info.setAttribute("role","status");root.append(modeBar,filters,summary,info,list);

 const axStateText={captured:"待审",clustered:"已归类",accepted:"已转需求",deferred:"延后",dismissed:"已忽略",verified:"已复验结项"};
 let mode="mail",epoch=0,seq=0,loaded=false,before="",next="",back=[];const drafts=new Map();

 function syncModeUI(){
  const isMail=mode==="mail";
  tabMail.className=isMail?"primary":"quiet";tabAndon.className=isMail?"quiet":"primary";
  view.hidden=!isMail;axStatus.hidden=isMail;
 }
 function reset(){
  if(fold)fold.open=false;epoch++;seq++;loaded=false;drafts.clear();list.replaceChildren();delete list.dataset.signature;
  summary.textContent="";info.textContent="";if(count)count.textContent="";
  mode="mail";view.value="unacked";axStatus.value="captured";syncModeUI();
  before=next="";back=[];prev.disabled=more.disabled=true;
 }
 function fail(e){info.textContent=e.message||String(e);notify(info.textContent);}
 function button(label,fn,cls="quiet"){const b=el("button",label,cls);b.type="button";b.onclick=async()=>{b.disabled=true;try{await fn();}catch(e){fail(e);}finally{b.disabled=false;}};return b;}
 async function change(m,op){
  const g=epoch;
  await request("/collab/owner-inbox/"+op,"POST",{message_ids:[m.id]});
  if(g!==epoch)return;
  await load();Promise.resolve(onChanged()).catch(()=>{});
 }
 function renderMail(m){
  const item=el("article",undefined,"memo-item");item.dataset.ownerMessageId=m.id;
  const header=el("div",undefined,"memo-item-header");
  const who=m.from_kind==="owner"?"主人":m.from_worker||m.from_actor;
  const to=m.to_actor==="owner"?"主人":m.to_worker||m.to_actor;
  const state=collabMsgStateInfo(m),tag=el("span",state.text,"collab-mail-state");tag.dataset.statusTone=state.tone;tag.title=state.tip;
  header.append(el("strong",who+" → "+to),tag);item.append(header,el("p",m.body,"memo-body"));
  const meta=[m.id,m.created_at?new Date(m.created_at).toLocaleString():""].filter(Boolean);
  item.append(el("p",meta.join(" · "),"memo-meta"));
  const owner=m.to_actor==="owner",pending=owner&&["delivered","acknowledged"].includes(m.state)&&!m.replied_by_id&&["question","task","review"].includes(m.kind);
  const actions=el("div",undefined,"memo-actions");
  if(owner&&m.state==="delivered")actions.append(button("✓ 确认收到",()=>change(m,"ack")));
  if(pending)actions.append(button("已线下处理",async()=>{if(confirm("标记为已处理？不会发送文字回复。"))await change(m,"resolve");}));
  if(actions.children.length)item.append(actions);
  if(pending){
    const detail=el("details",undefined,"memo-context");detail.append(el("summary","回复"));
    const f=el("form",undefined,"memo-capture"),body=el("textarea");body.rows=2;body.required=true;body.maxLength=8000;body.placeholder="回复这个会话…";body.setAttribute("aria-label","消息回复");
    const saved=drafts.get(m.id);body.value=saved?.body||"";detail.open=!!saved;
    const submit=el("button","发送回复","primary");submit.type="submit";f.append(body,submit);detail.append(f);item.append(detail);
    body.oninput=()=>drafts.set(m.id,{body:body.value,id:""});
    detail.ontoggle=()=>{if(detail.open&&!drafts.has(m.id))drafts.set(m.id,{body:body.value,id:""});};
    f.onsubmit=async e=>{
      e.preventDefault();if(!body.value.trim()||submit.disabled)return;if(!collabBodyValid(body.value)){notify("口信内容过长（最多 4000 字）");return;}submit.disabled=true;const g=epoch;
      let draft=drafts.get(m.id)||{body:body.value,id:""};
      draft.id ||= "owner-reply-"+(globalThis.crypto?.randomUUID?.()||Date.now()+"-"+Math.random().toString(36).slice(2));drafts.set(m.id,draft);
      try{
        await request("/collab/send","POST",{reply_to:m.id,kind:"reply",body:body.value,request_id:draft.id});
        if(g!==epoch)return;drafts.delete(m.id);notify("已发送回复");await load();Promise.resolve(onChanged()).catch(()=>{});
      }catch(e){if(g===epoch)fail(e);}finally{submit.disabled=false;}
    };
  }
  return item;
 }
 function renderAndon(o){
  const item=el("article",undefined,"memo-item");item.dataset.axObservationId=o.id;
  const header=el("div",undefined,"memo-item-header");
  const srcLabel=o.gateway_context?.identity_kind==="auto_andon"?"自动安灯":"AI 反馈";
  const st=o.owner_triage?.status||"captured";
  const tag=el("span",axStateText[st]||st,"memo-state");
  header.append(el("strong",o.id+" · "+srcLabel),tag);item.append(header);
  item.append(el("p",o.agent_report?.body||"","memo-body"));
  const meta=[
   o.owner_triage?.signature_hint,
   o.gateway_context?.actor,
   o.gateway_context?.node,
   o.owner_triage?.resolution_ref?"关联需求 "+o.owner_triage.resolution_ref:"",
   o.created_at?new Date(o.created_at).toLocaleString():""
  ].filter(Boolean);
  item.append(el("p",meta.join(" · "),"memo-meta"));
  const calls=o.sanitized_traces?.calls||[];
  if(calls.length){
   const det=el("details",undefined,"memo-context");det.append(el("summary","轨迹线索（"+calls.length+" 条元数据）"));
   for(const c of calls){
    const line=[c.tool,c.capability?(c.operation?c.capability+"/"+c.operation:c.capability):c.operation,c.err_class,c.return_state].filter(Boolean).join(" · ");
    det.append(el("p",line,"memo-meta"));
   }
   item.append(det);
  }
  const actions=el("div",undefined,"memo-actions");
  const patchStatus=async(nextSt)=>{
   const g=epoch;await request("/ax/observations/"+encodeURIComponent(o.id),"PATCH",{status:nextSt});
   if(g!==epoch)return;notify("已更新为"+(axStateText[nextSt]||nextSt));await load();Promise.resolve(onChanged()).catch(()=>{});
  };
  if(!o.owner_triage?.resolution_ref&&st!=="dismissed"&&st!=="verified"){
   const promoDet=el("details",undefined,"memo-context");promoDet.append(el("summary","转为需求（Memo）"));
   const f=el("form",undefined,"memo-capture");
   const titleIn=el("input");titleIn.required=true;titleIn.maxLength=200;titleIn.setAttribute("aria-label","需求标题");
   titleIn.value=(o.owner_triage?.signature_hint?"修复 "+o.owner_triage.signature_hint:"处理 "+o.id).slice(0,120);
   const bodyIn=el("textarea");bodyIn.rows=2;bodyIn.maxLength=4000;bodyIn.setAttribute("aria-label","需求说明");
   bodyIn.value=o.agent_report?.body||"";
   const go=el("button","确认转入 Memo","primary");go.type="submit";
   f.append(titleIn,bodyIn,go);promoDet.append(f);item.append(promoDet);
   f.onsubmit=async e=>{
    e.preventDefault();if(!titleIn.value.trim()||go.disabled)return;go.disabled=true;const g=epoch;
    try{
     const res=await request("/ax/observations/"+encodeURIComponent(o.id)+"/memo","POST",{title:titleIn.value.trim(),body:bodyIn.value});
     if(g!==epoch)return;notify("已转入需求 "+(res?.memo?.id||""));await load();Promise.resolve(onChanged()).catch(()=>{});
    }catch(err){if(g===epoch)fail(err);}finally{go.disabled=false;}
   };
   actions.append(button("忽略",()=>patchStatus("dismissed")));
  }else if(st==="accepted"){
   actions.append(button("✓ 已复验结项",()=>patchStatus("verified")));
  }else if(st==="dismissed"||st==="verified"){
   actions.append(button("重新打开",()=>patchStatus("captured")));
  }
  if(actions.children.length)item.append(actions);
  return item;
 }
 function setCounts(c){
  if(!c){if(count)count.textContent="未观测";return;}
  if(count)count.textContent=(c.owner_unacked||0)+" 待确认 / "+(c.owner_awaiting_reply||0)+" 待回复";
  if(mode==="mail")summary.textContent="待我确认 "+(c.owner_unacked||0)+" · 待我回复 "+(c.owner_awaiting_reply||0)+" · AI 待确认 "+(c.agent_unacked_owner||0)+" · AI 待回复 "+(c.agent_awaiting_reply||0);
 }
 async function load(){
  if(fold&&!fold.open)return;
  const g=epoch,v=++seq;
  try{
   if(mode==="mail"){
    const data=await request("/collab/owner-inbox?view="+encodeURIComponent(view.value)+"&limit=50"+(before?"&before="+encodeURIComponent(before):""));
    if(g!==epoch||v!==seq)return;
    setCounts(data.counts);
    const rows=data.messages||[],signature="mail:"+JSON.stringify(rows);
    if(list.dataset.signature!==signature||!loaded){
     list.dataset.signature=signature;list.replaceChildren(...rows.map(renderMail));
     if(!rows.length)list.append(el("p","没有待处理消息","memo-meta"));
    }
    next=data.next_cursor||"";prev.disabled=!back.length;more.disabled=!next;info.textContent=back.length?"第 "+(back.length+1)+" 页":"";loaded=true;
    return;
   }
   const q=new URLSearchParams({limit:"50"});
   if(axStatus.value)q.set("status",axStatus.value);
   if(before)q.set("before_seq",before);
   const data=await request("/ax/observations?"+q.toString());
   if(g!==epoch||v!==seq)return;
   const rows=data.items||[],clusters=data.clusters||[];
   summary.textContent="当前筛选 "+(data.total||0)+" 条 · 聚合签名 "+clusters.length+" 组（需求正文仍统一保存在 Memo）";
   const signature="andon:"+axStatus.value+":"+JSON.stringify(rows);
   if(list.dataset.signature!==signature||!loaded){
    list.dataset.signature=signature;list.replaceChildren(...rows.map(renderAndon));
    if(!rows.length)list.append(el("p","当前没有待审异常观察","memo-meta"));
   }
   next=data.next_before?String(data.next_before):"";prev.disabled=!back.length;more.disabled=!next;info.textContent=back.length?"第 "+(back.length+1)+" 页":"";loaded=true;
  }catch(e){if(g===epoch&&v===seq)fail(e);}
 }
 function first(){before=next="";back=[];return load();}
 tabMail.onclick=()=>{if(mode==="mail")return;mode="mail";syncModeUI();first();};
 tabAndon.onclick=()=>{if(mode==="andon")return;mode="andon";syncModeUI();first();};
 refresh.onclick=first;view.onchange=first;axStatus.onchange=first;
 more.onclick=()=>{if(!next)return;back.push(before);before=next;next="";prev.disabled=more.disabled=true;load();};
 prev.onclick=()=>{if(!back.length)return;before=back.pop();next="";prev.disabled=more.disabled=true;load();};
 fold?.addEventListener("toggle",()=>{if(fold.open)load();});
 return{reset,setCounts,refreshIfOpen(){if(fold?.open)load();}};
}
