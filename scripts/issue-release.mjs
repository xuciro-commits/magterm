// Reconcile local Issues only after a real published release. GitHub is the
// existing release channel, NOT an Issues store or runtime dependency.
import {execFileSync} from "node:child_process";
import {readFileSync} from "node:fs";
import {homedir} from "node:os";
import {join} from "node:path";
import {pathToFileURL} from "node:url";

const shaPattern=/^[0-9a-f]{40}$/;
const versionPattern=/^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/;
const git=(...a)=>execFileSync("git",a,{encoding:"utf8",stdio:["ignore","pipe","pipe"]}).trim();
const gh=(...a)=>execFileSync("gh",a,{encoding:"utf8",maxBuffer:16<<20,stdio:["ignore","pipe","pipe"]}).trim();

export async function localIssueAPI({optional=false}={}){
 const u=new URL(process.env.MAGTERM_URL||"http://127.0.0.1:18780");
 if(!["127.0.0.1","localhost","[::1]"].includes(u.hostname)||!["http:","https:"].includes(u.protocol)||u.username||u.password)throw Error("Issue 关单只允许本机网关，不向外部主机发送主人令牌");
 let token;
 try{token=readFileSync(join(process.env.MAGTERM_HOME||join(homedir(),".magterm"),"admin.token"),"utf8").trim();}
 catch(e){if(optional&&e.code==="ENOENT")return null;throw Error("本机 Issue 管理令牌不可用");}
 const api=async(path,method="GET",body)=>{
  const r=await fetch(new URL("/api/v1"+path,u),{method,headers:{Authorization:"Bearer "+token,"Content-Type":"application/json"},body:body===undefined?undefined:JSON.stringify(body),signal:AbortSignal.timeout(5000),redirect:"error"});
  const data=await r.json().catch(()=>({}));
  if(!r.ok){const e=Error("Issue API HTTP "+r.status+": "+(data.error||""));e.status=r.status;throw e;}
  return data;
 };
 try{await api("/issues?status=open&limit=1");}
 catch(e){if(optional&&(e.status===404||e.cause?.code==="ECONNREFUSED"))return null;throw e;}
 return api;
}
export async function readyIssues(api,contains){
 const out=[];let cursor=0;
 for(let n=0;n<500;n++){
  const page=await api("/issues?status=open&limit=100"+(cursor?"&before_seq="+cursor:""));
  for(const issue of page.items||[]){
   const fix=issue.issue?.fix_commit;
   if(shaPattern.test(fix||"")&&issue.issue?.evidence&&contains(fix))out.push(issue);
  }
  if(!page.has_more)return out;
  const next=page.next_before_seq;if(!next||cursor&&next>=cursor)throw Error("Issue 分页未推进");cursor=next;
 }
 throw Error("Issue 分页超过安全上限");
}
export function validatePublication(tag,sha,release,manifest){
 if(!versionPattern.test(tag)||!shaPattern.test(sha)||release.tagName!==tag||release.isDraft||release.isPrerelease||!release.publishedAt)throw Error("没有已公开的正式版本，保留 Issue 开放");
 if(manifest.tag!==tag||manifest.version!==tag.slice(1)||manifest.commit!==sha||!manifest.ci_run||!manifest.release_run)throw Error("发布 manifest 与 tag/commit 不一致，保留 Issue 开放");
 return {tag,sha};
}
export async function closePublishedIssues(api,proof,contains){
 const candidates=await readyIssues(api,contains),closed=[];
 for(const m of candidates){
  const r=await api("/issues/"+encodeURIComponent(m.id),"PATCH",{action:"released",fix_commit:m.issue.fix_commit,release_tag:proof.tag,release_commit:proof.sha});
  if(r.status!=="done"||r.issue?.release_tag!==proof.tag)throw Error("Issue #"+m.seq+" 未确认关闭");
  closed.push(m.seq);
 }
 return closed;
}
export function isAncestor(fix,sha){
 if(!shaPattern.test(fix)||!shaPattern.test(sha))return false;
 try{git("merge-base","--is-ancestor",fix,sha);return true;}catch{return false;}
}
export async function waitForReleaseWorkflow(tag,sha){
 for(let i=0;i<60;i++){
  const runs=JSON.parse(gh("run","list","--workflow","release.yml","--commit",sha,"--event","push","--limit","20","--json","databaseId,status,conclusion,headSha,headBranch,event"));
  const run=runs.find(r=>r.headSha===sha&&r.headBranch===tag&&r.event==="push");
  if(run){
   if(run.status!=="completed")execFileSync("gh",["run","watch",String(run.databaseId),"--exit-status","--interval","2"],{stdio:"inherit",timeout:20*60*1000});
   else if(run.conclusion!=="success")throw Error("Release 工作流未成功");
   return;
  }
  await new Promise(r=>setTimeout(r,2000));
 }
 throw Error("未发现对应 Release 工作流");
}
export async function reconcilePublishedIssues(tag,api){
 if(!versionPattern.test(tag))throw Error("需要正式 SemVer tag");
 const sha=git("rev-parse","refs/tags/"+tag+"^{commit}");
 const rows=git("ls-remote","origin","refs/tags/"+tag,"refs/tags/"+tag+"^{}").split("\n").map(x=>x.split(/\s+/));
 const remote=rows.find(x=>x[1]==="refs/tags/"+tag+"^{}")?.[0]||rows.find(x=>x[1]==="refs/tags/"+tag)?.[0];
 if(remote!==sha)throw Error("本地和远端发布 tag 不一致");
 const release=JSON.parse(gh("release","view",tag,"--json","tagName,isDraft,isPrerelease,publishedAt"));
 const manifest=JSON.parse(gh("release","download",tag,"--pattern","release-manifest.json","--output","-"));
 const proof=validatePublication(tag,sha,release,manifest);
 for(const id of [manifest.ci_run,manifest.release_run]){
  if(!/^\d+$/.test(String(id)))throw Error("无效发布验收编号");
  const run=JSON.parse(gh("run","view",String(id),"--json","conclusion,headSha"));
  if(run.conclusion!=="success"||run.headSha!==sha)throw Error("发布对应 CI/制品门禁未通过");
 }
 return closePublishedIssues(api,proof,fix=>isAncestor(fix,sha));
}
async function main(){
 const tag="v"+String(process.argv[2]||"").replace(/^v/,"");
 const api=await localIssueAPI();
 const closed=await reconcilePublishedIssues(tag,api);
 console.log("正式发布关单："+(closed.length?closed.map(n=>"#"+n).join(", "):"无符合条件的开放 Issue"));
}
if(import.meta.url===pathToFileURL(process.argv[1]||"").href){main().catch(e=>{console.error(e.message);process.exitCode=1;});}
