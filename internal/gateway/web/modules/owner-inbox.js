import {collabMsgStateInfo,collabBodyValid} from "./collab-state.js";
// Independent owner actions; read receipt never implies a reply, and an
// explicit out-of-band resolution never invents reply text.
export function createOwnerInboxPanel({root,count,request,notify=()=>{},onChanged=()=>{}}){
 if(!root)return{reset(){},refreshIfOpen(){},setCounts(){}};
 const el=(tag,text,cls)=>{const e=document.createElement(tag);if(text!==undefined)e.textContent=text;if(cls)e.className=cls;return e;};
 const fold=root.closest("details");
 const view=el("select");view.setAttribute("aria-label","消息待办筛选");
 for(const [k,v] of Object.entries({unacked:"待我确认",awaiting_reply:"待我回复",agent_pending:"等待 AI 处理",acknowledged:"已确认",replied:"已处理",all:"全部消息"}))view.append(new Option(v,k));
 const refresh=el("button","刷新","quiet");refresh.type="button";
 const filters=el("div",undefined,"memo-filters");filters.append(view,refresh);
 const prev=el("button","上一页","quiet"),more=el("button","下一页","quiet");prev.type=more.type="button";prev.disabled=more.disabled=true;filters.append(prev,more);
 const summary=el("p",undefined,"memo-counts"),list=el("div",undefined,"memo-list"),info=el("p",undefined,"memo-info");
 info.setAttribute("role","status");root.append(filters,summary,info,list);
 let epoch=0,seq=0,loaded=false,before="",next="",back=[];const drafts=new Map();
 function reset(){if(fold)fold.open=false;epoch++;seq++;loaded=false;drafts.clear();list.replaceChildren();summary.textContent="";info.textContent="";if(count)count.textContent="";view.value="unacked";before=next="";back=[];prev.disabled=more.disabled=true;}
 function fail(e){info.textContent=e.message||String(e);notify(info.textContent);}
 function button(label,fn){const b=el("button",label,"quiet");b.type="button";b.onclick=async()=>{b.disabled=true;try{await fn();}catch(e){fail(e);}finally{b.disabled=false;}};return b;}
 async function change(m,op){
  const g=epoch;
  await request("/collab/owner-inbox/"+op,"POST",{message_ids:[m.id]});
  if(g!==epoch)return;
  await load();Promise.resolve(onChanged()).catch(()=>{});
 }
 function render(m){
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
 function setCounts(c){
  if(!c){if(count)count.textContent="未观测";return;}
  if(count)count.textContent=(c.owner_unacked||0)+" 待确认 / "+(c.owner_awaiting_reply||0)+" 待回复";
  summary.textContent="待我确认 "+(c.owner_unacked||0)+" · 待我回复 "+(c.owner_awaiting_reply||0)+" · AI 待确认 "+(c.agent_unacked_owner||0)+" · AI 待回复 "+(c.agent_awaiting_reply||0);
 }
 async function load(){
  if(fold&&!fold.open)return;
  const g=epoch,v=++seq;
  try{
   const data=await request("/collab/owner-inbox?view="+encodeURIComponent(view.value)+"&limit=50"+(before?"&before="+encodeURIComponent(before):""));
   if(g!==epoch||v!==seq)return;
   setCounts(data.counts);
   // Preserve in-progress text and focus; don't rebuild identical results.
   const rows=data.messages||[],signature=JSON.stringify(rows);
   if(list.dataset.signature!==signature||!loaded){
     list.dataset.signature=signature;list.replaceChildren(...rows.map(render));
     if(!rows.length)list.append(el("p","没有待处理消息","memo-meta"));
   }
   next=data.next_cursor||"";prev.disabled=!back.length;more.disabled=!next;info.textContent=back.length?"第 "+(back.length+1)+" 页":"";loaded=true;
  }catch(e){if(g===epoch&&v===seq)fail(e);}
 }
 function first(){before=next="";back=[];return load();}
 refresh.onclick=first;view.onchange=first;
 more.onclick=()=>{if(!next)return;back.push(before);before=next;next="";prev.disabled=more.disabled=true;load();};
 prev.onclick=()=>{if(!back.length)return;before=back.pop();next="";prev.disabled=more.disabled=true;load();};
 fold?.addEventListener("toggle",()=>{if(fold.open)load();});
 return{reset,setCounts,refreshIfOpen(){if(fold?.open)load();}};
}
