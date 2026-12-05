import base64,hashlib,ipaddress,re,json,os,platform,select,signal,socket,ssl,struct,subprocess,sys,tempfile,threading,time,urllib.parse
IS_WIN=os.name=="nt"
OS_NAME="windows" if IS_WIN else sys.platform
try:
 import fcntl,pty,termios
 HAS_PTY=not IS_WIN
except ImportError:
 fcntl=pty=termios=None
 HAS_PTY=False

CFG=json.loads(CFG_JSON)
JOBS,LOCK={},threading.Lock()
REQUESTS,START_LOCK={},threading.Lock()
HOME=os.path.expanduser("~") or tempfile.gettempdir()
if IS_WIN:
 SHELL="powershell.exe"
else:
 SHELL=os.environ.get("SHELL") or ("/bin/sh" if os.path.exists("/bin/sh") else ((os.environ.get("PREFIX","")+"/bin/sh") if os.environ.get("PREFIX") else "/system/bin/sh"))
WIN_FLAGS=(getattr(subprocess,"CREATE_NO_WINDOW",0x08000000)|getattr(subprocess,"CREATE_NEW_PROCESS_GROUP",0x00000200)) if IS_WIN else 0

def kill_job_proc(proc,sig_name="SIGTERM"):
 if not proc or not proc.pid: return
 if IS_WIN:
  try: subprocess.run(["taskkill","/T","/F","/PID",str(proc.pid)],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,timeout=2,creationflags=getattr(subprocess,"CREATE_NO_WINDOW",0))
  except Exception:
   try: proc.kill()
   except Exception: pass
  return
 sig_val=getattr(signal,sig_name,signal.SIGTERM) if isinstance(sig_name,str) else sig_name
 try: os.killpg(proc.pid,sig_val)
 except Exception:
  try: proc.terminate()
  except Exception: pass

def dial_upgrade(url_str,path,proto,hdrs):
 u=urllib.parse.urlparse(url_str.split("#")[0])
 tls_on=u.scheme in ("https","wss")
 host,port=u.hostname,u.port or (443 if tls_on else 80)
 s=socket.create_connection((host,port),timeout=10)
 if tls_on:
  c=ssl.create_default_context()
  if "#" in url_str: c.check_hostname=False; c.verify_mode=ssl.CERT_NONE
  s=c.wrap_socket(s,server_hostname=host)
 req=f"GET {path} HTTP/1.1\r\nHost: {u.netloc}\r\nUpgrade: {proto}\r\nConnection: Upgrade\r\n"
 for k,v in hdrs.items(): req+=f"{k}: {v}\r\n"
 s.sendall((req+"\r\n").encode())
 buf=b""
 while b"\r\n\r\n" not in buf:
  ch=s.recv(1)
  if not ch: raise EOFError("closed")
  buf+=ch
 head,rest=buf.split(b"\r\n\r\n",1)
 if b" 101 " not in head.split(b"\r\n")[0]: raise RuntimeError(head.decode("utf-8","ignore"))
 s.settimeout(None)
 return s,rest

def make_e2ee_ctx():
 d=tempfile.mkdtemp(prefix="mt_")
 cert_p,key_p=os.path.join(d,"c.pem"),os.path.join(d,"k.pem")
 open(cert_p,"w").write(CFG["ec"]); open(key_p,"w").write(CFG["ek"])
 ctx=ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
 ctx.load_cert_chain(cert_p,key_p)
 ctx.load_verify_locations(cadata=CFG["cp"])
 ctx.verify_mode=ssl.CERT_REQUIRED
 os.remove(cert_p); os.remove(key_p); os.rmdir(d)
 return ctx

E2EE_CTX=make_e2ee_ctx()

