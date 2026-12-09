#!/usr/bin/env node
// Repository maintenance only. Never changes Issues, code, release or user data.
import {execFileSync} from "node:child_process";
import {homedir} from "node:os";
import {join, resolve, sep} from "node:path";
import {DatabaseSync} from "node:sqlite";
import {pathToFileURL} from "node:url";
import {collectRepoCISnapshot} from "./repo-ci-snapshot.mjs";

const closed = x => ["done","archived"].includes(x.status);
const review = x => x.issue?.review_state || "unknown";
const belongs = (x, root) => x.workspace === "magterm" ||
  (!!x.cwd && (resolve(x.cwd) === root || resolve(x.cwd).startsWith(root+sep)));
export function readFlywheelSnapshot(path) {
  const db = new DatabaseSync(path, {readOnly: true});
  try {
    db.exec("PRAGMA busy_timeout=5000; BEGIN");
    const issues = db.prepare(`SELECT id,seq,workspace,cwd,status,kind,created_at,json_object(
      'review_state',issue_meta->>'$.review_state','fix_commit',issue_meta->>'$.fix_commit',
      'has_evidence',length(issue_meta->>'$.evidence')>0,'close_reason',issue_meta->>'$.close_reason',
      'assignee',issue_meta->>'$.assignee','labels',issue_meta->'$.labels','relations',issue_meta->'$.relations'
    ) AS meta FROM memos ORDER BY seq DESC`).all().map(({meta,...issue})=>({...issue,issue:JSON.parse(meta)}));
    const observations = db.prepare(`SELECT printf('AX-F%04d',seq) AS id,created_at,identity_kind,
      json_object('status',status,'cluster_key',cluster_key,'signature_hint',signature_hint,
        'resolution_ref',triage_json->>'$.resolution_ref','regressed_from_ref',triage_json->>'$.regressed_from_ref',
        'verified_release',triage_json->>'$.verified_release') AS triage,
      triage_json->'$.andon_stats.observed_days' AS observed_days,
      triage_json->>'$.andon_stats.first_seen_at' AS first_seen_at,
      triage_json->>'$.andon_stats.last_seen_at' AS last_seen_at
      FROM ax_observations ORDER BY seq DESC`).all().map(({triage,observed_days,...observation})=>({
      ...observation,owner_triage:JSON.parse(triage),observed_days:JSON.parse(observed_days)
    }));
    return {issues,observations};
  } finally {
    db.close();
  }
}
export function summarize(issues, observations, {root, now, days=7, actor=""}){
  root=resolve(root); const from=now-days*86400000;
  const own=issues.filter(x=>belongs(x,root)), byId=new Map(own.map(x=>[x.id,x]));
  const active=own.filter(x=>!closed(x));
  const ready=active.filter(x=>x.issue?.fix_commit && x.issue?.has_evidence);
  const eligible=active.filter(x=>review(x)==="approved" && !x.issue?.fix_commit &&
    (!x.issue?.assignee || (actor && x.issue.assignee===actor)) &&
    !["research","idea"].includes(x.kind) &&
    !(x.issue?.labels||[]).some(v=>["blocked","deferred","field-only","owner-only"].includes(v)) &&
    !(x.issue?.relations||[]).some(r=>r.kind==="depends_on" && (!byId.has(r.target)||!closed(byId.get(r.target)))));
  const priority=x=>{const l=x.issue?.labels||[];return l.includes("p0")?0:l.includes("p1")?1:l.includes("p2")?2:3;};
  eligible.sort((a,b)=>priority(a)-priority(b)||a.seq-b.seq);
  // Only suggest an existing approved issue. Claim/review/execute are separate.
  const queue=eligible.map(x=>({seq:x.seq,priority:priority(x),assignee:x.issue?.assignee||null}));
  const linked=observations.filter(o=>byId.has(o.owner_triage?.resolution_ref)||byId.has(o.owner_triage?.regressed_from_ref));
  const waiting=linked.filter(({owner_triage:t})=>{
    const issue=byId.get(t.resolution_ref);
    return issue && closed(issue) && !["not_planned","duplicate"].includes(issue.issue?.close_reason) &&
      (t.status==="accepted" || (t.status==="verified"&&!t.verified_release));
  });
  const regressed=linked.filter(({owner_triage:t})=>byId.has(t.regressed_from_ref)&&t.status==="captured");
  const clusters=new Map();
  for(const o of linked){
    const t=o.owner_triage||{}, key=t.cluster_key||t.signature_hint;
    if(!key)continue;
    const seen=o.identity_kind==="auto_andon"?(o.observed_days??[o.first_seen_at,o.last_seen_at]):[o.created_at];
    const days=seen.filter(at=>Number.isFinite(at)&&at>=from&&at<=now).map(at=>Math.floor(at/86400000));
    if(!days.length)continue;
    if(!clusters.has(key))clusters.set(key,{days:new Set(),refs:[]});
    const c=clusters.get(key);
    for(const day of days)c.days.add(day);
    c.refs.push(o.id);
  }
  const lessons=[...clusters.entries()].filter(([,c])=>c.days.size>=3)
    .map(([key,c])=>({key,distinct_utc_days:c.days.size,observations:c.refs,action:"review_root_cause_and_promote_if_confirmed"}));
  const created=own.filter(x=>x.created_at>=from&&x.created_at<=now).length;
  return {scope:"magterm project Issues; observations linked to those Issues only",
    window:{from_ms:from,to_ms:now},issues:{total:own.length,open:active.length,closed:own.filter(closed).length,
      created_in_window:created,net_backlog_change:"unknown_without_event_history",
      awaiting_release:ready.map(x=>x.seq),pending_review:active.filter(x=>review(x)==="pending").map(x=>x.seq),
      eligible:queue,next_candidate:queue[0]?.seq??null},
    field:{awaiting_retest:waiting.map(o=>({observation:o.id,issue:byId.get(o.owner_triage.resolution_ref).seq})),
      regressions:regressed.map(o=>({observation:o.id,issue:byId.get(o.owner_triage.regressed_from_ref).seq})),
      verified:linked.filter(o=>o.owner_triage.status==="verified"&&o.owner_triage.verified_release).length,
      recurrence_rate:"unknown_without_independent_exposure_count"},
    lesson_candidates:lessons,
    unknown:{human_prompts:"unknown",release_rework_rate:"unknown",real_task_first_pass_rate:"unknown",model_tokens:"unknown"}};
}
export function miningSummary(report){
  if(!report?.snapshot||!Array.isArray(report.candidates))throw Error("Invalid mining report");
  return {scope:"gateway-wide execution history; workspace is review/suppression scope, not a job filter",
    jobs:report.snapshot.total_jobs, states:report.snapshot.by_state,
    unavailable_sources:report.snapshot.unavailable_sources||[],route_metrics:report.snapshot.route_metrics||null,
    scan_elapsed_ms:report.scan_elapsed_ms,candidates:report.candidates.map(c=>({fingerprint:c.fingerprint,family:c.behavior_family,grade:c.evidence_grade,tier:c.recommended_tier})),
    asset_metabolism:report.asset_metabolism||[],natural_reuse_rate:"unknown_without_independent_task_evidence"};
}
async function main(){
  const args=process.argv.slice(2); let days=7, actor="",mine=false,offline=false;
  for(let i=0;i<args.length;i++){
    if(args[i]==="--days")days=Number(args[++i]);
    else if(args[i]==="--actor")actor=args[++i]||"";
    else if(args[i]==="--mine")mine=true;
    else if(args[i]==="--offline")offline=true;
    else throw Error("Unknown argument "+args[i]);
  }
  if(!Number.isSafeInteger(days)||days<1||days>30)throw Error("days must be 1..30");
  const root=execFileSync("git",["rev-parse","--show-toplevel"],{encoding:"utf8"}).trim(), now=Date.now();
  const {issues,observations}=readFlywheelSnapshot(join(process.env.MAGTERM_HOME||join(homedir(),".magterm"),"magterm.db"));
  const out=summarize(issues,observations,{root,now,days,actor});
  const repo=collectRepoCISnapshot({repo:root,offline});
  out.repository={commit:repo.commit,branch:repo.branch,dirty_count:repo.dirty_count,worktree_count:repo.worktree_count,ci:repo.ci,release:repo.release};
  if(mine){
    const raw=execFileSync("magterm",["capability-mine","--repo",root,"--workspace","magterm","--since-ms",String(now-days*86400000),"--until-ms",String(now)],{encoding:"utf8",timeout:30000,maxBuffer:16<<20});
    out.mining=miningSummary(JSON.parse(raw));
  }
  console.log(JSON.stringify(out,null,2));
}
if(import.meta.url===pathToFileURL(process.argv[1]||"").href)main().catch(e=>{console.error("Flywheel check failed: "+e.message);process.exitCode=1;});
