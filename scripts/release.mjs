import {execFileSync} from "node:child_process";
import {readFileSync,writeFileSync,statSync} from "node:fs";
import {createHash} from "node:crypto";
import {join} from "node:path";
import {pathToFileURL} from "node:url";
import {localIssueAPI,readyIssues,isAncestor,waitForReleaseWorkflow,reconcilePublishedIssues} from "./issue-release.mjs";

export const stableTag = v => typeof v==="string" && v===v.trim() && /^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/.test(v);
export function compare(a,b){
 if(!stableTag(a)||!stableTag(b))throw Error("需要正式 SemVer tag");
 const x=a.slice(1).split(".").map(BigInt),y=b.slice(1).split(".").map(BigInt);
 for(let i=0;i<3;i++)if(x[i]!==y[i])return x[i]>y[i]?1:-1;
 return 0;
}
export function matchingMainCI(runs,sha){
 return runs.find(r=>r.headSha===sha&&r.headBranch==="main"&&r.event==="push");
}
function mainCI(sha,wait=false){
 const runs=JSON.parse(gh("run","list","--workflow","ci.yml","--branch","main","--commit",sha,"--event","push","--limit","20","--json","databaseId,status,conclusion,headSha,headBranch,event"));
 const matching=matchingMainCI(runs,sha);
 if(!matching)throw Error("对应 main CI 尚未建立，拒绝发布");
 if(matching.status!=="completed"&&wait)execFileSync("gh",["run","watch",String(matching.databaseId),"--exit-status","--interval","2"],{stdio:"inherit"});
 else if(matching.status!=="completed"||matching.conclusion!=="success")throw Error("对应 main CI 未通过");
 return matching.databaseId;
}
function requireDistributionIdentity(){
 const vars=JSON.parse(gh("variable","list","--json","name,value"));
 const formal=vars.some(v=>v.name==="MAGTERM_FORMAL_SIGNING"&&v.value==="true");
 const names=JSON.parse(gh("secret","list","--json","name")).map(v=>v.name);
 const required=["MACOS_COMMUNITY_P12","MACOS_COMMUNITY_PASSWORD",...(formal?["MACOS_DEVELOPER_ID_P12","MACOS_DEVELOPER_ID_PASSWORD","MACOS_NOTARY_API_KEY_P8","MACOS_NOTARY_KEY_ID","MACOS_NOTARY_ISSUER_ID"]:[])];
 const missing=required.filter(n=>!names.includes(n));
 if(missing.length)throw Error("签名身份未配置，拒绝创建 tag: "+missing.join(", "));
 {
  try{if(!git("show","HEAD:scripts/signing/community.pem").includes("-----BEGIN CERTIFICATE-----"))throw Error("invalid");}
  catch{throw Error("缺少已提交的社区公钥证书 scripts/signing/community.pem");}
 }
}
export const artifacts=[
 "Magterm-macos-arm64.zip",
 "magterm-darwin-arm64.tar.gz","magterm-darwin-amd64.tar.gz","magterm-linux-arm64.tar.gz","magterm-linux-amd64.tar.gz","magterm-windows-amd64.zip","magterm-windows-arm64.zip",
 "magterm-agent-darwin-arm64.tar.gz","magterm-agent-darwin-amd64.tar.gz","magterm-agent-linux-arm64.tar.gz","magterm-agent-linux-amd64.tar.gz","magterm-agent-windows-amd64.zip","magterm-agent-windows-arm64.zip",
 "magterm-relay-linux-arm64.tar.gz","magterm-relay-linux-amd64.tar.gz"
];
const run=(cmd,args)=>execFileSync(cmd,args,{encoding:"utf8",maxBuffer:16<<20}).trim();
const git=(...args)=>run("git",args);
const gh=(...args)=>run("gh",args);
export const digest=b=>createHash("sha256").update(b).digest("hex");
export function validateNotes(s){
 if(s.length>48000||!/[\u3400-\u9fff]/.test(s)||!/^## (新增功能|体验优化|问题修复|重要变更|兼容性)/m.test(s)||!/^[-*] \S/m.test(s)||/TODO|待填写|本次更新包含稳定性与性能优化。/i.test(s))throw Error("需要已审阅的中文产品更新说明，至少包含分类与具体条目");
}
export function parseNotes(raw,base,source){
 const first="<!-- release-base: "+(base||"none")+"; reviewed-source: "+source+" -->";
 if(!raw.startsWith(first+"\n"))throw Error("更新说明未绑定本次上一版本与审阅源码；重新运行 release-plan");
 const body=raw.slice(first.length+1).trim()+"\n";validateNotes(body);return body;
}
function notes(tag){return "docs/releases/"+tag+".md"}
function valid(tag){if(!stableTag(tag))throw Error("VERSION 必须是稳定三段 SemVer");return tag}
function published(){
 const pages=JSON.parse(gh("api","--paginate","--slurp","repos/{owner}/{repo}/releases?per_page=100"));
 return pages.flat().filter(x=>!x.draft&&!x.prerelease&&stableTag(x.tag_name)).map(x=>x.tag_name).sort(compare);
}
function checkSource(tag,base){
 const sha=git("rev-parse","HEAD");
 const version=git("show","HEAD:internal/version/version.go").match(/^const Version = "([^"]+)"/m)?.[1];
 if("v"+version!==tag)throw Error("程序版本与 tag 不一致；先单独提交版本和说明");
 const parent=git("rev-parse","HEAD^");
 const files=git("diff","--name-only",parent,sha).split("\n").sort();
 if(!files.includes(notes(tag))||files.some(f=>f!==notes(tag)&&f!=="internal/version/version.go"))throw Error("发布准备提交只能修改程序版本和本版说明");
 const before=git("show",parent+":internal/version/version.go");
 const after=git("show","HEAD:internal/version/version.go");
 if(before.replace(/^const Version = "[^"]+"/m,'const Version = "'+tag.slice(1)+'"')!==after)throw Error("版本文件混入了非版本变更");
 const body=parseNotes(git("show","HEAD:"+notes(tag)),base,parent);
 return {sha,body};
}
function previous(tag,tags){const latest=tags.at(-1);if(latest&&compare(tag,latest)<=0)throw Error("版本必须高于所有已公开正式版本："+latest);return latest||""}
function verifyBase(base,sha){if(base)git("merge-base","--is-ancestor",base+"^{commit}",sha)}
function tagCommit(tag){return git("rev-parse","refs/tags/"+tag+"^{commit}")}
function remoteTagCommit(tag){
 const ref="refs/tags/"+tag;
 const rows=git("ls-remote","origin",ref,ref+"^{}").split("\n").map(s=>s.split(/\s+/));
 return rows.find(x=>x[1]===ref+"^{}")?.[0]||rows.find(x=>x[1]===ref)?.[0]||"";
}
function validate(tag){
 const base=previous(tag,published());
 const {sha}=checkSource(tag,base);
 if(tagCommit(tag)!==sha||remoteTagCommit(tag)!==sha)throw Error("checkout 与远端 tag 不一致");
 git("merge-base","--is-ancestor",sha,"refs/remotes/origin/main");
 verifyBase(base,sha);
 return {sha,base};
}
function manifest(tag,dir,base){
 const {sha,body}=checkSource(tag,base);if(tagCommit(tag)!==sha)throw Error("manifest 源码不是 tag");
 if(base)verifyBase(base,sha);
 const raw=Buffer.from(body,"utf8");
 writeFileSync(join(dir,"release-notes.md"),raw);
 const entries=artifacts.map(name=>{const file=join(dir,name);const size=statSync(file).size;if(size<=0)throw Error("空制品 "+name);return {name,size,sha256:digest(readFileSync(file))}});
 const componentsSource=readFileSync("internal/version/components.go","utf8");
 const component=(name)=>{const m=componentsSource.match(new RegExp("\\b"+name+'\\s*=\\s*"([^"]+)"'));if(!m)throw Error("missing component version "+name);return m[1]};
 const components={controller:tag.slice(1),agent:component("AgentVersion"),relay:component("RelayVersion"),agent_release:"v"+component("AgentRelease"),relay_protocol:component("RelayProtocol")};
 const result={schema:1,tag,version:tag.slice(1),components,commit:sha,previous_tag:base,notes_sha256:digest(raw),artifacts:entries,ci_run:process.env.MAGTERM_CI_RUN||null,release_run:process.env.GITHUB_RUN_ID||null,macos_signing:process.env.MAGTERM_REQUIRE_DEVELOPER_ID==="1"?"developer-id":process.env.MAGTERM_COMMUNITY_SHA1?"community":"ad-hoc",macos_signing_certificate:process.env.MAGTERM_COMMUNITY_SHA1||null,macos_notarized:process.env.MAGTERM_REQUIRE_DEVELOPER_ID==="1"};
 writeFileSync(join(dir,"release-manifest.json"),JSON.stringify(result,null,2)+"\n");
}
async function main(){
 const [mode,version,dir,base=""]=process.argv.slice(2),tag=valid("v"+(version||"").replace(/^v/,""));
 if(mode==="plan"){
  const sha=git("rev-parse","HEAD"),from=previous(tag,published());verifyBase(from,sha);
  const range=from?from+".."+sha:sha;
  console.log("目标 "+tag+"\n上次正式发布 "+(from||"无")+"\n候选 "+sha);
  console.log(git("log","--format=%h %s%n%b",range));
  if(from)console.log(git("diff","--stat",from,sha));
  console.log("说明文件首行：<!-- release-base: "+(from||"none")+"; reviewed-source: "+sha+" -->");
  console.log("审阅完整 git diff "+(from||"<初始版本>")+" "+sha+"；综合归纳最终用户变化，去重，不写未交付功能。提交 "+notes(tag)+" 和程序版本后再 make release VERSION="+tag.slice(1));
 }else if(mode==="validate"){
  const v=validate(tag);console.log(JSON.stringify({...v,ci_run:mainCI(v.sha)}));
 }else if(mode==="manifest"){manifest(tag,dir,base)}
 else if(mode==="publish-check"){
  const v=validate(tag);console.log(JSON.stringify(v));
 }else if(mode==="release"){
  if(git("branch","--show-current")!=="main"||git("status","--porcelain"))throw Error("仅允许干净的 main 发版");
  git("fetch","origin","--tags");const from=previous(tag,published());const {sha}=checkSource(tag,from);
  if(git("rev-parse","origin/main")!==sha)throw Error("先将已审阅的提交推送 main");
  verifyBase(from,sha);
  if(git("tag","--list",tag))throw Error("tag 已存在，禁止覆盖");
  requireDistributionIdentity();
  mainCI(sha,true);
  if(git("status","--porcelain")||git("rev-parse","HEAD")!==sha||git("ls-remote","origin","refs/heads/main").split(/\s/)[0]!==sha)throw Error("候选发生变化");
  if(previous(tag,published())!==from)throw Error("上一正式版本已变化，必须重新审阅说明");
  git("tag","-a",tag,sha,"-m","Magterm "+tag);
  execFileSync("git",["push","origin","refs/tags/"+tag],{stdio:"inherit"});
  console.log("已提交不可变 tag，Release 工作流复用相同提交的 CI 结果并构建制品："+tag);
  const api=await localIssueAPI({optional:true});
  if(!api){console.log("本机 Issues API 尚不可用；正式发布并升级后可运行 make issue-close-release VERSION="+tag);return;}
  const candidates=await readyIssues(api,fix=>isAncestor(fix,sha));
  if(candidates.length){
   console.log("检测到 "+candidates.length+" 项待发版 Issue，发布成功后核对并关单；失败保持开放。");
   await waitForReleaseWorkflow(tag,sha);
   const closed=await reconcilePublishedIssues(tag,api);
   console.log("正式发布关单："+(closed.map(n=>"#"+n).join(", ")||"无"));
  }
 }else throw Error("unknown mode")
}
if(import.meta.url===pathToFileURL(process.argv[1]||"").href){main().catch(e=>{console.error(e.message);process.exitCode=1;});}
