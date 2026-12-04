import {test} from 'node:test';
import assert from 'node:assert/strict';
import {cpSync,mkdtempSync,readFileSync,rmSync,writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {spawnSync} from 'node:child_process';
const web='internal/gateway/web';
const run=dir=>spawnSync(process.execPath,['scripts/check-web-injection.mjs',...(dir?[dir]:[])],{encoding:'utf8'});
function withApp(edit){const d=mkdtempSync(join(tmpdir(),'magterm-inj-'));try{cpSync(web,d,{recursive:true});const p=join(d,'app.js');writeFileSync(p,edit(readFileSync(p,'utf8')));return run(d)}finally{rmSync(d,{recursive:true,force:true})}}
test('当前主文件的模块注入与导出一致',()=>{const r=run();assert.equal(r.status,0,r.stdout+r.stderr)});
test('拒绝漏掉嵌套注入方法（拓扑模块缺 humanGate.sudoList）',()=>{
  const r=withApp(s=>{const t=s.replace(',sudoList:(...a)=>humanGate.sudoList(...a)','');assert.notEqual(t,s);return t});
  assert.notEqual(r.status,0);assert.match(r.stdout,/sudoList/);
});
test('拒绝主文件调用模块未导出的方法',()=>{
  const r=withApp(s=>s+'\ntopologyCtl.noSuchMethod();\n');
  assert.notEqual(r.status,0);assert.match(r.stdout,/noSuchMethod/);
});