class Job:
 def __init__(self,jid,persistent=False,use_pty=False,cwd=None):
  self.id,self.persistent,self.pty,self.state=jid,persistent,use_pty,"running"
  self.buf,self.cond,self.exit_code,self.proc,self.master=bytearray(),threading.Condition(),None,None,None
  self.cwd=cwd or HOME; self.timed_out=False; self.timer=None
 def append(self,data):
  with self.cond: self.buf.extend(data); self.cond.notify_all()
 def finish(self,code):
  with self.cond:
   if self.timer: self.timer.cancel()
   self.exit_code=code; self.state="timed_out" if self.timed_out else ("succeeded" if code==0 else "failed"); self.cond.notify_all()

def set_winsz(fd,rows,cols):
 if rows and cols and HAS_PTY:
  try: fcntl.ioctl(fd,termios.TIOCSWINSZ,struct.pack("HHHH",rows,cols,0,0))
  except Exception: pass

def exec_timeout(args,persistent):
 if persistent or args.get("no_timeout"): return 0
 n=args.get("timeout_s")
 if n is None: n=0 if args.get("background") or args.get("keep_stdin") else 600
 if isinstance(n,bool) or not isinstance(n,int) or not 0<=n<=9223372036: raise StartError("invalid timeout_s","none")
 return n

def launch_args(args,persistent):
 cwd=args.get("cwd") or HOME
 if cwd.startswith("~/") or cwd.startswith("~\\"): cwd=os.path.join(HOME,cwd[2:])
 elif cwd=="~": cwd=HOME
 use_pty=bool(args.get("pty",persistent)) and HAS_PTY
 env=args.get("env") or {}
 cmd=args.get("command") or ""
 argv=args.get("argv")
 if argv is None: argv=(["powershell.exe","-NoLogo","-NoProfile","-NonInteractive","-Command",cmd] if cmd else (["powershell.exe","-NoLogo","-NoProfile","-NoExit","-Command","-"] if persistent else None)) if IS_WIN else ([SHELL,"-lc",cmd] if cmd else ([SHELL,"-i"] if persistent else None))
 if not isinstance(argv,list) or not argv or not argv[0] or any(not isinstance(x,str) or "\0" in x for x in argv) or (cmd and args.get("argv") is not None): raise StartError("invalid command or argv","none")
 if not isinstance(env,dict) or any(not isinstance(k,str) or not isinstance(v,str) or "\0" in k or "\0" in v for k,v in env.items()): raise StartError("invalid env","none")
 inp=args.get("stdin") or ""
 if args.get("workspace") not in (None,"","remote"): raise StartError("workspace not found","none")
 if inp and args.get("stdin_base64"): raise StartError("choose stdin or stdin_base64","none")
 if args.get("stdin_base64"): inp=base64.b64decode(args["stdin_base64"],validate=True)
 else: inp=inp.encode()
 timeout=exec_timeout(args,persistent)
 fp=hashlib.sha256(json.dumps([persistent,use_pty,args.get("workspace") or "remote",cmd,args.get("argv"),cwd,argv,env,base64.b64encode(inp).decode(),bool(args.get("keep_stdin")),timeout,args.get("cols"),args.get("rows")],sort_keys=True,separators=(",",":")).encode()).hexdigest()
 return cwd,use_pty,env,argv,inp,timeout,fp

