import json, os, queue, shutil, subprocess, tempfile, threading, time, uuid
from pathlib import Path
# No model invocation. Requires an installed Codex CLI supporting app-server.
# This is a protocol probe, not a registered production resume adapter.
binary = shutil.which("codex")
if binary is None:
    raise SystemExit("codex CLI is not installed")
print(subprocess.check_output([binary, "--version"], text=True).strip())
# An isolated unauthenticated home: no user chat history, credentials,
# MCP configuration, project code or model turns are involved.
with tempfile.TemporaryDirectory(prefix="codex-wire-only-") as d:
 root=Path(d);home=root/"home";home.mkdir();ch=home/".codex";ch.mkdir();work=root/"work";work.mkdir()
 env={"HOME":str(home),"CODEX_HOME":str(ch),"PATH":"/opt/homebrew/bin:/usr/bin:/bin","LANG":"en_US.UTF-8"}
 p=subprocess.Popen([binary,"app-server","--listen","stdio://"],cwd=work,env=env,stdin=subprocess.PIPE,stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,text=True,bufsize=1)
 q=queue.Queue()
 def reader():
  for line in p.stdout:
   try:q.put(json.loads(line))
   except json.JSONDecodeError:pass
 threading.Thread(target=reader,daemon=True).start()
 seq=0
 def send(msg):
  p.stdin.write(json.dumps(msg,separators=(",",":"))+"\n");p.stdin.flush()
 def call(method,params):
  global seq
  seq+=1; rid=seq;send({"id":rid,"method":method,"params":params})
  end=time.monotonic()+8
  while time.monotonic()<end:
   obj=q.get(timeout=max(.01,end-time.monotonic()))
   if obj.get("id")==rid:return obj
  raise RuntimeError(method+" timeout")
 try:
  init=call("initialize",{"clientInfo":{"name":"magterm-probe","version":"0.0.1","title":"Magterm isolated protocol probe"}})
  assert "result" in init,init.get("error",{}).get("code")
  print("initialize: OK")
  send({"method":"initialized"})
  unknown=str(uuid.uuid4())
  for method in ["thread/read","thread/resume"]:
   out=call(method,{"threadId":unknown,**({"includeTurns":False} if method=="thread/read" else {})})
   assert "error" in out,method+" unexpectedly accepted unknown locator"
   print(method+" unknown UUID: rejected; code="+str(out["error"].get("code")))
  start=call("thread/start",{"cwd":str(work),"sandbox":"read-only","approvalPolicy":"never","ephemeral":True})
  if "error" in start:
   print("controlled ephemeral fixture: unavailable, code="+str(start["error"].get("code")))
  else:
   t=start["result"]["thread"];tid=t["id"]
   assert tid!=unknown
   read=call("thread/read",{"threadId":tid,"includeTurns":False})
   if "result" in read:
    obj=read["result"]["thread"];assert obj["id"]==tid;assert Path(obj["cwd"]).resolve()==work.resolve()
    print("controlled thread/read: exact identity and cwd; status="+str(obj.get("status",{}).get("type")))
   else:
    print("controlled ephemeral read: unsupported code="+str(read["error"].get("code")))
   print("fixture turn count="+str(len(t.get("turns",[]))))
  print("model turns=0; no authenticated host or production adapter tested")
 finally:
  p.terminate()
  try:p.wait(timeout=3)
  except subprocess.TimeoutExpired:p.kill();p.wait()
