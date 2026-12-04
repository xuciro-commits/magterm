// GitHub-hosted control plane only. Each actual platform job is independently
// dispatched; no admin/PAT or signing credentials enter this router.
import {pathToFileURL} from "node:url";
import {setTimeout as sleep} from "node:timers/promises";
import {randomUUID} from "node:crypto";

const queueMs=45_000;
const busyQueueMs=180_000;
const pollMs=3000;
const completed=r=>r.status==="completed";
export function disposition(run,jobs,elapsed,limit=queueMs){
 if(completed(run)){
  if(run.conclusion==="success"){if(!jobs.length||jobs.some(j=>j.status!=="completed"))return "wait";return jobs.length===1&&jobs[0].conclusion==="success"?"success":"fail";}
  // A failed check or signing step is not a machine outage. Only explicitly
  // infrastructure-only outcomes before steps ran permit another worker.
  if(["startup_failure","stale"].includes(run.conclusion)&&!jobs.some(j=>j.steps?.some(s=>s.started_at&&s.status!=="queued")))return "fallback";
  return "fail";
 }
 if(elapsed>=limit&&jobs.every(j=>j.status==="queued"||j.status==="waiting"||j.status==="pending")&&["queued","requested","waiting","pending","in_progress"].includes(run.status))return "cancel-queued";
 return "wait";
}
export async function routeTarget({local,cloud,api,inputs,workflow,clock=Date.now,pause=sleep,queueLimit=queueMs,busyQueueLimit=busyQueueMs,log=console.log}){
 const start=async target=>{
  const result=await api.dispatch(workflow,{...inputs,target,request:randomUUID()});
  if(!Number.isSafeInteger(result.workflow_run_id))throw Error("Dispatch did not return an exact run ID; refusing duplicate dispatch");
  log(target+" run "+result.workflow_run_id);
  return result.workflow_run_id;
 };
 async function watch(id,target,isLocal){
  const began=clock(),deadline=began+25*60_000;
  let limit=queueLimit;
  for(;;){
   const run=await api.run(id),jobs=await api.jobs(id);
   const state=disposition(run,jobs,clock()-began,limit);
   if(state==="success")return true;
   if(state==="fail")throw Error(target+" concluded "+run.conclusion+" (run "+id+"); no fallback for failed checks");
   if(state==="fallback"){if(isLocal)return false;throw Error(target+" infrastructure startup failed (run "+id+")");}
   if(isLocal&&state==="cancel-queued"){
    if(limit<busyQueueLimit&&clock()-began<busyQueueLimit&&api.localQueueBusy){
     let busy=false;
     try{busy=await api.localQueueBusy(workflow,target,id);}catch(e){log("Runner occupancy unknown: "+e.message);}
     if(busy){limit=busyQueueLimit;log("Local runner occupied or just released; extending bounded queue wait to "+limit+"ms");continue;}
    }
    // Re-read right before cancellation. Never cancel a known running job
    // just because the queue deadline elapsed.
    const latest=await api.run(id),freshJobs=await api.jobs(id);
    if(disposition(latest,freshJobs,clock()-began,limit)!=="cancel-queued")continue;
    await api.cancel(id);
    const stopAt=clock()+60_000;
    for(;;){
     const final=await api.run(id);
     if(completed(final)){
      const finalJobs=await api.jobs(id);
      if(final.conclusion==="success"&&finalJobs.length===1&&finalJobs[0].conclusion==="success")return true;
      if(final.conclusion!=="cancelled"||finalJobs.some(j=>j.steps?.some(s=>s.started_at&&s.status!=="queued")))throw Error("Local job started or changed during cancellation; inspect run "+id+" before retrying");
      log("Local queue unassigned at bounded deadline; cancelled "+id+", transferring only "+target);
      return false;
     }
     if(clock()>=stopAt)throw Error("Cancellation not confirmed; refusing parallel execution");
     await pause(pollMs);
    }
   }
   if(clock()>=deadline)throw Error(target+" did not finish within coordinator deadline (run "+id+")");
   await pause(pollMs);
  }
 }
 if(workflow==="release-worker.yml"&&api.activeRelease){
  const active=await api.activeRelease(inputs.tag);
  if(active.length>1)throw Error("Multiple active release workers; inspect before dispatch");
  if(active.length===1){
   const r=active[0],target=r.display_title.split(" ")[2];
   if(![local,cloud,"local-release"].includes(target))throw Error("Unexpected existing release worker");
   log("Resuming existing "+target+" run "+r.id);
   if(await watch(r.id,target,target==="local-release"))return;
   local=null;
  }
 }
 if(local&&await watch(await start(local),local,true))return;
 if(workflow==="release-worker.yml"&&await api.releaseExists(inputs.tag))throw Error("Release/draft already exists; refusing duplicate publication");
 if(!await watch(await start(cloud),cloud,false))throw Error("Hosted worker did not succeed");
}
// GitHub Actions read endpoints are eventually consistent after dispatch.
// Never retry a mutating request: a lost response can mean it already ran.
export async function retryRead(read,{pause=sleep,attempts=7}={}){
 for(let i=0;;i++){
  try{return await read()}catch(e){
   const retryable=e.status===404||e.status===429||e.status>=500||e.name==="TimeoutError"||e.name==="AbortError"||e instanceof TypeError;
   if(!retryable||i>=attempts-1)throw e;
   await pause(Math.min(5000,500*2**i));
  }
 }
}
function githubAPI(){
 const repo=process.env.GITHUB_REPOSITORY,token=process.env.GH_TOKEN;
 if(!/^[\w.-]+\/[\w.-]+$/.test(repo||"")||!token)throw Error("Missing repository or workflow token");
 async function request(path,method="GET",body,allow404=false){
  const once=async()=>{
   const r=await fetch("https://api.github.com/repos/"+repo+path,{method,headers:{Authorization:"Bearer "+token,Accept:"application/vnd.github+json","X-GitHub-Api-Version":"2026-03-10","Content-Type":"application/json"},body:body?JSON.stringify(body):undefined,signal:AbortSignal.timeout(20_000),redirect:"error"});
   if(allow404&&r.status===404)return null;
   if(!r.ok){const e=Error(method+" "+path+" failed: "+r.status);e.status=r.status;throw e}
   return r.status===204||r.status===202?{}:await r.json();
  };
  return method==="GET"?retryRead(once):once();
 }
 return {
  dispatch:(workflow,inputs)=>request("/actions/workflows/"+workflow+"/dispatches","POST",{ref:"main",inputs,return_run_details:true}),
  run:id=>request("/actions/runs/"+id),
  jobs:async id=>(await request("/actions/runs/"+id+"/jobs?per_page=100")).jobs,
  localQueueBusy:async(workflow,target,id)=>{
   // Actions read permission is enough; no runner administration scope.
   // Assigned jobs on the same local target are positive evidence of occupancy,
   // not a claim that an unassigned runner is offline.
   const {workflow_runs:runs}=await request("/actions/workflows/"+workflow+"/runs?event=workflow_dispatch&per_page=30");
   const label={"local-mac":"macserver","local-linux":"magterm-linux","local-release":"magterm-release"}[target];
   if(!label)return false;
   const cutoff=Date.now()-20_000;
   for(const r of runs){
    if(r.id===id||!(r.display_title?.startsWith("CI "+target+" ")||r.display_title?.split(" ")[2]===target))continue;
    if(completed(r)&&Date.parse(r.updated_at)<cutoff)continue;
    const {jobs}=await request("/actions/runs/"+r.id+"/jobs?per_page=100");
    if(jobs.some(j=>j.runner_id>0&&j.labels?.includes(label)&&(j.status==="in_progress"||(j.status==="completed"&&Date.parse(j.completed_at)>=cutoff))))return true;
   }
   return false;
  },
  cancel:id=>request("/actions/runs/"+id+"/cancel","POST"),
  releaseExists:async tag=>!!await request("/releases/tags/"+encodeURIComponent(tag),"GET",undefined,true),
  activeRelease:async tag=>(await request("/actions/workflows/release-worker.yml/runs?event=workflow_dispatch&per_page=100")).workflow_runs.filter(r=>!completed(r)&&r.display_title?.startsWith("Release "+tag+" "))
 };
}
async function main(){
 const api=githubAPI(),mode=process.argv[2];
 if(mode==="ci"){
  const sha=process.env.GITHUB_SHA;
  if(!/^[a-f0-9]{40}$/.test(sha||""))throw Error("Invalid CI SHA");
  const result=await Promise.allSettled([
   routeTarget({api,workflow:"ci-worker.yml",inputs:{sha},local:process.env.FORCE_CLOUD_MAC==="true"?null:"local-mac",cloud:"cloud-mac"}),
   routeTarget({api,workflow:"ci-worker.yml",inputs:{sha},local:process.env.LOCAL_LINUX==="true"?"local-linux":null,cloud:"cloud-linux"})
  ]);
  for(const r of result)if(r.status==="rejected")console.error(r.reason.message);
  if(result.some(r=>r.status==="rejected"))throw Error("Platform CI failed");
 }else if(mode==="release"){
  const tag=process.env.TAG;
  if(!/^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/.test(tag||""))throw Error("Invalid release tag");
  if(await api.releaseExists(tag))throw Error("Release or draft already exists");
  await routeTarget({api,workflow:"release-worker.yml",inputs:{tag},local:process.env.FORCE_CLOUD_RELEASE==="true"?null:"local-release",cloud:"cloud-release"});
 }else throw Error("Expected ci or release");
}
if(import.meta.url===pathToFileURL(process.argv[1]||"").href)main().catch(e=>{console.error(e.message);process.exitCode=1});
