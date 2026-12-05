import hashlib, json, os, pathlib, tempfile, subprocess, difflib, shlex, time, statistics, random, secrets, threading, concurrent.futures, sys
from collections import defaultdict
from dataclasses import dataclass
P=pathlib.Path
MODES=("shell","replace","patch","hashline","snapshot")
def wire(x): return len(json.dumps(x,ensure_ascii=False,separators=(",",":")).encode("utf-8"))
def sha(b): return hashlib.sha256(b).hexdigest()
def lh(b): return hashlib.blake2b(b,digest_size=2).hexdigest()[:3]
def text(b): return b.decode("utf-8")
def bs(s): return s.encode("utf-8")
def lines(b): return b.splitlines(keepends=True)
@dataclass(frozen=True)
class E:
    path:str
    lo:int
    hi:int
    new:bytes
def fixture():
    g=["package demo\n","\n",'import "fmt"\n',"\n"]
    for name in "ABC":
        g += [f"func dup{name}() error {{\n",f"\t// duplicate {name}\n","\treturn nil\n","}\n","\n"]
    g += ['func quote(s string) string {\n','\treturn fmt.Sprintf("line1\\nline2\\t%q", s)\n','}\n','\n']
    g += ['func legacy() int {\n']+[f"\t_ = {i} // legacy\n" for i in range(38)]+['}\n','\n']
    g += [f"// filler {i}\n" for i in range(1500-len(g)-1)]
    g += ['func tail() string { return "tail" }\n']
    return {"server.go":bs("".join(g)),
        "index.html":b'<div id="app">\n  <div id="list"></div>\n</div>\n',
        "board.js":b'export function render(items) {\n  const out = items.slice(0, 12);\n  return out;\n}\n',
        "style.css":b'.list { max-height: 300px; overflow-y: auto; }\n',
        "board.test.mjs":b"import assert from 'node:assert/strict';\nassert.equal(1, 1);\n",
        "win.txt":"first\r\n中间行\r\nlast".encode()}
F=fixture()
G=lines(F["server.go"])
find=lambda b:G.index(b)+1
B=find(b"\t// duplicate B\n")+1
Q=find(b'\treturn fmt.Sprintf("line1\\nline2\\t%q", s)\n')
L=find(b"func legacy() int {\n")
SCENARIOS={
 "01_small":[[E("board.js",2,2,b"  const out = items;\n")]],
 "02_escaping":[[E("server.go",Q,Q,b'\treturn fmt.Sprintf("v2\\nline2\\t%q", s)\n')]],
 "03_large_1500":[[E("server.go",800,800,b"// updated line 800\n")]],
 "04_three_hunks":[[E("server.go",3,3,b'import (\n\t"errors"\n\t"fmt"\n)\n'),E("server.go",B,B,b'\treturn errors.New("b")\n'),E("server.go",1500,1500,b'func tail() string { return "v2" }\n')]],
 "05_four_files":[[E("index.html",2,2,b'  <div id="tabs"></div>\n  <div id="list"></div>\n'),E("board.js",2,2,b"  const out = items;\n"),E("style.css",1,1,b".list { max-height: 640px; overflow-y: auto; }\n"),E("board.test.mjs",2,2,b"assert.equal(2, 2);\n")]],
 "06_duplicate":[[E("server.go",B,B,b'\treturn fmt.Errorf("only B")\n')]],
 "07_head_tail":[[E("server.go",3,3,b'import (\n\t"fmt"\n\t"strings"\n)\n'),E("server.go",1500,1500,G[-1]+b'func extra() string { return strings.TrimSpace("x") }\n')]],
 "08_delete_40":[[E("server.go",L,L+39,b"")]],
 "09_five_turns":[[E("board.js",2,2,bs(f"  const out = items.slice(0, {20+i*10});\n"))] for i in range(5)],
 "10_CRLF_EOF":[[E("win.txt",2,2,"更新\r\n".encode()),E("win.txt",3,3,b"new-last")]],
}
assert len(G)==1500 and L+39<=len(G)
def groups(edits):
    d=defaultdict(list)
    for e in edits:d[e.path].append(e)
    return d
