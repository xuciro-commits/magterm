import test from "node:test";
import assert from "node:assert/strict";
import {mkdtempSync,rmSync} from "node:fs";
import {tmpdir} from "node:os";
import {join} from "node:path";
import {DatabaseSync} from "node:sqlite";
import {readFlywheelSnapshot,summarize,miningSummary} from "./flywheel.mjs";
const root="/repo",now=Date.UTC(2026,11,8),day=86400000;
const issue=(seq,props={})=>({id:"i"+seq,seq,workspace:"magterm",status:"open",kind:"bug",created_at:now-day,issue:{review_state:"approved"},...props});
const obs=(id,at,t)=>({id,created_at:at,owner_triage:t});
test("bounded selection respects approval, assignment, dependencies and scope",()=>{
 const xs=[issue(1,{issue:{review_state:"pending"}}),issue(2,{issue:{review_state:"approved",assignee:"someone"}}),issue(3,{issue:{review_state:"approved",labels:["p0"],relations:[{kind:"depends_on",target:"i1"}]}}),issue(4,{issue:{review_state:"approved",labels:["p1"]}}),issue(5,{workspace:"other",cwd:"/repo-other"}),issue(6,{issue:{review_state:"approved",labels:["p0"],assignee:"self"}}),issue(7,{issue:{review_state:"approved",fix_commit:"a",has_evidence:true}}),issue(8,{kind:"research"}),issue(9,{issue:{review_state:"approved",labels:["blocked"]}})];
 const r=summarize(xs,[],{root,now,actor:"self"});
 assert.equal(r.issues.total,8);assert.deepEqual(r.issues.eligible.map(x=>x.seq),[6,4]);assert.deepEqual(r.issues.awaiting_release,[7]);
});
test("closed does not imply verified; regressions and 3 independent UTC dates surface",()=>{
 const xs=[issue(1,{status:"done"}),issue(2)];
 const os=[obs("o1",now-day,{status:"accepted",resolution_ref:"i1",cluster_key:"c"}),obs("o2",now-2*day,{status:"captured",regressed_from_ref:"i1",cluster_key:"c"}),obs("o3",now-3*day,{status:"verified",verified_release:"v1.2.36",resolution_ref:"i2",cluster_key:"c"}),obs("o4",now-3*day,{status:"verified",verified_release:"v1.2.36",resolution_ref:"i2",cluster_key:"c"}),obs("o5",now-day,{status:"verified",resolution_ref:"outside"})];
 const r=summarize(xs,os,{root,now});
 assert.deepEqual(r.field.awaiting_retest,[{observation:"o1",issue:1}]);assert.deepEqual(r.field.regressions,[{observation:"o2",issue:1}]);assert.equal(r.field.verified,2);assert.equal(r.lesson_candidates[0].distinct_utc_days,3);
 assert.equal(r.field.recurrence_rate,"unknown_without_independent_exposure_count");
});
test("one persisted aggregate establishes three dates using observed data", t=>{
 const dir=mkdtempSync(join(tmpdir(),"magterm-flywheel-"));
 t.after(()=>rmSync(dir,{recursive:true,force:true}));
 const path=join(dir,"magterm.db"),db=new DatabaseSync(path);
 db.exec(`CREATE TABLE memos(id,seq,workspace,cwd,status,kind,created_at,issue_meta);
   CREATE TABLE ax_observations(seq,created_at,identity_kind,status,cluster_key,signature_hint,triage_json)`);
 db.prepare("INSERT INTO memos VALUES(?,?,?,?,?,?,?,?)").run("i1",1,"magterm",root,"done","bug",now-20*day,'{"review_state":"approved"}');
 const triage={resolution_ref:"i1",andon_stats:{first_seen_at:now-20*day,last_seen_at:now-day,
   observed_days:[now-20*day,now-3*day,now-3*day+1,now-2*day,now-day]}};
 const insert=db.prepare("INSERT INTO ax_observations VALUES(?,?,?,?,?,?,?)");
 insert.run(1,now-20*day,"auto_andon","accepted","repeat","",JSON.stringify(triage));
 delete triage.andon_stats.observed_days;
 insert.run(2,now-20*day,"auto_andon","accepted","old","",JSON.stringify(triage));
 db.close();
 const {issues,observations}=readFlywheelSnapshot(path);
 const report=summarize(issues,observations,{root,now});
 assert.deepEqual(report.lesson_candidates.map(x=>[x.key,x.distinct_utc_days,x.observations]),[["repeat",3,["AX-F0001"]]]);
});
test("mining scope and unknown reuse are explicit; raw history not copied",()=>{
 const r=miningSummary({snapshot:{total_jobs:3,by_state:{succeeded:3}},candidates:[{fingerprint:"f",behavior_family:"x",representative_steps:["private"]}]});
 assert.equal(r.jobs,3);assert.match(r.scope,/not a job filter/);assert.equal(r.natural_reuse_rate,"unknown_without_independent_task_evidence");assert.ok(!JSON.stringify(r).includes("private"));
});
