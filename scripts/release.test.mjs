import {test} from "node:test";
import assert from "node:assert/strict";
import {stableTag,compare,validateNotes,parseNotes,artifacts,matchingMainCI} from "./release.mjs";
test("stable release version ordering and invalid refs",()=>{
 for(const s of ["v0.8.9","v0.8.10","v1.0.0"])assert.ok(stableTag(s));
 for(const s of ["v0.08.9","v1.2","v1.2.3-rc.1","v1.2.3;echo","main","v1.2.3\n"])assert.equal(stableTag(s),false);
 assert.equal(compare("v0.8.10","v0.8.9"),1);
 assert.equal(compare("v0.8.9","v0.8.10"),-1);
 assert.equal(compare("v1.0.0","v1.0.0"),0);
 assert.equal(new Set(artifacts).size,15);
});
test("reviewed product notes are mandatory",()=>{
 assert.doesNotThrow(()=>validateNotes("## 新增功能\n- 支持资源回退。"));
 for(const s of ["","## Features\n- New","## 新增功能\n- TODO","本次更新包含稳定性与性能优化。"])assert.throws(()=>validateNotes(s));
});

test("notes bind the exact reviewed source and previous official release",()=>{
 const source="a".repeat(40),body="## 新增功能\n- 资源历史。";
 const raw="<!-- release-base: v0.8.9; reviewed-source: "+source+" -->\n"+body;
 assert.equal(parseNotes(raw,"v0.8.9",source),body+"\n");
 assert.throws(()=>parseNotes(raw,"v0.8.8",source));
 assert.throws(()=>parseNotes(raw,"v0.8.9","b".repeat(40)));
});

import {execFileSync} from "node:child_process";
import {mkdtempSync,mkdirSync,writeFileSync,readFileSync,rmSync} from "node:fs";
import {tmpdir} from "node:os";
import {join} from "node:path";
import {fileURLToPath} from "node:url";
import {createHash} from "node:crypto";