def target(orig,edits):
    # Independent line-splice oracle. Verify every file including untouched ones.
    out=dict(orig)
    for path,es in groups(edits).items():
        src=lines(orig[path]); result=[]; pos=0
        for e in sorted(es,key=lambda e:e.lo):
            assert pos<=e.lo-1<=e.hi<=len(src)
            result += src[pos:e.lo-1]; result.append(e.new); pos=e.hi
        result+=src[pos:];out[path]=b"".join(result)
    return out
def ranges(src,es):
    n=len(lines(src)); out=[]
    for e in sorted(es,key=lambda e:e.lo):
        lo=max(1,e.lo-3); hi=min(n,e.hi+3)
        if out and lo<=out[-1][1]+1:out[-1][1]=max(out[-1][1],hi)
        else:out.append([lo,hi])
    return out
def atomic_write(p,b):
    fd,tmp=tempfile.mkstemp(prefix=".edit-",dir=p.parent)
    try:
        with os.fdopen(fd,"wb") as f:f.write(b)
        os.chmod(tmp,p.stat().st_mode & 0o777)
        os.replace(tmp,p)
    finally:
        if os.path.exists(tmp):os.unlink(tmp)
class Lab:
    def __init__(self,root):
        self.root=root.resolve();self.refs={};self.lock=threading.Lock()
    def path(self,name):
        rel=P(name)
        if rel.is_absolute() or ".." in rel.parts:raise ValueError("scope")
        p=self.root
        for part in rel.parts:
            p=p/part
            if p.is_symlink():raise ValueError("symlink")
        if not p.is_file():raise ValueError("not_regular_file")
        return p
    def ref(self,path,b):
        while True:
            r=secrets.token_urlsafe(9)
            if r not in self.refs:break
        self.refs[r]=(path,sha(b))
        return r
    def read(self,req,mode):
        out=[];observed={}
        for f in req["files"]:
            name=f["path"];raw=self.path(name).read_bytes(); ls=lines(raw); visible={}
            result={"path":name,"total":len(ls),"ranges":[]}
            for lo,hi in f["ranges"]:
                view=[]
                for i in range(lo,hi+1):
                    v=ls[i-1];visible[i]=v
                    prefix=f"{i}:{lh(v)}|" if mode=="hashline" else f"{i}|"
                    view.append(prefix+text(v))
                result["ranges"].append({"start":lo,"text":"".join(view)})
            if mode=="hashline":result["file_sha256"]=sha(raw)
            if mode=="snapshot":result["ref"]=self.ref(name,raw)
            out.append(result);observed[name]=(result,visible)
        return {"files":out},observed
    def strong(self,req,mode,after_precheck=None,before_write=None,after_check=None):
        with self.lock:
            staged=[];committed=[]
            try:
                seen=set()
                for f in req["files"]:
                    if mode=="snapshot":
                        name,version=self.refs[f["ref"]]
                    else:name,version=f["path"],f["file_sha256"]
                    if name in seen:raise ValueError("duplicate_path")
                    seen.add(name)
                    p=self.path(name);raw=p.read_bytes()
                    if sha(raw)!=version:raise ValueError("stale:"+name)
                    ls=lines(raw);src=list(ls);pos=len(ls)+1
                    parsed=[]
                    for e in f["edits"]:
                        if mode=="hashline":
                            lo,h1=e["start"].split(":");hi,h2=e["end"].split(":");lo=int(lo);hi=int(hi)
                            if not 1<=lo<=hi<=len(ls):raise ValueError("range")
                            if lh(ls[lo-1])!=h1 or lh(ls[hi-1])!=h2:raise ValueError("anchor")
                        else:lo,hi=e["lines"]
                        if not 1<=lo<=hi<=len(ls):raise ValueError("range")
                        parsed.append((lo,hi,bs(e["replace"])))
                    for lo,hi,new in sorted(parsed,reverse=True):
                        if hi>=pos:raise ValueError("overlap")
                        pos=lo;src[lo-1:hi]=[new]
                    staged.append((name,p,version,b"".join(src)))
                if after_precheck:after_precheck()
                for i,(name,p,version,new) in enumerate(staged):
                    if before_write:before_write(i)
                    if sha(p.read_bytes())!=version:raise ValueError("stale_commit:"+name)
                    if after_check:after_check(i)
                    atomic_write(p,new);committed.append(name)
                reply={"ok":True,"changed":committed}
                if mode=="snapshot":reply["refs"]={n:self.ref(n,new) for n,_,_,new in staged}
                else:reply["versions"]={n:sha(new) for n,_,_,new in staged}
                return reply
            except (ValueError,KeyError,OSError) as e:
                return {"ok":False,"error":str(e),"committed":committed,
                        "pending":[n for n,_,_,_ in staged if n not in committed]}
