import fs from 'node:fs';
import path from 'node:path';
import {fileURLToPath} from 'node:url';
// 核对 app.js 里每个 createXxx({...}) 模块工厂：注入键与模块解构一致、嵌套注入方法齐全、主文件调用的方法模块都导出。
// 只做静态名字核对，不执行代码；用法：node scripts/check-web-injection.mjs [web 目录]
const root=path.resolve(path.dirname(fileURLToPath(import.meta.url)),'..');
const web=path.resolve(process.argv[2]||path.join(root,'internal/gateway/web'));
const app=fs.readFileSync(path.join(web,'app.js'),'utf8');
const BS=String.fromCharCode(92),NL=String.fromCharCode(10);
const Q=[String.fromCharCode(34),String.fromCharCode(39),String.fromCharCode(96)];
function skipStr(s,k){const q=s[k];for(k++;k<s.length;k++){if(s[k]===BS){k++;continue}if(s[k]===q)return k}return s.length}
function balanced(s,i){let d=0;for(let k=i;k<s.length;k++){const c=s[k];
 if(Q.includes(c)){k=skipStr(s,k);continue}
 if(c==='/'&&s[k+1]==='/'){while(k<s.length&&s[k]!==NL)k++;continue}
 if(c==='/'&&s[k+1]==='*'){k=s.indexOf('*/',k+2)+1;continue}
 if(c==='{')d++;else if(c==='}'){d--;if(d===0)return k}}return -1}
function splitTop(b){const o=[];let d=0,cur='';for(let k=0;k<b.length;k++){const c=b[k];
 if(Q.includes(c)){const e=skipStr(b,k);cur+=b.slice(k,e+1);k=e;continue}
 if(c==='/'&&b[k+1]==='/'){while(k<b.length&&b[k]!==NL)k++;continue}
 if('({['.includes(c))d++;else if(')}]'.includes(c))d--;
 if(c===','&&d===0){o.push(cur);cur='';continue}cur+=c}
 if(cur.trim())o.push(cur);return o.map(x=>x.trim()).filter(Boolean)}
function parseKeys(b){const m=new Map();for(const p of splitTop(b)){
 const mm=p.match(/^(?:async\s+)?([A-Za-z_$][\w$]*)\s*(:|\(|=|$)/);
 if(!mm)continue;let val=null;if(mm[2]===':')val=p.slice(p.indexOf(':')+1).trim();
 m.set(mm[1],{val,def:mm[2]==='='})}return m}
const imps={};
for(const m of app.matchAll(/import\s*\{([^}]*)\}\s*from\s*[\x22\x27](\.\/modules\/[^\x22\x27]+)[\x22\x27]/g))for(const n of m[1].split(','))imps[n.trim().split(/\s+as\s+/).pop()]=m[2];
const out=[];let bad=0,count=0;
const err=s=>{out.push('  !! '+s);bad++};
for(const m of app.matchAll(/(?:const|let)\s+(\w+)\s*=\s*(create[A-Z]\w*)\(\{/g)){
 const ctl=m[1],fn=m[2],st=m.index+m[0].length-1,en=balanced(app,st),file=imps[fn];
 count++;out.push('== '+fn+' ('+ctl+') -> '+(file||'?'));
 if(en<0){err('解析注入对象失败');continue}
 if(!file){err('找不到 import');continue}
 const inj=parseKeys(app.slice(st+1,en));
 const src=fs.readFileSync(path.join(web,file.replace('./','')),'utf8');
 const ps=src.indexOf('export function '+fn+'(');
 if(ps<0){err('模块里找不到 export function '+fn);continue}
 const bs=src.indexOf('{',ps),be=balanced(src,bs);
 const params=parseKeys(src.slice(bs+1,be));
 for(const k of inj.keys())if(!params.has(k))err('注入了 '+k+' 但模块没解构');
 for(const [k,v] of params)if(!inj.has(k)&&!v.def)err('模块需要 '+k+' 但主文件没注入');
 for(const [k,v] of inj){
  if(v.val&&v.val.startsWith('{')){
   const inner=parseKeys(v.val.slice(1,v.val.lastIndexOf('}')));
   const used=new Set();
   for(const u of src.matchAll(new RegExp('\\b'+k+'\\??\\.([A-Za-z_$][\\w$]*)','g')))used.add(u[1]);
   for(const u of used)if(!inner.has(u))err(k+'.'+u+' 模块用到但未注入');
  }
 }
 const ri=src.lastIndexOf(NL+'  return {');
 if(ri>=0){const rs=src.indexOf('{',ri),re=balanced(src,rs),rk=parseKeys(src.slice(rs+1,re));
  const used=new Set();
  for(const u of app.matchAll(new RegExp('\\b'+ctl+'\\.([A-Za-z_$][\\w$]*)','g')))used.add(u[1]);
  for(const u of used)if(!rk.has(u))err('主文件调用 '+ctl+'.'+u+' 但模块未导出');
  out.push('  注入键 '+inj.size+' / 解构 '+params.size+' / 导出 '+rk.size);
 }else out.push('  ?? 未找到 return {…}，跳过导出核对（注入键 '+inj.size+' / 解构 '+params.size+'）');
}
if(!count)err('app.js 里没有找到任何模块工厂');
console.log(out.join(NL));
console.log('模块工厂 '+count+' 个，问题 '+bad+' 个');
process.exit(bad?1:0);
