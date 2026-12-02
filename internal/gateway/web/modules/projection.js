// Only remember the last painted projection, not a second authoritative store.
export const sameProjection=(a,b)=>JSON.stringify(a)===JSON.stringify(b);
export function createPaintGate(){
  const keys=new Map();
  return {
    changed(name,value){
      const next=JSON.stringify(value);
      if(keys.has(name)&&keys.get(name)===next)return false;
      keys.set(name,next);return true;
    },
    clear(){keys.clear();}
  };
}
// Observation timestamps are not part of device UI. Keep actual status,
// latency, identity and configuration changes visible.
export function deviceProjection(nodes){
  return nodes.map(({observed_at,...visible})=>visible);
}
// Preserve latest user selection even when asynchronous reads finish out of order.
export function createViewEpoch(){
  let generation=0;
  return {current:()=>generation,advance:()=>++generation,valid:stamp=>stamp===generation};
}