def exact_pairs(obs,es,orig):
    # Old string comes from observed range; disambiguate with smallest
    # surrounding observed context. Oracle's uniqueness check is deterministic.
    pairs=[]
    for e in es:
        _,v=obs[e.path]
        lo,hi=e.lo,e.hi
        while True:
            old=b"".join(v[i] for i in range(lo,hi+1))
            if orig[e.path].count(old)==1:break
            if lo-1 in v:lo-=1
            elif hi+1 in v:hi+=1
            else:raise ValueError("not enough observed context")
        new=b"".join(v[i] for i in range(lo,e.lo))+e.new+b"".join(v[i] for i in range(e.hi+1,hi+1))
        pairs.append((e.path,old,new))
    return pairs
def patch_text(orig,want,es):
    out=[]
    for name in groups(es):
        d=difflib.diff_bytes(difflib.unified_diff,lines(orig[name]),lines(want[name]),fromfile=bs("a/"+name),tofile=bs("b/"+name),n=3)
        for line in d:
            if line.endswith(b"\n"):out.append(line)
            else:out.extend([line+b"\n",b"\\ No newline at end of file\n"])
    return text(b"".join(out))
def make_strong(obs,es,mode):
    req={"op":"apply","files":[]}
    for path,eds in groups(es).items():
        row,v=obs[path]
        f=({"path":path,"file_sha256":row["file_sha256"]} if mode=="hashline" else {"ref":row["ref"]})
        f["edits"]=[]
        for e in eds:
            loc={"start":f"{e.lo}:{lh(v[e.lo])}","end":f"{e.hi}:{lh(v[e.hi])}"} if mode=="hashline" else {"lines":[e.lo,e.hi]}
            loc["replace"]=text(e.new);f["edits"].append(loc)
        req["files"].append(f)
    return req
def shell_command(pairs):
    # Real Python baseline, unique exact matching and preflight all files.
    # Same old/new pairs as the exact-replace group. For one edit use shortest
    # ordinary script, for a batch validate in memory before writing.
    if len(pairs)==1:
        name,o,n=pairs[0]
        code=f"from pathlib import Path\np=Path({name!r});b=p.read_bytes();o={o!r};assert b.count(o)==1;p.write_bytes(b.replace(o,{n!r},1))"
    else:
        code="from pathlib import Path\ns={}\nfor f,o,n in "+repr(pairs)+":\n p=Path(f); b=s[p] if p in s else p.read_bytes(); assert b.count(o)==1; s[p]=b.replace(o,n,1)\nfor p,b in s.items(): p.write_bytes(b)"
    return "python3 -c "+shlex.quote(code)
def call_shell(root,req,paths):
    run=subprocess.run(["/bin/sh","-c",req["command"]],cwd=root,capture_output=True)
    return {"ok":run.returncode==0,"exit":run.returncode,"changed":paths if run.returncode==0 else [],"stdout":text(run.stdout),"stderr":text(run.stderr)}