def start_job(args,persistent,launch,actor):
 jid=os.urandom(12).hex()
 cwd,use_pty,env,argv,inp,timeout,_=launch
 j=Job(jid,persistent,use_pty,cwd);j.actor=actor
 env={**os.environ,**env}
 if use_pty:
  m,sl=pty.openpty()
  set_winsz(m,args.get("rows") or 36,args.get("cols") or 120)
  try: p=subprocess.Popen(argv,stdin=sl,stdout=sl,stderr=sl,cwd=cwd,env=env,start_new_session=True)
  except (OSError,ValueError,TypeError) as e: os.close(sl); os.close(m); raise StartError(str(e),"none")
  os.close(sl); j.master=m; j.proc=p
  with LOCK: JOBS[jid]=j
  def rdr():
   while True:
    try:
     d=os.read(m,8192)
     if not d: break
     j.append(d)
    except OSError: break
   code=p.wait(); os.close(m); j.finish(code)
  threading.Thread(target=rdr,daemon=True).start()
 else:
  try: p=subprocess.Popen(argv,stdin=subprocess.PIPE,stdout=subprocess.PIPE,stderr=subprocess.STDOUT,cwd=cwd,env=env,**({"creationflags":WIN_FLAGS} if IS_WIN else {"start_new_session":True}))
  except (OSError,ValueError,TypeError) as e: raise StartError(str(e),"none")
  j.proc=p
  with LOCK: JOBS[jid]=j
  def rdr():
   while True:
    d=p.stdout.read1(8192)
    if not d: break
    j.append(d)
   j.finish(p.wait())
  threading.Thread(target=rdr,daemon=True).start()
  def feed():
   try:
    if inp: p.stdin.write(inp); p.stdin.flush()
    if not args.get("keep_stdin") and not persistent: p.stdin.close()
   except (BrokenPipeError,OSError,ValueError): pass
  if inp or (not args.get("keep_stdin") and not persistent): threading.Thread(target=feed,daemon=True).start()

 if timeout>0:
  deadline=time.monotonic()+timeout
  def expire():
   with j.cond:
    if j.state!="running" or p.poll() is not None: return
    left=deadline-time.monotonic()
    if left>0:
     j.timer=threading.Timer(min(left,86400),expire); j.timer.daemon=True; j.timer.start(); return
    j.timed_out=True
   kill_job_proc(p,"SIGKILL")
  with j.cond:
   if j.state=="running":
    j.timer=threading.Timer(min(timeout,86400),expire); j.timer.daemon=True; j.timer.start()
 return j

class StartError(Exception):
 def __init__(self,text,effect): super().__init__(text); self.effect=effect

def start_once(args,persistent=False,actor="owner"):
 rid=args.get("request_id")
 if rid is None: rid=""
 if not isinstance(rid,str): raise StartError("invalid request_id","none")
 rid=rid.strip()
 if len(rid.encode())>128 or any(ord(c)<32 or ord(c)==127 for c in rid): raise StartError("invalid request_id","none")
 rid=actor+"|"+rid if rid else ""
 try: launch=launch_args(args,persistent)
 except Exception as e: raise StartError(str(e),"none")
 fp=launch[-1]
 if not rid: return start_job(args,persistent,launch,actor)
 with START_LOCK:
  if rid in REQUESTS:
   old,j=REQUESTS[rid]
   if old!=fp: raise StartError("request_id reused with different launch intent","none")
   if j is None: raise StartError("previous launch result unknown; inspect jobs before retrying","unknown")
   return j
  REQUESTS[rid]=(fp,None)
  try: j=start_job(args,persistent,launch,actor)
  except StartError as e:
   if e.effect=="none": del REQUESTS[rid]
   raise
  REQUESTS[rid]=(fp,j)
  return j

def wait_budget(args,default):
 value=args.get("yield_ms")
 if value is None: value=args.get("wait_ms")
 if value is None: value=default
 try: value=int(value)
 except (ValueError,TypeError,OverflowError): raise StartError("invalid wait","none")
 if value<0: raise StartError("invalid wait","none")
 return min(value,15000)

def read_cursor(args):
 try: value=int(args.get("cursor") or 0)
 except (ValueError,TypeError,OverflowError): raise StartError("invalid cursor","none")
 if value<0 or value>9007199254740991: raise StartError("invalid cursor","none")
 return value

