import assert from "node:assert/strict";
import {readFileSync,readdirSync} from "node:fs";
import test from "node:test";
import {createAPI} from "../internal/gateway/web/modules/api.js";
import {createPaintGate,deviceProjection,createViewEpoch} from "../internal/gateway/web/modules/projection.js";
import {eventFrames} from "../internal/gateway/web/modules/events.js";

const web=new URL("../internal/gateway/web/",import.meta.url);
const source=[readFileSync(new URL("app.js",web),"utf8"),...readdirSync(new URL("modules/",web)).map(f=>readFileSync(new URL("modules/"+f,web),"utf8"))].join("\n");

test("API helper serializes method and body; malformed call is not a daemon failure",async()=>{
  const requests=[];
  const api=createAPI({getToken:()=>"fixture",fetcher:async(path,opts)=>{
    const req=new Request("http://localhost"+path,opts);
    requests.push({method:req.method,body:await req.json()});
    return {ok:true,json:async()=>({enabled:true})};
  }});
  await assert.rejects(api("/nodes/fixture/sudo",{method:"PUT",body:"{}"}),/API 调用格式错误/);
  assert.equal(requests.length,0);
  await api("/nodes/fixture/sudo","PUT",{enabled:true});
  assert.deepEqual(requests,[{method:"PUT",body:{enabled:true}}]);
});
test("console API call sites use positional method arguments",()=>{
  assert.doesNotMatch(source,/\bapi\(\s*[^,\n]+,\s*\{\s*method\s*:/);
});
test("overlapping observation reads share only within a session and mutation generation",async()=>{
  const calls=[];
  let token="fixture",unauthorized=0;
  const api=createAPI({getToken:()=>token,onUnauthorized:()=>unauthorized++,fetcher:(path,opts)=>new Promise(resolve=>calls.push({path,opts,resolve}))});
  const ok=value=>({ok:true,json:async()=>value});
  const a=api("/topology"),b=api("/topology");
  assert.equal(calls.length,1);
  const mutation=api("/nodes/x","DELETE");
  assert.equal(calls.length,2);
  const during=api("/topology");
  assert.equal(calls.length,3);
  calls[1].resolve(ok({}));await mutation;
  const after=api("/topology");
  assert.equal(calls.length,4);
  calls[0].resolve(ok({v:1}));calls[2].resolve(ok({v:2}));calls[3].resolve(ok({v:3}));
  assert.deepEqual(await Promise.all([a,b,during,after]),[{v:1},{v:1},{v:2},{v:3}]);
  const stale=api("/topology");api.reset();token="new";
  const fresh=api("/topology");
  assert.equal(calls.length,6);
  calls[4].resolve({ok:false,status:401,json:async()=>({error:"expired"})});
  calls[5].resolve(ok({v:4}));
  await assert.rejects(stale,/expired/);assert.deepEqual(await fresh,{v:4});assert.equal(unauthorized,0);
});
test("view projection ignores observation timestamp but not identity or actual status",()=>{
  const gate=createPaintGate();
  const node={name:"local",identity:"a",online:true,observed_at:1};
  assert.equal(gate.changed("nodes",deviceProjection([node])),true);
  assert.equal(gate.changed("nodes",deviceProjection([{...node,observed_at:2}])),false);
  assert.equal(gate.changed("nodes",deviceProjection([{...node,online:false}])),true);
  assert.equal(gate.changed("nodes",deviceProjection([{...node,identity:"b"}])),true);
  gate.clear();assert.equal(gate.changed("nodes",deviceProjection([node])),true);
  const epoch=createViewEpoch(),old=epoch.current();epoch.advance();assert.equal(epoch.valid(old),false);
});
test("event decoder preserves chunk boundaries and releases reader; rejects oversized complete frames",async()=>{
  const encoder=new TextEncoder();
  const raw=encoder.encode('event: console\ndata: {"文字":"好"}\n\ndata: {"x":1}\n\n');
  const stream=new ReadableStream({start(c){for(let i=0;i<raw.length;i+=3)c.enqueue(raw.slice(i,i+3));c.close();}});
  const out=[];for await(const frame of eventFrames(stream))out.push(frame);
  assert.deepEqual(out,[{event:"console",data:'{"文字":"好"}'},{event:"message",data:'{"x":1}'}]);
  assert.equal(stream.locked,false);
  const large=new ReadableStream({start(c){c.enqueue(encoder.encode("data: 123456789\n\n"));c.close();}});
  await assert.rejects(async()=>{for await(const _ of eventFrames(large,undefined,10)){}},/oversized/);
  assert.equal(large.locked,false);
});


import {collabStateInfo,collabPartitionWorkers,collabMailText,collabSummary,collabSendNotice,collabRelativeTime,collabBadgeText,bindCollabBadge,refreshCollabBadges,collabWorkerTone,collabMsgStateInfo,collabSelectedTargets,collabRestoreTargets,collabSetMulti,collabPickTarget,collabRecipientPayload,collabSendResultNotice, collabOrderWorkers, isTransientMobileConnText, normalizeMobileConnName} from "../internal/gateway/web/modules/collab-state.js";

test("collab badge keeps idle, unread, acknowledgement and actual wake separate",()=>{
  const base={state:"idle",connection_state:"online",reception_state:"dormant_queued",inflight:0,active_waiter:false};
  assert.equal(collabStateInfo(base).text,"空闲");
  assert.deepEqual(collabMailText(base),[]);
  assert.equal(collabStateInfo({...base,queued_count:1}).text,"空闲");
  assert.deepEqual(collabMailText({...base,queued_count:1,pending_ack_count:2}),["待收 1","待确认 2"]);
  assert.deepEqual(collabMailText({...base,queued_count:1,wake_pending:true,wake_state:"manual_notified"}),["待收 1","待人工唤醒"]);
  assert.deepEqual(collabMailText({...base,wake_pending:true,wake_state:"uncertain"}),["唤醒结果不确定"]);
  assert.equal(collabStateInfo({...base,state:"active"}).text,"近期活跃");
  assert.equal(collabStateInfo({...base,active_waiter:true}).text,"监听中");
  assert.equal(collabStateInfo({...base,executing:true,active_waiter:true}).text,"执行中 · 监听中");
  assert.equal(collabStateInfo({...base,reception_state:"inflight_opportunity"}).text,"工具调用中");
  assert.equal(collabStateInfo({...base,connection_state:"offline",state:"active"}).text,"离线");
  assert.equal(collabStateInfo({...base,connection_state:"unknown",state:"offline"}).text,"连接未知");
  assert.equal(collabSummary([base,{...base,queued_count:1},{...base,active_waiter:true}]),"3 个会话 · 1 个监听中 · 1 个有待处理消息");
  assert.equal(collabSendNotice("dormant_queued"),"已存入信箱；当前无即时接收通道，等待下次调用");
  for (const file of ["app.js","mobile.js"]){
    const js=readFileSync(new URL(file,web),"utf8");
    assert.match(js,/from "\.\/modules\/collab-state\.js"/);
    assert.doesNotMatch(js,/暂无即时接收通道|text:"待激活"|○ 待激活/);
  }
});

test("collab v3 five-state lifecycle decouples mailbox and auto-archives done/disconnected",()=>{
  assert.equal(collabStateInfo({lifecycle:"onboarding",onboard_reminds:1}).text,"待入职");
  assert.equal(collabStateInfo({lifecycle:"onboarding",onboard_reminds:3}).text,"未登记");
  assert.equal(collabStateInfo({lifecycle:"working",executing:true,active_waiter:false}).text,"执行中");
  assert.equal(collabStateInfo({lifecycle:"working",executing:false,active_waiter:true}).text,"监听中");
  assert.equal(collabStateInfo({lifecycle:"working",executing:false,active_waiter:false}).text,"最近活跃");
  assert.equal(collabStateInfo({lifecycle:"standby",queued_count:2}).text,"等指令");
  assert.equal(collabStateInfo({lifecycle:"done"}).text,"已完工 ✓");
  assert.equal(collabStateInfo({lifecycle:"disconnected"}).text,"已断开");

  const wWork={id:"gemini#3",lifecycle:"working",archived:false};
  const wDoneOld={id:"gemini#1",lifecycle:"done",archived:true,queued_count:0};
  const wDiscWithMail={id:"chatgpt#2",lifecycle:"disconnected",archived:true,queued_count:1};
  const {primary,archived}=collabPartitionWorkers([wWork,wDoneOld,wDiscWithMail]);
  assert.deepEqual(primary.map(x=>x.id),["gemini#3","chatgpt#2"]);
  assert.deepEqual(archived.map(x=>x.id),["gemini#1"]);
});

test("collab badge ages without new gateway events and never labels recent calls as work",()=>{
  const now=1800000000000;
  const w={lifecycle:"working",last_seen_at:now-12000,queued_count:2,executing:false,inflight:0};
  const el={dataset:{},textContent:""};
  bindCollabBadge(el,w,now);
  assert.equal(el.textContent,"最近活跃 · 12秒前 · 待收 2");
  refreshCollabBadges({querySelectorAll:()=>[el]},now+180000);
  assert.equal(el.textContent,"最近活跃 · 3分钟前 · 待收 2");
  assert.equal(collabBadgeText({...w,lifecycle:"standby"},now+180000),el.textContent);
  assert.equal(collabBadgeText({...w,executing:true},now),"执行中 · 最后调用 12秒前 · 待收 2");
  assert.equal(collabBadgeText({...w,active_waiter:true},now),"监听中 · 最后调用 12秒前 · 待收 2");
  assert.equal(collabBadgeText({...w,inflight:1},now),"工具调用中 · 最后调用 12秒前 · 待收 2");
  assert.equal(collabBadgeText({...w,lifecycle:"done",done_at:now-3600000},now),"已完工 ✓ · 1小时前 · 待收 2");
  assert.equal(collabRelativeTime(now+1000,now),"刚刚");
  assert.equal(collabRelativeTime(undefined,now),"");
  assert.equal(collabRelativeTime(now-86400000,now),"1天前");
});

test("status palette uses one shared semantic projection, with neutral history",()=>{
  for(const state of ["withdrawn"]){
    assert.equal(collabMsgStateInfo({state}).tone,"neutral");
  }
  assert.equal(collabMsgStateInfo({state:"delivered",ack_required:true}).tone,"attention");
  assert.equal(collabMsgStateInfo({state:"delivered",from_kind:"peer",ack_required:true}).text,"已投递");
  assert.equal(collabMsgStateInfo({state:"delivered",from_kind:"peer",ack_required:true}).tone,"normal");
  assert.equal(collabMsgStateInfo({state:"delivered",from_kind:"owner",ack_required:true}).tone,"attention");
  assert.equal(collabMsgStateInfo({state:"delivered",ack_required:true,transport_seen:true}).text,"已续调 · 待确认");
  assert.equal(collabMsgStateInfo({state:"delivered",ack_required:true,transport_seen:true}).tone,"attention");
  assert.equal(collabSummary([{active_waiter:false,inflight:1,connection_state:"online"}]),"1 个会话 · 0 个监听中 · 1 个随工具返回收信");
  assert.equal(collabMsgStateInfo({state:"delivered",ack_required:false}).tone,"normal");
  assert.equal(collabMsgStateInfo({state:"delivered",to_actor:"owner",ack_required:false}).text,"待主人确认");
  assert.equal(collabMsgStateInfo({state:"replied",replied_by_id:"owner:resolved"}).text,"已线下处理");
  assert.equal(collabMsgStateInfo({state:"queued"}).tone,"attention");
  for(const state of ["inflight","acknowledged","replied"])assert.equal(collabMsgStateInfo({state}).tone,"normal");
  assert.equal(collabMsgStateInfo({state:"expired"}).tone,"error");
  assert.equal(collabWorkerTone({lifecycle:"done"}),"neutral");
  assert.equal(collabWorkerTone({lifecycle:"disconnected"}),"neutral");
  assert.equal(collabWorkerTone({lifecycle:"working",executing:true}),"normal");
  assert.equal(collabWorkerTone({lifecycle:"working",active_waiter:true}),"normal");
  assert.equal(collabWorkerTone({lifecycle:"working",queued_count:1}),"attention");
  assert.equal(collabWorkerTone({lifecycle:"working",connection_state:"online"}),"neutral");
  assert.equal(collabWorkerTone({lifecycle:"working",pending_ack_count:1}),"attention");
  assert.equal(collabWorkerTone({wake_pending:true,wake_state:"uncertain"}),"error");
  for(const f of ["index.html","mobile.html"]){
    const html=readFileSync(new URL(f,web),"utf8");
    assert.match(html,/modules\/status\.css/);
    assert.doesNotMatch(html,/--(?:green|red|amber):\s*#/);
  }
  const css=readFileSync(new URL("style.css",web),"utf8");
  assert.doesNotMatch(css,/--(?:green|red|amber):\s*#/);
  const tokens=readFileSync(new URL("modules/status.css",web),"utf8");
  const rgb=h=>h.match(/../g).map(x=>parseInt(x,16)/255).map(x=>x<=0.04045?x/12.92:((x+0.055)/1.055)**2.4);
  const lum=h=>rgb(h).reduce((a,x,i)=>a+x*[.2126,.7152,.0722][i],0);
  for(const tone of ["normal","attention","error"]){
    const fg=[...tokens.matchAll(new RegExp("--status-"+tone+": #([0-9a-f]{6})","g"))].map(m=>m[1]);
    const bg=[...tokens.matchAll(new RegExp("--status-"+tone+"-soft: #([0-9a-f]{6})","g"))].map(m=>m[1]);
    assert.equal(fg.length,3);
    for(let i=0;i<fg.length;i++){
      for(const surface of [bg[i],i===0?"ffffff":"232327",i===0?"f4f4f6":"1a1a1e"]){
        const a=lum(fg[i]),b=lum(surface);
        assert.ok((Math.max(a,b)+.05)/(Math.min(a,b)+.05)>=4.5,tone+" "+fg[i]+" "+surface);
      }
    }
  }
});

test("multiple explicit recipients preserve selection; losing targets cannot send a broadcast",()=>{
 const sel={multiple:false,size:1,selectedIndex:0,options:[{value:"chatgpt#3",selected:true},{value:"gemini#3",selected:false},{value:"*",selected:false},{value:"chatgpt",selected:false}]};
 assert.deepEqual(collabRecipientPayload(sel),{to:"chatgpt#3"});
 collabSetMulti(sel,true);
 assert.equal(sel.multiple,true);
 assert.equal(sel.options[2].disabled,true);
 assert.equal(sel.options[3].disabled,true);
 collabPickTarget(sel,"gemini#3");
 assert.deepEqual(collabRecipientPayload(sel),{to_workers:["chatgpt#3","gemini#3"]});
 const prev=collabSelectedTargets(sel);
 sel.options=[{value:"gemini#3"},{value:"chatgpt#3"},{value:"*"}];
 collabRestoreTargets(sel,prev);
 assert.deepEqual(collabSelectedTargets(sel),["gemini#3","chatgpt#3"]);
 assert.deepEqual(collabRecipientPayload(sel,"cm_fixture"),{reply_to:"cm_fixture"});
 sel.options=[{value:"*"}];
 collabRestoreTargets(sel,prev);
 assert.throws(()=>collabRecipientPayload(sel),/选择接收会话/);
 collabSetMulti(sel,false);
 assert.throws(()=>collabRecipientPayload(sel),/选择接收会话/);
 sel.options[0].selected=true;
 assert.deepEqual(collabRecipientPayload(sel),{to:"*"});
 assert.equal(collabSendResultNotice({recipients:[{},{}]}),"已存入 2 个会话信箱，等待各自确认");
});

test("offline conversation with lingering background job is distinguished from live execution", () => {
  const w = { id: "claude-desktop#23", lifecycle: "working", executing: true, connection_state: "offline" };
  const st = collabStateInfo(w);
  assert.equal(st.text, "会话已离线 · 后台任务运行中");
  assert.equal(st.tagCls, "warning");
  assert.equal(collabWorkerTone(w), "attention");
});

test("worker card ordering stays pinned by saved drag order without jumping on activity updates", () => {
  const workers = [
    { id: "gemini#21", created_at: 200, last_seen_at: 9999 },
    { id: "chatgpt#7", created_at: 100, last_seen_at: 5000 },
    { id: "claude-desktop#23", created_at: 300, last_seen_at: 1000 },
  ];
  assert.deepEqual(collabOrderWorkers(workers, []).map(w => w.id), ["chatgpt#7", "gemini#21", "claude-desktop#23"]);
  assert.deepEqual(collabOrderWorkers(workers, ["claude-desktop#23", "gemini#21"]).map(w => w.id), ["claude-desktop#23", "gemini#21", "chatgpt#7"]);
});

test("desktop and mobile destructive actions use the shared in-page confirmation, not WKWebView window.confirm",()=>{
  for(const file of ["app.js","mobile.js",...readdirSync(new URL("modules/",web)).filter(x=>x.endsWith(".js")).map(x=>"modules/"+x)]){
    const js=readFileSync(new URL(file,web),"utf8");
    assert.doesNotMatch(js,/\b(?:window\.)?confirm\s*\(\s*(?:["']|promptText)/,file);
  }
  const topology=readFileSync(new URL("modules/topology.js",web),"utf8");
  assert.match(topology,/await confirmDialog\(promptText/);
  assert.match(topology,/await confirmDialog\("确定从服务器/);
  assert.match(topology,/正在移除/);
});

test("console inputs use shared in-page formDialog, not WKWebView window.prompt",()=>{
  for(const file of ["app.js","mobile.js",...readdirSync(new URL("modules/",web)).filter(x=>x.endsWith(".js")).map(x=>"modules/"+x)]){
    const js=readFileSync(new URL(file,web),"utf8");
    assert.doesNotMatch(js,/\b(?:window\.)?prompt\s*\(/,file);
  }
  const board=readFileSync(new URL("modules/collab-board.js",web),"utf8");
  assert.match(board,/await formDialog\("配置同伴协作配额"/);
  assert.match(board,/await formDialog\("设置工程师姓名与职责备注"/);
  assert.match(board,/await formDialog\("绑定真实会话定位符"/);
});

test("mobile top-bar connection label recovers from offline-with-snapshot suffix and never poisons localStorage",()=>{
  for (const transient of ["", "  ", "正在连接…", "等待绑定", "电脑暂未在线", "电脑暂未在线 · 上次状态"]) {
    assert.equal(isTransientMobileConnText(transient), true, transient);
    assert.equal(normalizeMobileConnName(transient), "家里电脑", transient);
  }
  for (const steady of ["家里电脑", "M6 MacServer", "西西的MacBook"]) {
    assert.equal(isTransientMobileConnText(steady), false, steady);
    assert.equal(normalizeMobileConnName(steady), steady, steady);
  }
  const mobileJs = readFileSync(new URL("mobile.js", web), "utf8");
  assert.doesNotMatch(mobileJs, /conn-text.*===\s*"电脑暂未在线"/);
  assert.match(mobileJs, /if\s*\(isTransientMobileConnText\(\$\("conn-text"\)\.textContent\)\)/);
});