def call_patch(root,req,paths):
    run=subprocess.run(["git","apply","--whitespace=nowarn","-"],cwd=root,input=bs(req["patch"]),capture_output=True)
    return {"ok":run.returncode==0,"exit":run.returncode,"changed":paths if run.returncode==0 else [],"stdout":text(run.stdout),"stderr":text(run.stderr)}
def call_replace(lab,req):
    p=lab.path(req["file_path"]); b=p.read_bytes();o=bs(req["old_string"]);n=bs(req["new_string"])
    if b.count(o)!=1:return {"ok":False,"error":"nonunique"}
    atomic_write(p,b.replace(o,n,1));return {"ok":True,"changed":[req["file_path"]]}
class Metric:
    def __init__(self):self.calls=0;self.req=0;self.res=0;self.apply_req=0;self.read_res=0;self.apply_ms=0
    def record(self,phase,req,res):
        self.calls+=1;self.req+=wire(req);self.res+=wire(res)
        if phase=="apply":self.apply_req+=wire(req)
        if phase=="read":self.read_res+=wire(res)
def run_one(base,scenario,mode):
    steps=SCENARIOS[scenario]
    with tempfile.TemporaryDirectory(dir=base,prefix="case-") as td:
        root=P(td); lab=Lab(root)
        for path,b in F.items():(root/path).write_bytes(b)
        orig=dict(F);m=Metric(); start=time.perf_counter()
        for edits in steps:
            g=groups(edits);paths=list(g);want=target(orig,edits)
            req={"op":"read","files":[{"path":p,"ranges":ranges(orig[p],es)} for p,es in g.items()]}
            res,obs=lab.read(req,mode);m.record("read",req,res)
            pairs=exact_pairs(obs,edits,orig) if mode in ("shell","replace") else None
            t0=time.perf_counter()
            if mode=="shell":
                req={"op":"exec","command":shell_command(pairs)};res=call_shell(root,req,paths);m.record("apply",req,res);assert res["ok"],res
            elif mode=="replace":
                for name,o,n in pairs:
                    req={"op":"replace","file_path":name,"old_string":text(o),"new_string":text(n)}
                    res=call_replace(lab,req);m.record("apply",req,res);assert res["ok"],res
            elif mode=="patch":
                req={"op":"apply_patch","patch":patch_text(orig,want,edits)}
                res=call_patch(root,req,paths);m.record("apply",req,res);assert res["ok"],res
            else:
                req=make_strong(obs,edits,mode);res=lab.strong(req,mode);m.record("apply",req,res);assert res["ok"],res
            m.apply_ms+=(time.perf_counter()-t0)*1000
            req={"op":"verify","files":paths}
            res={"files":[{"path":p,"sha256":sha((root/p).read_bytes())} for p in paths]}
            m.record("verify",req,res)
            actual={p:(root/p).read_bytes() for p in orig}
            assert actual==want, (scenario,mode,[(p,sha(actual[p]),sha(want[p])) for p in orig if actual[p]!=want[p]])
            orig=want
        return dict(calls=m.calls,req=m.req,res=m.res,total=m.req+m.res,apply_req=m.apply_req,read_res=m.read_res,ms=(time.perf_counter()-start)*1000,apply_ms=m.apply_ms)
