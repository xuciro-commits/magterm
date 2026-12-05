from __future__ import annotations
#!/usr/bin/env python3
"""
Snapshot ref + line-number design boundary & security counterexample verifier.
Tests all explicit Track 3 boundaries required by docs/plan.md:
1. Cross-host/SSH/remote ref scoping (node + workspace + relpath + sha256)
2. Symlink & path traversal rejection (zero writes)
3. Ref TTL expiration & bounded LRU capacity eviction (fail-closed)
4. Real-time principal/node revocation (revoked principal/node rejected immediately)
5. Process restart recovery (ephemeral ref fails closed with ref_expired; zero silent replay)
6. Single-file atomic rename (same-dir temp + fsync + os.replace)
7. CRLF & no-EOF-newline byte-exact preservation
8. Honest multi-file preflight & partial-write reporting (never claiming POSIX cross-file atomicity)
"""
import hashlib
import json
import os
import stat
import tempfile
import time
from collections import OrderedDict
from pathlib import Path


class SnapshotStore:
    def __init__(self, root: Path, node: str = "local", workspace: str = "main", ttl_s: float = 300.0, max_refs: int = 64):
        self.root = root.resolve()
        self.node = node
        self.workspace = workspace
        self.ttl_s = ttl_s
        self.max_refs = max_refs
        self.refs: OrderedDict[str, dict] = OrderedDict()
        self.revoked_actors: set[str] = set()
        self.revoked_nodes: set[tuple[str, str]] = set()
        self._now = time.monotonic

    def _resolve_safe(self, relpath: str) -> Path:
        if os.path.isabs(relpath):
            raise PermissionError("absolute_path_rejected")
        raw = self.root / relpath
        # Reject any symlink component inside workspace before resolution
        cur = self.root
        for part in Path(relpath).parts:
            if part in ("", "."):
                continue
            if part == "..":
                raise PermissionError("path_traversal_rejected")
            cur = cur / part
            if cur.is_symlink():
                raise PermissionError("symlink_rejected")
        resolved = raw.resolve()
        try:
            resolved.relative_to(self.root)
        except ValueError:
            raise PermissionError("workspace_escape_rejected")
        return resolved

    def _check_auth(self, actor: str, node: str):
        if actor in self.revoked_actors or (actor, node) in self.revoked_nodes:
            raise PermissionError("revoked")

    def read(self, actor: str, relpath: str) -> dict:
        self._check_auth(actor, self.node)
        p = self._resolve_safe(relpath)
        data = p.read_bytes()
        digest = hashlib.sha256(data).hexdigest()
        ref = f"{self.node}:{self.workspace}:{relpath}:{digest[:12]}"
        now = self._now()
        self.refs[ref] = {
            "actor": actor,
            "node": self.node,
            "workspace": self.workspace,
            "relpath": relpath,
            "sha256": digest,
            "created_at": now,
        }
        self.refs.move_to_end(ref)
        while len(self.refs) > self.max_refs:
            self.refs.popitem(last=False)
        lines = data.splitlines(keepends=True)
        return {"ref": ref, "lines": len(lines), "bytes": len(data)}

    def apply(self, actor: str, edits: list[dict], fail_on_relpath: str | None = None) -> dict:
        self._check_auth(actor, self.node)
        now = self._now()
        # Phase 1: Preflight validate ALL refs, auth, TTL, symlink, and full-file sha256
        prepared = []
        for ed in edits:
            ref = ed["ref"]
            meta = self.refs.get(ref)
            if meta is None:
                return {"ok": False, "error": "ref_expired_or_unknown", "written": []}
            if meta["actor"] != actor or meta["node"] != self.node or meta["workspace"] != self.workspace:
                return {"ok": False, "error": "ref_scope_mismatch", "written": []}
            if now - meta["created_at"] > self.ttl_s:
                del self.refs[ref]
                return {"ok": False, "error": "ref_ttl_expired", "written": []}
            p = self._resolve_safe(meta["relpath"])
            cur_bytes = p.read_bytes()
            if hashlib.sha256(cur_bytes).hexdigest() != meta["sha256"]:
                return {"ok": False, "error": "stale_content_conflict", "written": []}
            # Preserve exact line endings (CRLF vs LF) and no-EOF-newline
            raw_lines = cur_bytes.splitlines(keepends=True)
            eol = b"\r\n" if b"\r\n" in cur_bytes else b"\n"
            has_trailing_eol = len(cur_bytes) > 0 and cur_bytes.endswith((b"\n", b"\r\n"))
            out_lines = list(raw_lines)
            # Apply hunks bottom-to-top to keep line numbers stable
            for h in sorted(ed["hunks"], key=lambda x: x["start"], reverse=True):
                s = h["start"] - 1
                e = h["end"]
                if s < 0 or e > len(out_lines) or s > e:
                    return {"ok": False, "error": "line_range_out_of_bounds", "written": []}
                rep = h["new_lines"]
                if rep is None:
                    rep_bytes = []
                else:
                    rep_bytes = []
                    for idx, line in enumerate(rep):
                        is_last_in_file = (e == len(out_lines)) and (idx == len(rep) - 1)
                        b = line.encode("utf-8")
                        if is_last_in_file and not has_trailing_eol:
                            rep_bytes.append(b)
                        else:
                            rep_bytes.append(b + eol)
                out_lines[s:e] = rep_bytes
            new_bytes = b"".join(out_lines)
            prepared.append((p, meta["relpath"], new_bytes))

        # Phase 2: Single-file atomic rename per file; honest partial report on multi-file failure
        written = []
        for p, relpath, new_bytes in prepared:
            if fail_on_relpath and relpath == fail_on_relpath:
                return {
                    "ok": False,
                    "error": "partial_write_os_error",
                    "atomic_cross_file": False,
                    "written": written,
                    "failed": relpath,
                }
            fd, tmp_name = tempfile.mkstemp(prefix=".snap-", dir=str(p.parent))
            try:
                os.write(fd, new_bytes)
                os.fsync(fd)
                os.close(fd)
                os.replace(tmp_name, p)
                written.append(relpath)
            except Exception as exc:
                try:
                    os.close(fd)
                except OSError:
                    pass
                if os.path.exists(tmp_name):
                    os.unlink(tmp_name)
                return {
                    "ok": False,
                    "error": f"write_failed:{exc}",
                    "atomic_cross_file": False,
                    "written": written,
                    "failed": relpath,
                }
        return {"ok": True, "written": written}


