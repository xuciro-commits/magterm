import test from "node:test";
import assert from "node:assert/strict";
import {paginate,summarize,miningSummary} from "./flywheel.mjs";
const root="/repo",now=Date.UTC(2026,11,8),day=86400000;
const issue=(seq,props={})=>({id:"i"+seq,seq,workspace:"magterm",status:"open",kind:"bug",created_at:now-day,issue:{review_state:"approved"},...props});
const obs=(id,at,t)=>({id,created_at:at,owner_triage:t});
test("bounded selection respects approval, assignment, dependencies and scope",()=>{
 const xs=[issue(1,{issue:{review_state:"pending"}}),issue(2,{issue:{review_state:"approved",assignee:"someone"}}),issue(3,{issue:{review_state:"approved",labels:["p0"],relations:[{kind:"depends_on",target:"i1"}]}}),issue(4,{issue:{review_state:"approved",labels:["p1"]}}),issue(5,{workspace:"other",cwd:"/repo-other"}),issue(6,{issue:{review_state:"approved",labels:["p0"],assignee:"self"}}),issue(7,{issue:{review_state:"approved",fix_commit:"a",evidence:"proof"}}),issue(8,{kind:"research"}),issue(9,{issue:{review_state:"approved",labels:["blocked"]}})];
 const r=summarize(xs,[],{root,now,actor:"self"});
 assert.equal(r.issues.total,8);assert.deepEqual(r.issues.eligible.map(x=>x.seq),[6,4]);assert.deepEqual(r.issues.awaiting_release,[7]);
});
test("closed does not imply verified; regressions and 3 independent UTC dates surface",()=>{
 const xs=[issue(1,{status:"done"}),issue(2)];
 const os=[obs("o1",now-day,{status:"accepted",resolution_ref:"i1",cluster_key:"c"}),obs("o2",now-2*day,{status:"captured",regressed_from_ref:"i1",cluster_key:"c"}),obs("o3",now-3*day,{status:"verified",resolution_ref:"i2",cluster_key:"c"}),obs("o4",now-3*day,{status:"verified",resolution_ref:"i2",cluster_key:"c"}),obs("o5",now-day,{status:"verified",resolution_ref:"outside"})];
 const r=summarize(xs,os,{root,now});
 assert.deepEqual(r.field.awaiting_retest,[{observation:"o1",issue:1}]);assert.deepEqual(r.field.regressions,[{observation:"o2",issue:1}]);assert.equal(r.field.verified,2);assert.equal(r.lesson_candidates[0].distinct_utc_days,3);
 assert.equal(r.field.recurrence_rate,"unknown_without_independent_exposure_count");
});
test("pagination fails closed instead of truncating or duplicating",async()=>{
 const api=async p=>p.includes("before_seq")?{items:[{id:"b"}],has_more:false}:{items:[{id:"a"}],has_more:true,next:2};
 assert.equal((await paginate(api,"/x?limit=100","next","has_more")).length,2);
 await assert.rejects(paginate(async()=>({items:[],has_more:true,next:2}),"/x?limit=100","next","has_more"),/Pagination/);
 await assert.rejects(paginate(async()=>({items:[{id:"a"}],next:2}),"/x?limit=100","next",null),/Duplicate/);
});
test("mining scope and unknown reuse are explicit; raw history not copied",()=>{
 const r=miningSummary({snapshot:{total_jobs:3,by_state:{succeeded:3}},candidates:[{fingerprint:"f",behavior_family:"x",representative_steps:["private"]}]});
 assert.equal(r.jobs,3);assert.match(r.scope,/not a job filter/);assert.equal(r.natural_reuse_rate,"unknown_without_independent_task_evidence");assert.ok(!JSON.stringify(r).includes("private"));
});
