import assert from "node:assert/strict";
import test from "node:test";
import {routeTarget,disposition,retryRead} from "./runner-routing.mjs";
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

test("eventually consistent job reads retry without re-dispatching",async()=>{
 let attempts=0;
 const result=await retryRead(async()=>{if(++attempts<3){const e=Error("transient");e.status=404;throw e}return "ok"},{pause:async()=>{}});
 assert.equal(result,"ok");assert.equal(attempts,3);
});
test("permanent permission failure is not retried",async()=>{
 let attempts=0;
 await assert.rejects(retryRead(async()=>{attempts++;const e=Error("forbidden");e.status=403;throw e},{pause:async()=>{}}),/forbidden/);
 assert.equal(attempts,1);
});
test("completed run with delayed job metadata waits",()=>assert.equal(disposition(ok,[],0),"wait"));
test("release coordinator adopts existing worker rather than signing twice",async()=>{
 const f=fixture("ok");f.args.workflow="release-worker.yml";f.args.api.activeRelease=async()=>[{id:8,display_title:"Release v1.0.14 local-release original"}];
 await routeTarget(f.args);assert.deepEqual(f.targets,[]);
});

test("occupied local runner gets a bounded grace period and can finish locally",async()=>{
 const f=fixture("queue");let elapsed=0;const run=f.args.api.run,jobs=f.args.api.jobs;
 f.args.clock=()=>elapsed;f.args.pause=async ms=>{elapsed+=ms};f.args.busyQueueLimit=18000;
 f.args.api.localQueueBusy=async()=>true;
 f.args.api.run=async id=>id===1&&elapsed>=12000?ok:run(id);
 f.args.api.jobs=async id=>id===1&&elapsed>=12000?[passed]:jobs(id);
 await routeTarget(f.args);assert.deepEqual(f.targets,["local"]);assert.equal(elapsed,12000);
});
test("occupied local runner cannot postpone cloud fallback indefinitely",async()=>{
 const f=fixture("queue");let elapsed=0;f.args.clock=()=>elapsed;f.args.pause=async ms=>{elapsed+=ms};f.args.busyQueueLimit=18000;f.args.api.localQueueBusy=async()=>true;
 await routeTarget(f.args);assert.deepEqual(f.targets,["local","cloud"]);assert.equal(elapsed,18000);
});
test("unknown occupancy preserves ordinary queue deadline",async()=>{
 const f=fixture("queue");let elapsed=0;f.args.clock=()=>elapsed;f.args.pause=async ms=>{elapsed+=ms};f.args.api.localQueueBusy=async()=>{throw Error("unavailable")};
 await routeTarget(f.args);assert.deepEqual(f.targets,["local","cloud"]);assert.equal(elapsed,6000);
});
