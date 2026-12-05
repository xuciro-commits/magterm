import bench as b
import os, tempfile, json, time, statistics, random, sys
from pathlib import Path
BASE=Path(__file__).resolve().parent
def prep(lab,orig,edits,mode):
    g=b.groups(edits)
    req={"op":"read","files":[{"path":p,"ranges":b.ranges(orig[p],es)} for p,es in g.items()]}
    res,obs=lab.read(req,mode)
    return req,res,obs
def apply(lab,orig,edits,mode,obs,metric=None):
    want=b.target(orig,edits);paths=list(b.groups(edits));pairs=b.exact_pairs(obs,edits,orig) if mode in ("shell","replace") else None
    def rec(req,res):
        if metric:metric.record("apply",req,res)
        return res
    try:
        if mode=="shell":
            req={"op":"exec","command":b.shell_command(pairs)}
            return rec(req,b.call_shell(lab.root,req,paths))
        if mode=="patch":
            req={"op":"apply_patch","patch":b.patch_text(orig,want,edits)}
            return rec(req,b.call_patch(lab.root,req,paths))
        if mode=="replace":
            done=[]
            for p,o,n in pairs:
                req={"op":"replace","file_path":p,"old_string":b.text(o),"new_string":b.text(n)}
                res=b.call_replace(lab,req);rec(req,res)
                if not res["ok"]:return {"ok":False,"committed":done,"error":res.get("error")}
                done.append(p)
            return {"ok":True,"changed":done}
        req=b.make_strong(obs,edits,mode)
        res=lab.strong(req,mode)
        return rec(req,res)
    except (ValueError,KeyError,OSError) as e:
        return {"ok":False,"error":str(e)}
def fault(mode,kind):
    with tempfile.TemporaryDirectory(dir=BASE,prefix="five-fault-") as td:
        root=Path(td)
        (root/"locked").mkdir()
        if kind=="unrelated":
            orig={"a.txt":b"".join(f"line {i}\n".encode() for i in range(1,51))}
            edits=[b.E("a.txt",10,10,b"edit ten\n")]
        else:
            orig={"a.txt":b"first\nold A\nlast\n","locked/b.txt":b"first\nold B\nlast\n"}
            edits=[b.E("a.txt",2,2,b"new A\n"),b.E("locked/b.txt",2,2,b"new B\n")]
        for p,v in orig.items():(root/p).write_bytes(v)
        lab=b.Lab(root)
        _,_,obs=prep(lab,orig,edits,mode)
        peer={}
        if kind=="stale_second":
            peer["locked/b.txt"]=b"first\npeer B\nlast\n"
        elif kind=="unrelated":
            v=b.lines(orig["a.txt"]);v[39]=b"peer forty\n";peer["a.txt"]=b"".join(v)
        for p,v in peer.items():(root/p).write_bytes(v)
        pre=dict(orig);pre.update(peer)
        if kind=="write_denied":
            (root/"locked/b.txt").chmod(0o444);(root/"locked").chmod(0o555)
        try:
            res=apply(lab,orig,edits,mode,obs)
            actual={p:(root/p).read_bytes() for p in orig}
        finally:
            if kind=="write_denied":
                (root/"locked").chmod(0o755);(root/"locked/b.txt").chmod(0o644)
        expected=b.target(pre,edits)
        if kind=="stale_second": label="rejected_zero_write" if not res["ok"] and actual==pre else ("rejected_partial_peer_preserved" if not res["ok"] and actual["locked/b.txt"]==peer["locked/b.txt"] else "unsafe_or_unexpected")
        elif kind=="unrelated": label="success_peer_preserved" if res["ok"] and actual==expected else ("rejected_zero_write" if not res["ok"] and actual==pre else "unsafe_or_unexpected")
        else: label="rejected_zero_write" if not res["ok"] and actual==pre else ("rejected_partial" if not res["ok"] and actual!=pre else ("success" if res["ok"] and actual==expected else "unsafe_or_unexpected"))
        return {"label":label,"ok":res["ok"],"actual_changed":[p for p in orig if actual[p]!=pre[p]],"result":res}
def reuse(mode):
    # All five may reuse known text after a successful write. Hashline must
    # receive new line hashes as part of the receipt, not compute them in-model.
    with tempfile.TemporaryDirectory(dir=BASE,prefix="reuse-") as td:
        root=Path(td);orig={"board.js":b.F["board.js"]}
        (root/"board.js").write_bytes(orig["board.js"])
        lab=b.Lab(root);m=b.Metric()
        steps=b.SCENARIOS["09_five_turns"]
        req,res,obs=prep(lab,orig,steps[0],mode);m.record("read",req,res)
        for eds in steps:
            want=b.target(orig,eds);name="board.js";e=eds[0];row,v=obs[name]
            if mode=="hashline":
                # This extended receipt explicitly returns the fresh short
                # anchor. The caller copies it, no client-side hash algorithm.
                anchor=row["anchor"] if "anchor" in row else f"{e.lo}:{b.lh(v[e.lo])}"
                req={"op":"apply","files":[{"path":name,"file_sha256":row["file_sha256"],"edits":[{"start":anchor,"end":anchor,"replace":b.text(e.new)}]}]}
                res=lab.strong(req,mode)
                if res["ok"]:
                    line=b.lines((root/name).read_bytes())[e.lo-1]
                    res["anchors"]={name:f"{e.lo}:{b.lh(line)}"}
                    row["anchor"]=res["anchors"][name];row["file_sha256"]=res["versions"][name]
                m.record("apply",req,res)
            else:
                res=apply(lab,orig,eds,mode,obs,m)
                if mode=="snapshot" and res["ok"]:row["ref"]=res["refs"][name]
            assert res["ok"],res
            actual=(root/name).read_bytes(); assert actual==want[name]
            m.record("verify",{"op":"verify","files":[name]},{"files":[{"path":name,"sha256":b.sha(actual)}]})
            # Known one-line edit, so caller knows the new text and line number
            # from its own request. No additional file read exposed to caller.
            v[e.lo]=e.new
            orig=want
        return {"calls":m.calls,"total":m.req+m.res,"req":m.req,"res":m.res,"apply_req":m.apply_req}
def main():
    from collections import Counter
    rng=random.Random(123)
    modes=b.MODES
    outcomes={m:{k:[] for k in ("stale_second","unrelated","write_denied")} for m in modes}
    reuse_rows={m:[] for m in modes}
    for i in range(20):
        jobs=[(m,k) for m in modes for k in outcomes[m]];rng.shuffle(jobs)
        for m,k in jobs:outcomes[m][k].append(fault(m,k))
        for m in rng.sample(list(modes),len(modes)):reuse_rows[m].append(reuse(m))
    summary={m:{k:dict(Counter(r["label"] for r in rs)) for k,rs in ks.items()} for m,ks in outcomes.items()}
    rs={m:{k:statistics.mean(r[k] for r in vals) for k in vals[0]} for m,vals in reuse_rows.items()}
    result={"fault":outcomes,"fault_summary":summary,"reuse":reuse_rows,"reuse_summary":rs}
    (BASE/"extended_results.json").write_text(json.dumps(result,ensure_ascii=False,indent=2))
    print("UID",os.getuid())
    print("FAULT",json.dumps(summary,ensure_ascii=False,indent=2))
    print("REUSE",json.dumps(rs,ensure_ascii=False,indent=2))
if __name__=="__main__":main()