def run_all():
    results = []
    with tempfile.TemporaryDirectory(prefix="snap-boundary-") as td:
        root = Path(td)
        (root / "a.txt").write_bytes(b"line1\nline2\nline3\n")
        (root / "b.txt").write_bytes(b"alpha\nbeta\n")
        (root / "crlf.txt").write_bytes(b"one\r\ntwo\r\nthree")  # CRLF + no trailing EOF newline
        outside = Path(tempfile.mkdtemp(prefix="snap-outside-"))
        (outside / "secret.txt").write_bytes(b"secret\n")
        os.symlink(outside / "secret.txt", root / "sym.txt")

        clock = [100.0]
        st = SnapshotStore(root, node="edge1", workspace="main", ttl_s=10.0, max_refs=2)
        st._now = lambda: clock[0]

        # 1. Cross-host/scope isolation
        r_a = st.read("gemini", "a.txt")
        other_node_store = SnapshotStore(root, node="local", workspace="main")
        other_node_store.refs[r_a["ref"]] = st.refs[r_a["ref"]]
        res1 = other_node_store.apply("gemini", [{"ref": r_a["ref"], "hunks": [{"start": 2, "end": 2, "new_lines": ["X"]}]}])
        assert not res1["ok"] and res1["error"] == "ref_scope_mismatch", res1
        results.append(("cross_host_ref_scope", "PASS", res1["error"]))

        # 2. Symlink & path traversal rejection
        for name, target in [("symlink", "sym.txt"), ("traversal", "../outside.txt")]:
            try:
                st.read("gemini", target)
                raise AssertionError(f"{name} should have been rejected")
            except PermissionError as e:
                results.append((f"reject_{name}", "PASS", str(e)))

        # 3. Bounded LRU capacity eviction (max_refs=2)
        r_b = st.read("gemini", "b.txt")
        r_c = st.read("gemini", "crlf.txt")  # evicts r_a
        res3 = st.apply("gemini", [{"ref": r_a["ref"], "hunks": [{"start": 1, "end": 1, "new_lines": ["Z"]}]}])
        assert not res3["ok"] and res3["error"] == "ref_expired_or_unknown", res3
        results.append(("lru_cap_eviction", "PASS", res3["error"]))

        # 4. TTL expiration
        clock[0] += 11.0
        res4 = st.apply("gemini", [{"ref": r_b["ref"], "hunks": [{"start": 1, "end": 1, "new_lines": ["Z"]}]}])
        assert not res4["ok"] and res4["error"] == "ref_ttl_expired", res4
        results.append(("ref_ttl_expiry", "PASS", res4["error"]))

        # 5. Real-time node revocation
        r_a2 = st.read("gemini", "a.txt")
        st.revoked_nodes.add(("gemini", "edge1"))
        try:
            st.apply("gemini", [{"ref": r_a2["ref"], "hunks": [{"start": 1, "end": 1, "new_lines": ["Z"]}]}])
            raise AssertionError("revoked node should fail")
        except PermissionError as e:
            results.append(("realtime_node_revocation", "PASS", str(e)))
        st.revoked_nodes.remove(("gemini", "edge1"))

        # 6. Process restart recovery (new store has empty ephemeral ref map -> fail closed)
        restarted = SnapshotStore(root, node="edge1", workspace="main")
        res6 = restarted.apply("gemini", [{"ref": r_a2["ref"], "hunks": [{"start": 1, "end": 1, "new_lines": ["Z"]}]}])
        assert not res6["ok"] and res6["error"] == "ref_expired_or_unknown", res6
        results.append(("restart_fail_closed", "PASS", res6["error"]))

        # 7. CRLF & no-EOF-newline byte-exact preservation + single-file atomic rename
        r_crlf = restarted.read("gemini", "crlf.txt")
        res7 = restarted.apply("gemini", [{"ref": r_crlf["ref"], "hunks": [{"start": 2, "end": 3, "new_lines": ["TWO", "THREE"]}]}])
        assert res7["ok"], res7
        got = (root / "crlf.txt").read_bytes()
        assert got == b"one\r\nTWO\r\nTHREE", repr(got)
        results.append(("crlf_noeof_atomic_rename", "PASS", f"{len(got)}B exact"))

        # 8. Honest multi-file partial write reporting (never claim POSIX cross-file atomicity)
        r_m1 = restarted.read("gemini", "a.txt")
        r_m2 = restarted.read("gemini", "b.txt")
        res8 = restarted.apply(
            "gemini",
            [
                {"ref": r_m1["ref"], "hunks": [{"start": 1, "end": 1, "new_lines": ["LINE1"]}]},
                {"ref": r_m2["ref"], "hunks": [{"start": 1, "end": 1, "new_lines": ["ALPHA"]}]},
            ],
            fail_on_relpath="b.txt",
        )
        assert not res8["ok"] and res8["atomic_cross_file"] is False and res8["written"] == ["a.txt"] and res8["failed"] == "b.txt", res8
        results.append(("honest_multifile_partial", "PASS", json.dumps(res8)))

        os.unlink(outside / "secret.txt")
        os.rmdir(outside)

    for name, status, detail in results:
        print(f"{name}: {status} ({detail})")
    print(f"TOTAL: {len(results)}/{len(results)} PASS")


if __name__ == "__main__":
    run_all()
