// Shared incremental SSE decoder for the console and job streams.
// Frames may span chunks; bound incomplete frames, not entire responses.
export async function* eventFrames(body,signal,maxFrame=1048576){
  const reader=body.getReader(), decoder=new TextDecoder();
  let buffer="";
  try{
    for(;;){
      const {value,done}=await reader.read();
      if(signal?.aborted||done)return;
      buffer+=decoder.decode(value,{stream:true});
      let index;
      while((index=buffer.indexOf("\n\n"))>=0){
        if(index>maxFrame)throw Error("oversized event frame");
        const frame=buffer.slice(0,index);buffer=buffer.slice(index+2);
        let event="message";const lines=[];
        for(const line of frame.split("\n")){
          if(line.startsWith("event:"))event=line.slice(6).trim();
          if(line.startsWith("data:"))lines.push(line.slice(5).replace(/^ /,""));
        }
        if(lines.length)yield {event,data:lines.join("\n")};
        if(signal?.aborted)return;
      }
      if(buffer.length>maxFrame)throw Error("oversized event frame");
    }
  }finally{
    try{await reader.cancel();}catch{}
    reader.releaseLock();
  }
}