def safety(base):
    out=[]
    for mode in ("hashline","snapshot"):
        with tempfile.TemporaryDirectory(dir=base,prefix="fault-") as td:
            r=P(td);lab=Lab(r);a=r/"a";b=r/"b";orig=b"first\nmiddle\nlast\n";peer=b"first\nPEER\nlast\n"
            def setup():
                a.write_bytes(orig);b.write_bytes(orig)
                es=[E("a",1,3,b"changed\n"),E("b",1,3,b"changed\n")]
                _,obs=lab.read({"files":[{"path":p,"ranges":[[1,3]]} for p in ("a","b")]},mode)
                return make_strong(obs,es,mode)
            req=setup();b.write_bytes(peer);rep=lab.strong(req,mode)
            assert not rep["ok"] and a.read_bytes()==orig and b.read_bytes()==peer and rep["committed"]==[]
            out.append((mode,"stale interior before apply","rejected, zero writes"))
            req=setup()
            def fail(i):
                if i==1:raise OSError("injected second commit failure")
            rep=lab.strong(req,mode,before_write=fail)
            assert not rep["ok"] and rep["committed"]==["a"] and a.read_bytes()==b"changed\n" and b.read_bytes()==orig
            out.append((mode,"second commit failure","partial explicitly reported; no cross-file atomicity"))
            req=setup()
            def race(i):
                if i==1:b.write_bytes(peer)
            rep=lab.strong(req,mode,before_write=race)
            assert not rep["ok"] and rep["committed"]==["a"] and b.read_bytes()==peer
            out.append((mode,"external change between commits","rejected second; first committed; peer bytes retained"))
            req=setup()
            def late(i):
                if i==1:b.write_bytes(peer)
            rep=lab.strong(req,mode,after_check=late)
            assert rep["ok"] and b.read_bytes()!=peer
            out.append((mode,"external writer after last recheck","residual TOCTOU; overwritten; not safe against uncooperative writer"))
            req=setup()
            with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
                reps=list(pool.map(lambda _:lab.strong(req,mode),range(2)))
            assert sum(x["ok"] for x in reps)==1
            out.append((mode,"two cooperative edits same version","one success, one stale"))
            req=setup();b.write_bytes(orig+b"unrelated\n");rep=lab.strong(req,mode)
            assert not rep["ok"] and a.read_bytes()==orig
            out.append((mode,"unrelated file-content change","strict full-file version refuses; may require reread"))
            # Authorization scope illustration, not a production security claim.
            try:lab.path("../outside")
            except ValueError:out.append((mode,"path traversal","rejected"))
            else:raise AssertionError("path escape")
            (r/"link").symlink_to(a)
            try:lab.path("link")
            except ValueError:out.append((mode,"symlink","rejected"))
            else:raise AssertionError("symlink")
    return out
def main():
    base=P(__file__).resolve().parent
    rounds=int(sys.argv[1]) if len(sys.argv)>1 else 20
    rng=random.Random(314159)
    result={m:{s:[] for s in SCENARIOS} for m in MODES}
    for i in range(rounds):
        jobs=[(s,m) for s in SCENARIOS for m in MODES];rng.shuffle(jobs)
        for s,m in jobs:result[m][s].append(run_one(base,s,m))
        if i==0 or (i+1)%5==0: print(f"round {i+1}/{rounds} passed",flush=True)
    fault=safety(base)
    summary={}
    keys=("calls","req","res","total","apply_req","read_res")
    for m in MODES:
        flat=[x for s in SCENARIOS for x in result[m][s]]
        summary[m]={k:sum(x[k] for x in flat)/rounds for k in keys}
        summary[m].update(ok=len(flat),median_ms=statistics.median(x["ms"] for x in flat),p95_ms=sorted(x["ms"] for x in flat)[int(.95*len(flat))-1],median_apply_ms=statistics.median(x["apply_ms"] for x in flat))
    report={"rounds":rounds,"scenarios":list(SCENARIOS),"summary":summary,"rows":result,"fault":fault}
    (base/"results.json").write_text(json.dumps(report,ensure_ascii=False,indent=2))
    print("SUMMARY",json.dumps(summary,ensure_ascii=False,indent=2))
    print("SCENARIO average bytes total / apply request / calls")
    for s in SCENARIOS:
        print(s, " ".join(f"{m}={statistics.mean(x['total'] for x in result[m][s]):.0f}/{statistics.mean(x['apply_req'] for x in result[m][s]):.0f}/{statistics.mean(x['calls'] for x in result[m][s]):.0f}" for m in MODES))
    print("FAULT",json.dumps(fault,ensure_ascii=False))
if __name__=="__main__":main()
