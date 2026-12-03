// One session-scoped request entry. Coalesce simultaneous observation GETs,
// not mutations or terminal byte streams. No completed response cache.
export function createAPI({getToken,onUnauthorized,fetcher=globalThis.fetch}){
  let generation=0, revision=0;
  const pending=new Map();
  const sharedReads=new Set(["/topology","/clients","/integrations/chatgpt","/integrations/local","/mcp-ingress","/ssh-hosts","/nearby","/capabilities","/skills","/mcp-servers","/runtime","/workspaces","/jobs","/human-asks","/human-gate","/collab/board","/web-console","/mobile-remote","/relay-settings","/embedded-relay","/update"]);
  async function api(path,method="GET",body){
    if(typeof method!=="string")throw new TypeError("API 调用格式错误：请使用 api(path, method, body)");
    const requestToken=getToken(), session=generation;
    const read=method==="GET"&&body===undefined;
    const share=read&&sharedReads.has(path.split("?")[0]);
    if(!read)revision++;
    const key=JSON.stringify([session,revision,path]);
    if(share&&pending.has(key))return pending.get(key);
    const request=(async()=>{
      let r;
      try{
        r=await fetcher("/api/v1"+path,{method,headers:{Authorization:"Bearer "+requestToken,"Content-Type":"application/json"},body:body===undefined?undefined:JSON.stringify(body)});
      }catch{throw new Error("服务请求失败："+path+"，请检查守护进程状态。");}
      const v=await r.json();
      if(!r.ok){
        if(r.status===401&&session===generation&&requestToken===getToken())onUnauthorized?.();
        const err=new Error(v.error||("HTTP "+r.status));err.status=r.status;throw err;
      }
      return v;
    })();
    if(share)pending.set(key,request);
    try{return await request;}finally{
      if(!read&&session===generation)revision++;
      if(pending.get(key)===request)pending.delete(key);
    }
  }
  api.reset=()=>{generation++;revision++;pending.clear();};
  api.stamp=()=>generation;
  api.revision=()=>revision;
  return api;
}
