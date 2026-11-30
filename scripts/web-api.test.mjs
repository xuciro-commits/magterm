import assert from "node:assert/strict";
import {readFileSync} from "node:fs";
import test from "node:test";
import vm from "node:vm";

const source=readFileSync(new URL("../internal/gateway/web/app.js",import.meta.url),"utf8");
const start=source.indexOf("async function api(");
const end=source.indexOf("\n/* ==================== NAVIGATION",start);
assert.ok(start>=0&&end>start,"API helper source");

test("API helper serializes method and body; malformed call is not a daemon failure",async()=>{
  const requests=[];
  const c=vm.createContext({token:"fixture",me:{admin:true},fetch:async(path,opts)=>{
    const req=new Request("http://localhost"+path,opts);
    requests.push({method:req.method,body:await req.json()});
    return {ok:true,json:async()=>({enabled:true})};
  }});
  vm.runInContext(source.slice(start,end),c);
  await assert.rejects(c.api("/nodes/fixture/sudo",{method:"PUT",body:"{}"}),/API 调用格式错误/);
  assert.equal(requests.length,0);
  await c.api("/nodes/fixture/sudo","PUT",{enabled:true});
  assert.deepEqual(requests,[{method:"PUT",body:{enabled:true}}]);
});

test("console API call sites use positional method arguments",()=>{
  // Detect the accidental fetch-style object argument at its source.
  assert.doesNotMatch(source,/\bapi\(\s*[^,\n]+,\s*\{\s*method\s*:/);
});