test("release gate and manifest in isolated real git repository",()=>{
 const root=mkdtempSync(join(tmpdir(),"magterm-release-gate-")),remote=join(root,"remote.git"),repo=join(root,"repo"),shim=join(root,"shim");
 try{
  mkdirSync(shim);
  const fakeGH=join(shim,"gh");
  writeFileSync(fakeGH,'#!/bin/sh\ncase "$1 $2" in\n "api --paginate") printf "%s\\n" "$FIXTURE_RELEASES";;\n "variable list") printf "[]\\n";;\n "secret list") printf "%s\\n" "$FIXTURE_SECRETS";;\n "run list") printf "[{\\"databaseId\\":1,\\"headSha\\":\\"%s\\",\\"headBranch\\":\\"main\\",\\"event\\":\\"push\\",\\"status\\":\\"completed\\",\\"conclusion\\":\\"%s\\"}]\\n" "$(git rev-parse HEAD)" "$FIXTURE_CI";;\n *) exit 99;;\nesac\n',{mode:0o755});
  const env={...process.env,GIT_CONFIG_GLOBAL:"/dev/null",GIT_CONFIG_NOSYSTEM:"1",PATH:shim+":"+process.env.PATH,FIXTURE_RELEASES:JSON.stringify([[{tag_name:"v0.8.9",draft:false,prerelease:false}]]),FIXTURE_CI:"failure",FIXTURE_SECRETS:"[]"};
  const git=(cwd,...args)=>execFileSync("git",args,{cwd,env,encoding:"utf8",stdio:["ignore","pipe","pipe"]}).trim();
  git(root,"init","--bare","--initial-branch=main",remote);
  git(root,"clone",remote,repo);
  git(repo,"config","user.name","Fixture");git(repo,"config","user.email","fixture@example.invalid");git(repo,"config","commit.gpgsign","false");
  mkdirSync(join(repo,"internal/version"),{recursive:true});mkdirSync(join(repo,"docs/releases"),{recursive:true});
  const store=join(repo,"internal/version/version.go");
  writeFileSync(store,'package version\nconst Version = "0.8.9"\n');
  writeFileSync(join(repo,"internal/version/components.go"),'package version\nconst (\n AgentVersion = "0.8.7"\n RelayVersion = "0.8.8"\n AgentRelease = "0.8.7"\n RelayProtocol = "2"\n)\n');
  git(repo,"add","internal/version/version.go","internal/version/components.go");git(repo,"commit","-m","base");git(repo,"tag","v0.8.9");
  writeFileSync(join(repo,"feature.txt"),"reviewed feature");git(repo,"add","feature.txt");git(repo,"commit","-m","feature");
  mkdirSync(join(repo,"scripts/signing"),{recursive:true});writeFileSync(join(repo,"scripts/signing/community.pem"),"-----BEGIN CERTIFICATE-----\nfixture\n-----END CERTIFICATE-----\n");git(repo,"add","scripts/signing/community.pem");git(repo,"commit","-m","public certificate");
  const reviewed=git(repo,"rev-parse","HEAD");
  const script=fileURLToPath(new URL("./release.mjs",import.meta.url));
  const invoke=(...args)=>execFileSync(process.execPath,[script,...args],{cwd:repo,env,encoding:"utf8",stdio:["ignore","pipe","pipe"]});
  assert.match(invoke("plan","0.8.10"),new RegExp(reviewed));
  writeFileSync(store,'package version\nconst Version = "0.8.10"\n');
  const notes="## 新增功能\n- 测试发布门禁。\n";
  writeFileSync(join(repo,"docs/releases/v0.8.10.md"),"<!-- release-base: v0.8.9; reviewed-source: "+reviewed+" -->\n"+notes);
  git(repo,"add","internal/version/version.go","docs/releases/v0.8.10.md");git(repo,"commit","-m","prepare release");
  git(repo,"push","origin","main","refs/tags/v0.8.9");
  assert.throws(()=>invoke("release","0.8.10"),/签名身份未配置/);
  env.FIXTURE_SECRETS=JSON.stringify([{name:"MACOS_COMMUNITY_P12"},{name:"MACOS_COMMUNITY_PASSWORD"}]);
  assert.throws(()=>invoke("release","0.8.10"),/对应 main CI 未通过/);
  assert.equal(git(repo,"tag","--list","v0.8.10"),"");
  env.FIXTURE_CI="success";
  assert.match(invoke("release","0.8.10"),/已提交不可变 tag/);
  const sha=git(repo,"rev-parse","HEAD");
  assert.equal(JSON.parse(invoke("validate","v0.8.10")).sha,sha);
  assert.throws(()=>invoke("release","0.8.10"),/tag 已存在/);
  const dist=join(root,"dist");mkdirSync(dist);
  for(const name of artifacts)writeFileSync(join(dist,name),"fixture "+name);
  invoke("manifest","v0.8.10",dist,"v0.8.9");
  const manifest=JSON.parse(readFileSync(join(dist,"release-manifest.json"),"utf8"));
  assert.equal(manifest.commit,sha);assert.equal(manifest.previous_tag,"v0.8.9");assert.deepEqual(manifest.components,{controller:"0.8.10",agent:"0.8.7",relay:"0.8.8",agent_release:"v0.8.7",relay_protocol:"2"});
  assert.equal(readFileSync(join(dist,"release-notes.md"),"utf8"),notes);
  for(const entry of manifest.artifacts){assert.equal(entry.sha256,createHash("sha256").update(readFileSync(join(dist,entry.name))).digest("hex"))}
  writeFileSync(join(repo,"feature.txt"),"changed after review");git(repo,"add","feature.txt");git(repo,"commit","-m","new code");
  assert.throws(()=>invoke("validate","v0.8.10"),/发布准备提交只能修改/);
  git(repo,"checkout","--detach",sha);
  env.FIXTURE_RELEASES=JSON.stringify([[{tag_name:"v0.8.11",draft:false,prerelease:false}]]);
  assert.throws(()=>invoke("validate","v0.8.10"),/版本必须高于/);
 }finally{rmSync(root,{recursive:true,force:true})}
});

test("only exact main push CI may authorize packaging",()=>{
 const base={headSha:"abc",headBranch:"main",event:"push",status:"completed",conclusion:"success"};
 assert.equal(matchingMainCI([{...base,headSha:"other"},{...base,event:"pull_request"},{...base,headBranch:"feature"}],"abc"),undefined);
 assert.equal(matchingMainCI([base],"abc"),base);
});
