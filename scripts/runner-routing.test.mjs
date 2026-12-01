import assert from "node:assert/strict";
import test from "node:test";
import {routeTarget,disposition} from "./runner-routing.mjs";
const ok={status:"completed",conclusion:"success"}, passed={status:"completed",conclusion:"success"};
const pending={status:"queued",conclusion:null},queued={status:"queued",steps:[]};
function fixture(mode,release=false){
 let time=0,seq=0,cancelled=false;
 const targets=[];
 const api={
  dispatch:async(_,i)=>{targets.push(i.target);return {workflow_run_id:++seq}},
  run:async id=>id===2||mode==="ok"?ok:cancelled?{status:"completed",conclusion:"cancelled"}:mode==="failure"?{status:"completed",conclusion:"failure"}:pending,
  jobs:async id=>id===2||mode==="ok"?[passed]:mode==="failure"?[{status:"completed",conclusion:"failure",steps:[{status:"completed",started_at:"now"}]}]:cancelled?[{status:"completed",conclusion:"cancelled",steps:mode==="race"?[{status:"completed",started_at:"now"}]:[]}]:[queued],
  cancel:async()=>{cancelled=true},
  releaseExists:async()=>release
 };
 const args={local:"local",cloud:"cloud",workflow:release?"release-worker.yml":"ci-worker.yml",inputs:{tag:"v1.0.14"},api,clock:()=>time,pause:async ms=>{time+=ms},queueLimit:6000,log:()=>{}};
 return {args,targets};
}
test("healthy local worker is the only execution",async()=>{
 const f=fixture("ok");await routeTarget(f.args);assert.deepEqual(f.targets,["local"]);
});
test("queued local worker is cancelled before cloud dispatch",async()=>{
 const f=fixture("queue");await routeTarget(f.args);assert.deepEqual(f.targets,["local","cloud"]);
});
test("real test or signing failure never triggers fallback",async()=>{
 const f=fixture("failure");await assert.rejects(routeTarget(f.args),/no fallback/);assert.deepEqual(f.targets,["local"]);
});
test("cancellation race must not duplicate a started worker",async()=>{
 const f=fixture("race");await assert.rejects(routeTarget(f.args),/started or changed/);assert.deepEqual(f.targets,["local"]);
});
test("an existing release or draft blocks fallback",async()=>{
 const f=fixture("queue",true);await assert.rejects(routeTarget(f.args),/already exists/);assert.deepEqual(f.targets,["local"]);
});
test("a running local worker is not a queued worker",()=>assert.equal(disposition({status:"in_progress"},[{status:"in_progress"}],99999),"wait"));
test("a skipped worker cannot satisfy CI",()=>assert.equal(disposition(ok,[{status:"completed",conclusion:"skipped"}],0),"fail"));
