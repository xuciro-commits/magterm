import {test} from "node:test";
import assert from "node:assert/strict";
import {mkdtempSync,writeFileSync,rmSync} from "node:fs";
import {tmpdir} from "node:os";
import {join} from "node:path";
import {spawnSync} from "node:child_process";
const valid="功能: 资源库——新增技能目录\n\n范围与行为变化\n- 新增目录。\n\n检查\n- 定点测试通过。\n\nCo-Authored-By: ChatGPT (GPT-6.2) <noreply@openai.com>\n";
function check(msg){const d=mkdtempSync(join(tmpdir(),"magterm-commit-"));try{const p=join(d,"msg");writeFileSync(p,msg);return spawnSync(process.execPath,["scripts/check-commit-msg.mjs",p],{encoding:"utf8"}).status}finally{rmSync(d,{recursive:true,force:true})}}
test("规范中文与真实署名格式",()=>assert.equal(check(valid),0));
test("多位实际贡献者",()=>assert.equal(check(valid+"Co-Authored-By: Gemini <noreply@google.com>\n"),0));
test("拒绝缺少署名、检查、错误标题与非尾注署名",()=>{for(const m of [valid.split("Co-Authored-By:")[0],valid.replace("检查\n- 定点测试通过。",""),valid.replace("功能:","feat:"),valid+"其他说明\n","Merge branch 'main'\n","fixup! x\n"])assert.notEqual(check(m),0)});