def wait_job(j,cursor,wait_ms,settle=0.0):
 end=time.monotonic()+(wait_ms/1000.0)
 with j.cond:
  while j.state=="running" and len(j.buf)<=cursor and time.monotonic()<end:
   j.cond.wait(timeout=max(0,end-time.monotonic()))
  if settle>0 and j.state=="running":
   quiet=min(end,time.monotonic()+settle)
   while j.state=="running" and time.monotonic()<quiet:
    prev=len(j.buf)
    j.cond.wait(timeout=max(0,quiet-time.monotonic()))
    if len(j.buf)>prev: quiet=min(end,time.monotonic()+0.05)
  cursor=min(cursor,len(j.buf))
  chunk=bytes(j.buf[cursor:cursor+262144])
  nxt=cursor+len(chunk)
  return j.state,j.exit_code,chunk,nxt,len(j.buf)>nxt
def handle_tool(tool,args,actor="owner",allow_pty=True):
 if not allow_pty and (args.get("pty") or (tool=="session" and (args.get("action") or "open")=="open" and args.get("pty",True))): raise StartError("PTY denied","none")
 if tool not in ("exec","session","io","jobs"): raise StartError("unknown tool","none")
 if tool=="exec":
  wms=0 if args.get("background") else wait_budget(args,15000)
  j=start_once(args,False,actor)
  end=time.monotonic()+(wms/1000.0)
  with j.cond:
   while j.state=="running" and time.monotonic()<end: j.cond.wait(timeout=max(0,end-time.monotonic()))
   raw=bytes(j.buf[:524288]); state,code,more=j.state,j.exit_code,len(j.buf)>len(raw)
  if state=="running":
   return {"text":f"state=running job={j.id} next_cursor={len(raw)} more={str(more).lower()}\n"+raw.decode("utf-8","replace")}
  return {"text":f"exit={code} state={state} job={j.id} next_cursor={len(raw)} more={str(more).lower()}\n"+raw.decode("utf-8","replace"), "is_error":state!="succeeded","process_exit":code,**({"effect":"unknown"} if state!="succeeded" else {})}
 if tool=="session":
  act=args.get("action") or "open"
  if act=="open":
   j=start_once(args,True,actor); time.sleep(0.05)
   return {"text":f"session={j.id} state={j.state}"}
  if act=="list":
   with LOCK: rows=[f"session={x.id} state={x.state}" for x in JOBS.values() if (actor=="owner" or x.actor==actor) and x.persistent and x.state=="running"]
   return {"text":"\n".join(rows) or "no active sessions"}
  with LOCK: j=JOBS.get(args.get("id") or "")
  if not j or (actor!="owner" and j.actor!=actor): return {"text":"session not found","is_error":True,"effect":"none"}
  if act=="resize":
   if j.master: set_winsz(j.master,args.get("rows") or 36,args.get("cols") or 120)
   return {"text":f"session={j.id} resized"}
  if act=="close":
   kill_job_proc(j.proc,"SIGTERM")
   return {"text":f"session={j.id} closed"}
  if act=="exec":
   budget=wait_budget(args,1500)
   cur=len(j.buf); cmd=(args.get("command") or "")+"\n"
   if j.master: os.write(j.master,cmd.encode())
   elif j.proc and j.proc.stdin:
    try: j.proc.stdin.write(cmd.encode()); j.proc.stdin.flush()
    except Exception: pass
   _,_,chunk,nxt,_=wait_job(j,cur,budget,0.08)
   return {"text":f"session={j.id} next_cursor={nxt}\n"+chunk.decode("utf-8","replace")}
 if tool=="io":
  with LOCK: j=JOBS.get(args.get("id") or "")
  if not j or (actor!="owner" and j.actor!=actor): return {"text":"job not found","is_error":True,"effect":"none"}
  if args.get("stream")=="status":
   if args.get("cursor") is not None or any(args.get(k) for k in ("encoding","stdin","stdin_base64","eof","signal")): raise StartError("io stream=status is read-only; omit cursor, encoding, stdin and signal","none")
   end=time.monotonic()+wait_budget(args,0)/1000.0
   with j.cond:
    while j.state=="running" and time.monotonic()<end: j.cond.wait(timeout=max(0,end-time.monotonic()))
    state,code=j.state,j.exit_code
   exitpart=f" exit={code}" if code is not None else ""
   return {"text":f"state={state}{exitpart} id={j.id} output=not_read","effect":"none","process_exit":code}
  cur=read_cursor(args); budget=wait_budget(args,2000)
  sig=args.get("signal")
  if sig:
   kill_job_proc(j.proc,sig)
  inp=args.get("stdin")
  if args.get("stdin_base64"): inp=base64.b64decode(args["stdin_base64"])
  elif inp is not None: inp=inp.encode()
  if inp:
   if j.master: os.write(j.master,inp)
   elif j.proc.stdin: j.proc.stdin.write(inp); j.proc.stdin.flush()
  if args.get("eof") and not j.master and j.proc.stdin: j.proc.stdin.close()
  st,ec,chunk,nxt,more=wait_job(j,cur,budget)
  cur=nxt-len(chunk)
  return {"text":f"state={st} exit={ec} cursor={cur} next_cursor={nxt} more={str(more).lower()}\n"+chunk.decode("utf-8","replace"),"process_exit":ec}
 if tool=="jobs":
  state=str(args.get("state") or "").strip().lower()
  if state not in ("","*","all","active","starting","running","waiting_for_human","succeeded","failed","cancelled","timed_out","lost","interrupted"): raise StartError("invalid jobs state","none")
  limit=args.get("limit") or 30
  if not isinstance(limit,int) or not 1<=limit<=100: limit=30
  with LOCK:
   rows=[f"id={x.id} state={x.state} persistent={x.persistent}" for x in reversed(list(JOBS.values())) if (actor=="owner" or x.actor==actor) and (state in ("","*","all") or state==x.state or state=="active" and x.state in ("starting","running","waiting_for_human"))][:limit]
  return {"text":"\n".join(rows) or "no matching jobs"}
 return {"text":"ok"}

