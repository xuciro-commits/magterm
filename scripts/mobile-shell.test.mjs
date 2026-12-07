import assert from "node:assert/strict";
import {readFileSync} from "node:fs";
import vm from "node:vm";
import test from "node:test";

const source=readFileSync(new URL("../internal/gateway/web/sw.js",import.meta.url),"utf8");
function fixture(scope,revision="fixture-1"){
  const handlers=new Map(), stores=new Map(), fetches=[], messages=[];
  let servedRevision=revision, offline=false, skippedWaiting=0, inflight=0, maxInflight=0;
  const caches={
    async keys(){return [...stores.keys()]},
    async delete(k){return stores.delete(k)},
    async open(k){
      if(!stores.has(k))stores.set(k,new Map());
      const s=stores.get(k);
      return {async match(k){return s.get(k)?.clone()},async put(k,v){s.set(k,v.clone())},async keys(){return [...s.keys()]}};
    }
  };
  const self={
    registration:{scope},
    location:{href:new URL("sw.js",scope).href},
    async skipWaiting(){skippedWaiting++},
    clients:{
      async claim(){},
      async matchAll(){return [{postMessage:m=>messages.push(m)}]}
    },
    addEventListener:(k,v)=>handlers.set(k,v)
  };
  vm.runInNewContext(source,{self,URL,Response,caches,MOBILE_SHELL_REV:revision,fetch:async(url,opts={})=>{
    const reqUrl = typeof url === "string" ? url : url.url;
    fetches.push({url: reqUrl, opts});
    inflight++;
    if(inflight>maxInflight)maxInflight=inflight;
    try{
      await new Promise(r=>setImmediate(r));
      if(offline)throw new Error("offline");
      const isImg = /\.(jpg|png|svg|webp)$/i.test(reqUrl);
      return new Response(isImg ? "portrait-bytes" : "public-shell",{
        status: 200,
        headers:{
          "Content-Type": isImg ? "image/jpeg" : "application/javascript",
          "X-Magterm-Shell-Revision": servedRevision
        }
      });
    }finally{
      inflight--;
    }
  }});
  function event(kind){const pending=[];handlers.get(kind)({waitUntil:p=>pending.push(p)});return Promise.all(pending)}
  async function get(rel,method="GET",mode="cors"){
    let result;
    handlers.get("fetch")({request:{url:new URL(rel,scope).href,method,mode},respondWith:p=>result=p});
    return result?await result:null;
  }
  return {
    event,get,stores,fetches,messages,
    skippedWaiting:()=>skippedWaiting,
    maxInflight:()=>maxInflight,
    offline:()=>{offline=true},
    setRevision:r=>{servedRevision=r}
  };
}
for(const path of ["/m/","/m/in_fixture123/"]){
 test("mobile shell cache cannot capture business data or cross scopes: "+path,async()=>{
  const scope="https://fixture.invalid"+path,f=fixture(scope);
  await f.event("install");
  assert.ok(f.fetches.length>0);
  assert.ok(f.fetches.every(x=>x.opts.credentials==="omit" && x.opts.redirect==="error"));
  assert.ok(f.maxInflight()<=2,"install concurrency must stay <= 2 for relay warm slots");
  assert.equal(f.skippedWaiting(),1,"install must skipWaiting so installed PWAs self-upgrade");
  const foreign="magterm-mobile-shell-v5:https://fixture.invalid/m/in_other/:other";
  f.stores.set(foreign,new Map());f.stores.set("magterm-mobile-shell-v2",new Map());
  f.stores.set("magterm-mobile-shell-v3:"+scope+":legacy",new Map());
  f.stores.set("magterm-mobile-shell-v4:"+scope+":legacy4",new Map());
  f.stores.set("magterm-mobile-shell-v5:"+scope+":old",new Map());
  await f.event("activate");
  assert.ok(f.stores.has(foreign));
  assert.ok(!f.stores.has("magterm-mobile-shell-v2"));
  assert.ok(!f.stores.has("magterm-mobile-shell-v3:"+scope+":legacy"));
  assert.ok(!f.stores.has("magterm-mobile-shell-v4:"+scope+":legacy4"));
  assert.ok(!f.stores.has("magterm-mobile-shell-v5:"+scope+":old"));
  assert.deepEqual(JSON.parse(JSON.stringify(f.messages)),[{type:"MAGTERM_SHELL_ACTIVATED",rev:"fixture-1"}]);
  f.offline();
  assert.equal(await (await f.get("mobile.js")).text(),"public-shell");
  assert.equal(await (await f.get("icons/card-gemini-1.jpg")).text(),"portrait-bytes");
  // Installed Chrome/iOS PWA launches with ?b=mboot_... in navigate mode must hit cached HTML shell:
  assert.equal(await (await f.get("?b=mboot_abc123","GET","navigate")).text(),"public-shell");
  // Non-navigate or non-boot queries and all APIs stay strictly network-only:
  for(const u of ["api/status","api/status?lite=1&nodes=0","api/worker-calls?id=gemini%231","api/notice-wait","api/asks","api/issues","api/boot","api/pair","manifest.webmanifest?b=fixture","?p=fixture","?b=mboot_abc123","?b=not_a_boot_ticket","?b=mboot_abc123&extra=1","mobile.js?foo=1","/m/in_other/mobile.js","https://other.invalid/m/mobile.js","unknown.js"]){
    assert.equal(await f.get(u),null,u);
  }
  assert.equal(await f.get("?p=mp_123456","GET","navigate"),null);
  assert.equal(await f.get("?b=evil","GET","navigate"),null);
  assert.equal(await f.get("mobile.js","POST"),null);
  for(const [key,cache] of f.stores)for(const url of cache.keys()){
    assert.ok(!url.includes("/api/"),key);
  }
 });
}
test("inconsistent shell generation fails installation without a partial cache",async()=>{
 const f=fixture("https://fixture.invalid/m/in_fixture/");
 f.setRevision("different");
 await assert.rejects(f.event("install"),/revision unavailable/);
 assert.equal(f.stores.size,0);
 assert.equal(f.skippedWaiting(),0);
});
test("portrait images never return 503 broken-image when server shell revision advances",async()=>{
 const scope="https://fixture.invalid/m/in_fixture/";
 const f=fixture(scope,"rev-1");
 await f.event("install");
 const cacheKey=[...f.stores.keys()][0];
 f.stores.get(cacheKey).delete(new URL("icons/card-gemini-1.jpg",scope).href);
 f.setRevision("rev-2");
 const res=await f.get("icons/card-gemini-1.jpg");
 assert.equal(res.status,200);
 assert.equal(await res.text(),"portrait-bytes");
 const countBefore=f.fetches.length;
 f.offline();
 const resCached=await f.get("icons/card-gemini-1.jpg");
 assert.equal(resCached.status,200);
 assert.equal(await resCached.text(),"portrait-bytes");
 assert.equal(f.fetches.length,countBefore);
});
