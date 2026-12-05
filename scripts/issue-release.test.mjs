import test from "node:test";
import assert from "node:assert/strict";
import {validatePublication,closePublishedIssues,readyIssues} from "./issue-release.mjs";

const tag="v1.2.22",sha="a".repeat(40),fix="b".repeat(40),other="c".repeat(40);
const release={tagName:tag,isDraft:false,isPrerelease:false,publishedAt:"2026-12-05T12:00:00Z"};
const manifest={tag,version:tag.slice(1),commit:sha,ci_run:"1",release_run:"2"};
test("draft/untagged/mismatched release must not close",()=>{
 assert.throws(()=>validatePublication(tag,sha,{...release,isDraft:true},manifest));
 assert.throws(()=>validatePublication(tag,sha,{...release,isPrerelease:true},manifest));
 assert.throws(()=>validatePublication(tag,sha,{...release,publishedAt:null},manifest));
 assert.throws(()=>validatePublication(tag,sha,release,{...manifest,commit:other}));
 assert.throws(()=>validatePublication(tag,sha,release,{...manifest,ci_run:null}));
 assert.deepEqual(validatePublication(tag,sha,release,manifest),{tag,sha});
});
test("only published ancestor fix with evidence closes; pages and retries are safe",async()=>{
 const items=[
  {id:"1",seq:1,status:"triaged",issue:{fix_commit:fix,evidence:"tests passed"}},
  {id:"2",seq:2,status:"triaged",issue:{fix_commit:other,evidence:"tests passed"}},
  {id:"3",seq:3,status:"triaged",issue:{fix_commit:fix}},
  {id:"4",seq:4,status:"open",issue:{}},
 ];
 const changes=[];
 const api=async(path,method,body)=>{
  if(method==="PATCH"){const m=items.find(x=>path.endsWith("/"+x.id));assert.equal(body.fix_commit,m.issue.fix_commit);assert.equal(body.release_commit,sha);m.status="done";m.issue.release_tag=body.release_tag;changes.push(m.id);return m;}
  const page=items.filter(x=>x.status!=="done").sort((a,b)=>b.seq-a.seq),before=Number(new URL("http://local"+path).searchParams.get("before_seq")||0);
  const rows=page.filter(x=>!before||x.seq<before);return {items:rows.slice(0,2),has_more:rows.length>2,next_before_seq:rows[1]?.seq};
 };
 const proof=validatePublication(tag,sha,release,manifest);
 assert.deepEqual(await closePublishedIssues(api,proof,s=>s===fix),[1]);
 assert.deepEqual(await closePublishedIssues(api,proof,s=>s===fix),[]);
 assert.deepEqual(changes,["1"]);
 assert.equal(items[1].status,"triaged");
});
test("pagination must advance instead of silently dropping Issues",async()=>{
 await assert.rejects(readyIssues(async()=>({items:[],has_more:true,next_before_seq:7}),()=>true),/分页未推进/);
});