def bridge_sock(raw,rest):
 if not isinstance(raw,ssl.SSLSocket) and not rest: return raw
 a,b=socket.socketpair()
 if rest: b.sendall(rest)
 def pump(src,dst,close_wr):
  try:
   while True:
    d=src.recv(16384)
    if not d: break
    dst.sendall(d)
  except Exception: pass
  finally:
   try:
    if close_wr: dst.shutdown(socket.SHUT_WR)
    else: dst.close()
   except Exception: pass
 threading.Thread(target=pump,args=(raw,b,True),daemon=True).start()
 threading.Thread(target=pump,args=(b,raw,False),daemon=True).start()
 return a

def serve_stream(sid):
 try:
  raw,rest=dial_upgrade(CFG["gw"],"/v2/bridge","magpiper-bridge",{"X-Magterm-Role":"endpoint","X-Magterm-Stream":sid,"X-Magpiper-Role":"endpoint","X-Magpiper-Stream":sid})
  serve_http(E2EE_CTX.wrap_socket(bridge_sock(raw,rest),server_side=True))
 except Exception: pass

def serve_http(ss):
 try:
  if "fp_"+hashlib.sha256(ss.getpeercert(True)).hexdigest()!=CFG["cf"]: ss.close(); return
  buf=b""
  while b"\r\n\r\n" not in buf:
   d=ss.recv(8192)
   if not d: ss.close(); return
   buf+=d
  head,body=buf.split(b"\r\n\r\n",1)
  lines=head.decode("utf-8","ignore").split("\r\n")
  _,path,_=lines[0].split(" ",2)
  clen=0
  for ln in lines[1:]:
   if ln.lower().startswith("content-length:"): clen=int(ln.split(":",1)[1].strip())
  while len(body)<clen:
   d=ss.recv(8192)
   if not d: return
   body+=d
  path,_,query=path.partition("?")
  if path.startswith("/api/v1/preview-stream/"):
   if query: ss.sendall(b"HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n");return
   part=path.rsplit("/",1)[1]
   if not part.isdecimal() or not 1<=int(part)<=65535 or not any(x.lower().strip()=="upgrade: magterm-port" for x in lines[1:]): return
   try: target=socket.create_connection(("127.0.0.1",int(part)),timeout=5)
   except OSError:
    ss.sendall(b"HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
    return
   try:
    ss.settimeout(None);target.settimeout(None)
    ss.sendall(b"HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: magterm-port\r\n\r\n")
    if body[clen:]: target.sendall(body[clen:])
    def pump_target():
     try:
      while True:
       d=target.recv(32768)
       if not d: break
       ss.sendall(d)
     except OSError: pass
     finally:
      try: ss.shutdown(socket.SHUT_RDWR)
      except OSError: pass
    thread=threading.Thread(target=pump_target,daemon=True);thread.start()
    try:
     while True:
      d=ss.recv(32768)
      if not d: break
      target.sendall(d)
    except OSError: pass
    finally:
     try: target.shutdown(socket.SHUT_RDWR)
     except OSError: pass
     target.close();thread.join(timeout=1)
   finally: target.close()
   return
  if path=="/api/v1/runtime":
   out={"hostname":platform.node(),"os":OS_NAME,"arch":platform.machine(),"cpus":os.cpu_count() or 1,"shell":SHELL,"version":"py-agent","max_active":32}
  elif path=="/api/v1/workspaces":
   out=[{"name":"remote","root":HOME}]
  elif path.startswith("/api/v1/tools/") or path.startswith("/api/v1/delegated-tools/"):
   try: args=json.loads(body[:clen].decode() or "{}")
   except Exception: out={"text":"invalid request","is_error":True,"effect":"none"}
   else:
    try:
     actor="owner";allow_pty=True
     if path.startswith("/api/v1/delegated-tools/"):
      headers={k.strip().lower():v.strip() for k,v in (line.split(":",1) for line in lines[1:] if ":" in line)}
      actor=headers.get("x-magterm-execution-actor","");flag=headers.get("x-magterm-execution-pty","")
      if len(actor)!=73 or not actor.startswith("delegate-") or any(c not in "0123456789abcdef" for c in actor[9:]) or flag not in ("0","1"): raise StartError("invalid execution delegation","none")
      allow_pty=flag=="1"
     out=handle_tool(path.rsplit("/",1)[1],args,actor,allow_pty)
    except StartError as e: out={"text":str(e),"is_error":True,"effect":e.effect}
    except Exception as e: out={"text":str(e),"is_error":True,"effect":"unknown"}
  else: out={"status":"ok"}
  payload=json.dumps(out).encode()
  ss.sendall(b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nConnection: close\r\nContent-Length: "+str(len(payload)).encode()+b"\r\n\r\n"+payload)
 except Exception: pass
 finally:
  ss.close()


def private_address(a):
 try:
  ip=ipaddress.IPv4Address(a)
  return any(ip in ipaddress.IPv4Network(n) for n in ("10.0.0.0/8","172.16.0.0/12","192.168.0.0/16","100.64.0.0/10"))
 except ValueError: return False

def local_addresses():
 ips=set()
 # UDP connect only chooses a local route; no datagram is sent.
 try:
  with socket.socket(socket.AF_INET,socket.SOCK_DGRAM) as s:
   s.connect(("192.0.2.1",9)); ips.add(s.getsockname()[0])
 except OSError: pass
 # System-provided interface tools include VPN addresses; no install is required.
 if IS_WIN:
  try:
   out=subprocess.check_output(["ipconfig"],stderr=subprocess.DEVNULL,timeout=2,creationflags=getattr(subprocess,"CREATE_NO_WINDOW",0)).decode("utf-8","replace")
   ips.update(re.findall(r"IPv4[^:\r\n]*:\s*(\d+\.\d+\.\d+\.\d+)",out))
  except (OSError,subprocess.SubprocessError): pass
 else:
  for cmd in (["ifconfig"],["ip","-4","addr"]):
   try:
    out=subprocess.check_output(cmd,stderr=subprocess.DEVNULL,timeout=2).decode("utf-8","replace")
    ips.update(re.findall(r"\binet (\d+\.\d+\.\d+\.\d+)",out))
   except (OSError,subprocess.SubprocessError): pass
 return sorted(a for a in ips if private_address(a))

# Legacy-unicast DNS-SD for a known enrolled identity only. The query
# carries no credential; the signed address hint is still pinned by the
# controller before mTLS. No third-party modules or multicast authority.
def nearby_question(node):
 labels=(node+"._magterm._tcp.local").encode().split(b".")
 return b"".join(bytes([len(p)])+p for p in labels)+b"\0"+struct.pack("!HH",16,1)

def nearby_response(query,candidates):
 question=nearby_question(CFG["id"])
 if len(query)!=12+len(question) or query[2:12]!=b"\0\0\0\1\0\0\0\0\0\0" or query[12:]!=question: return None
 raw=json.dumps(candidates,separators=(",",":")).encode()
 txt=b""
 for j,i in enumerate(range(0,len(raw),230)):
  item=("c"+str(j)+"=").encode()+raw[i:i+230]
  txt+=bytes([len(item)])+item
 answer=query[:2]+struct.pack("!HHHHH",0x8400,1,1,0,0)+question+b"\xc0\x0c"+struct.pack("!HHIH",16,1,5,len(txt))+txt
 return answer if len(answer)<=1400 else None

def signed_hint(addresses):
 payload=("mt-direct-v1\n"+CFG["id"]+"\n"+"\n".join(addresses)).encode()
 # Python ssl has no signing API. OpenSSL is optional; failure leaves
 # the old relay path available and does not open an unverified listener.
 kd=tempfile.mkdtemp(prefix="mtk_"); kp=os.path.join(kd,"k.pem")
 try:
  with open(kp,"w") as kf: kf.write(CFG["ek"])
  sig=subprocess.check_output(["openssl","dgst","-sha256","-sign",kp],input=payload,stderr=subprocess.DEVNULL,timeout=3,**({"creationflags":getattr(subprocess,"CREATE_NO_WINDOW",0)} if IS_WIN else {}))
 finally:
  try: os.remove(kp); os.rmdir(kd)
  except OSError: pass
 return {"addresses":addresses,"cert":base64.b64encode(ssl.PEM_cert_to_DER_cert(CFG["ec"])).decode(),"signature":sig.hex()}

class DirectListener:
 def __init__(self):
  self.ln=None; self.active=set(); self.lock=threading.Lock(); self.closed=False; self.candidates=None; self.nearby=None
  try:
   self.ln=socket.socket(socket.AF_INET,socket.SOCK_STREAM)
   self.ln.bind(("0.0.0.0",0)); self.ln.listen(32); self.ln.settimeout(1)
   addresses=[a+":"+str(self.ln.getsockname()[1]) for a in local_addresses()][:16]
   if not addresses: self.close(); return
   self.candidates=signed_hint(addresses)
   if os.environ.get("MAGTERM_NEARBY",CFG.get("nearby","0"))=="1":
    threading.Thread(target=self.advertise,daemon=True).start()
   threading.Thread(target=self.accept,daemon=True).start()
  except Exception: self.close()
 def advertise(self):
  group=socket.inet_aton("224.0.0.251")
  sock=None
  try:
   sock=socket.socket(socket.AF_INET,socket.SOCK_DGRAM)
   sock.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEADDR,1)
   if hasattr(socket,"SO_REUSEPORT"): sock.setsockopt(socket.SOL_SOCKET,socket.SO_REUSEPORT,1)
   sock.bind(("",5353));sock.settimeout(.5)
   with self.lock:
    if self.closed:return
    self.nearby=sock
   joined=set();hint=self.candidates;refresh=0;port=self.ln.getsockname()[1]
   while not self.closed:
    now=time.monotonic()
    if now>=refresh:
     refresh=now+2
     ips=set(local_addresses())
     for a in joined-ips:
      try:sock.setsockopt(socket.IPPROTO_IP,socket.IP_DROP_MEMBERSHIP,group+socket.inet_aton(a))
      except OSError:pass
      joined.discard(a)
     for a in ips-joined:
      try:sock.setsockopt(socket.IPPROTO_IP,socket.IP_ADD_MEMBERSHIP,group+socket.inet_aton(a));joined.add(a)
      except OSError:pass
     addresses=sorted(a+":"+str(port) for a in joined)[:16]
     if not addresses:hint=None
     elif not hint or hint["addresses"]!=addresses:hint=signed_hint(addresses)
    try:data,src=sock.recvfrom(1401)
    except socket.timeout:continue
    if src[1]==5353 or not private_address(src[0]) or not hint:continue
    answer=nearby_response(data,hint)
    if answer and not self.closed:sock.sendto(answer,src)
  except (OSError,subprocess.SubprocessError,ValueError):pass
  finally:
   if sock:sock.close()
 def accept(self):
  while not self.closed:
   try: raw,_=self.ln.accept()
   except socket.timeout: continue
   except OSError: break
   with self.lock:
    if self.closed or len(self.active)>=32: raw.close(); continue
    self.active.add(raw)
   threading.Thread(target=self.serve,args=(raw,),daemon=True).start()
 def serve(self,raw):
  ss=None
  try:
   raw.settimeout(3)
   ss=E2EE_CTX.wrap_socket(raw,server_side=True)
   with self.lock:
    self.active.discard(raw)
    if self.closed: return
    self.active.add(ss)
   ss.settimeout(35)
   serve_http(ss)
  except Exception: pass
  finally:
   with self.lock:
    self.active.discard(raw)
    if ss: self.active.discard(ss)
   if ss: ss.close()
   raw.close()
 def close(self):
  with self.lock:
   self.closed=True
   if self.ln: self.ln.close()
   if self.nearby: self.nearby.close()
   for s in self.active:
    try: s.shutdown(socket.SHUT_RDWR)
    except OSError: pass
    s.close()


while True:
 direct=None; stop=None; s=None; f=None
 try:
  compat=bool(CFG.get("ep"))
  rs,rest=dial_upgrade(CFG["gw"],"/v2/agent","magpiper-agent" if compat else "magterm-agent",{})
  s=bridge_sock(rs,rest); rest=b""
  s.settimeout(65); f=s.makefile("rb")
  if not compat: _ch=json.loads(rest.split(b"\n",1)[0] if b"\n" in rest else f.readline())
  reg={"node_id":CFG["id"],"name":CFG["n"],"hostname":platform.node(),"os":OS_NAME,"arch":platform.machine(),"ep_pub":CFG.get("ep",""),"ticket":CFG["t"],"proof_sig":CFG["k"]}
  direct=DirectListener()
  if direct.candidates: reg["candidates"]=direct.candidates
  s.sendall((json.dumps(reg)+"\n").encode())
  ack=json.loads((rest.split(b"\n",1)[0] if (compat and b"\n" in rest) else f.readline()))
  if ack.get("error"): os._exit(1)
  stop=threading.Event()
  def hb():
   while not stop.wait(20):
    try: s.sendall((json.dumps({"type":"ping"})+"\n").encode())
    except Exception: break
  threading.Thread(target=hb,daemon=True).start()
  while True:
   ln=f.readline()
   if not ln: break
   m=json.loads(ln)
   if m.get("type")=="revoke": stop.set(); s.close(); os._exit(0)
   if m.get("type")=="open_stream": threading.Thread(target=serve_stream,args=(m["stream_id"],),daemon=True).start()
 except Exception: pass
 finally:
  if stop: stop.set()
  if direct: direct.close()
  if f: f.close()
  if s: s.close()
 time.sleep(2)
