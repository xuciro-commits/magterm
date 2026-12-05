import test from "node:test";
import assert from "node:assert/strict";
import {createUpgrade} from "../internal/gateway/web/modules/upgrade.js";

test("manual check supersedes background ETag check and reports waiting upgrade", async()=>{
 const original=globalThis.document;
 const elements=new Map(["check-update-btn","system-check-update-btn","system-update-status","update-btn","update-btn-label"].map(id=>[id,{textContent:"",hidden:false,disabled:false,classList:{add(){},remove(){}}}]));
 globalThis.document={getElementById:id=>elements.get(id)||null,addEventListener(){}};
 const calls=[],notices=[],errors=[];
 const c=createUpgrade({getMe:()=>({admin:true}),getToken:()=>"fixture",toast:x=>notices.push(x),showError:e=>errors.push(e),api:(path,method,body)=>new Promise(resolve=>calls.push({path,method,body,resolve}))});
 try{
  const a=c.checkForUpdates(false),b=c.checkForUpdates(true);
  assert.deepEqual(calls.map(x=>x.body),[{fresh:false}]);
  calls[0].resolve({current:"1.2.22",latest:"1.2.22",state:"idle"});
  await a;
  // Manual revalidation starts immediately after the previous request settles.
  await Promise.resolve();await Promise.resolve();
  assert.deepEqual(calls.map(x=>x.body),[{fresh:false},{fresh:true}]);
  assert.equal(elements.get("system-check-update-btn").disabled,true);
  calls[1].resolve({current:"1.2.22",latest:"1.2.23",state:"waiting",busy_jobs:3,busy_sessions:1,checked_at:1});
  await b;
  assert.equal(elements.get("system-check-update-btn").disabled,false);
  assert.match(elements.get("system-update-status").textContent,/当前 v1\.2\.22 · 最新 v1\.2\.23.*等待 2 项任务 \/ 1 个终端会话/);
  assert.equal(notices.length,1);
  assert.doesNotMatch(notices[0],/已是最新版本/);
  assert.deepEqual(errors,[]);
 } finally {c.reset();globalThis.document=original;}
});
