import {test} from "node:test";
import assert from "node:assert/strict";
import {mkdtempSync,writeFileSync,mkdirSync,rmSync,readFileSync} from "node:fs";
import {tmpdir} from "node:os";
import {join,resolve} from "node:path";
import {spawnSync,execFileSync} from "node:child_process";
const hook=resolve(".githooks/pre-commit");
function check(file,content,unstaged){
  const cwd=mkdtempSync(join(tmpdir(),"magterm-hook-"));
  try{
    execFileSync("git",["init","-q"],{cwd});
    const dir=join(cwd,file,"..");mkdirSync(dir,{recursive:true});
    writeFileSync(join(cwd,file),content);
    execFileSync("git",["add","--",file],{cwd});
    if(unstaged!==undefined)writeFileSync(join(cwd,file),unstaged);
    return spawnSync("bash",[hook],{cwd,encoding:"utf8"}).status;
  }finally{rmSync(cwd,{recursive:true,force:true})}
}
test("暂存内容合规，即使工作区存在未暂存错误",()=>assert.equal(check("valid.go","package valid\n","package valid\nfunc  x(){}\n"),0));
test("拒绝未格式化的暂存 Go 代码，即使工作区已修复",()=>assert.notEqual(check("invalid.go","package invalid\nfunc  x(){}\n","package invalid\n\nfunc x() {}\n"),0));
test("拒绝暂存空白和临时运行产物",()=>{for(const [f,c] of [["bad.txt","bad  \n"],["testScratch.go","package test\n"],["bin/fixture","fixture"],["runtime.db","fixture"],["admin.key","fixture"]])assert.notEqual(check(f,c),0)});
test("批量 JS 语法检查正确传递失败",()=>{
 const cwd=mkdtempSync(join(tmpdir(),"magterm-js-check-"));
 try{
   writeFileSync(join(cwd,"a.js"),"const ok = 1;\n");
   writeFileSync(join(cwd,"b.js"),"const bad = ;\n");
   const r=spawnSync("find",[".","-name","*.js","-type","f","-exec","sh","-c",'for f do node --check "$f" || exit 1; done',"sh","{}","+"],{cwd,encoding:"utf8"});
   assert.notEqual(r.status,0);
 }finally{rmSync(cwd,{recursive:true,force:true})}
});

test("只允许指定路径的纯公开签名证书",()=>{
 const cert=readFileSync(resolve("scripts/signing/community.pem"),"utf8");
 assert.equal(check("scripts/signing/community.pem",cert),0);
 assert.notEqual(check("scripts/signing/community.pem",cert+cert),0);
 assert.notEqual(check("scripts/signing/community.pem",cert+"unexpected trailing content\n"),0);
 assert.notEqual(check("other.pem",cert),0);
 assert.notEqual(check("signing.p12","fixture"),0);
 assert.notEqual(check("signing.password","fixture"),0);
});
