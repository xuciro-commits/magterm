#!/usr/bin/env python3
from __future__ import annotations

import concurrent.futures
import hashlib
import json
import os
import random
import re
import statistics
import subprocess
import sys
import tempfile
import time
from pathlib import Path

from boundary_verify import SnapshotStore


def build_tasks() -> list[dict]:
    # 1. Escaping: quotes, backslashes, regex, template
    t1_in = (
        'package util\n\n'
        'import "regexp"\n\n'
        'var tokenRe = regexp.MustCompile(`^mt_[a-z]+_[0-9]+$`)\n'
        'const quoteMsg = "don\'t break \\"escaped\\" paths like C:\\\\Users\\\\dev"\n'
        'func Label() string { return quoteMsg }\n'
    ).encode("utf-8")
    t1_exp = (
        'package util\n\n'
        'import "regexp"\n\n'
        'var tokenRe = regexp.MustCompile(`^mt_(?:adm|cli|mob)_[A-Za-z0-9_-]{8,}$`)\n'
        'const quoteMsg = "don\'t break \\"escaped\\" paths like C:\\\\Users\\\\prod\\\\v2"\n'
        'func Label() string { return quoteMsg }\n'
    ).encode("utf-8")

    # 2. Three dispersed hunks in a 45-line file
    t2_lines = [
        "package worker",
        "",
        "const defaultTimeout = 10",
        "const maxRetries = 2",
        "",
    ] + [f"// filler line {i:02d} keep untouched" for i in range(1, 18)] + [
        "func Process(x int) int {",
        "    if x < 0 {",
        "        return 0",
        "    }",
        "    return x * 2",
        "}",
    ] + [f"// middle filler {i:02d} keep untouched" for i in range(1, 16)] + [
        "func Footer() string {",
        '    return "v1"',
        "}",
    ]
    t2_in = ("\n".join(t2_lines) + "\n").encode("utf-8")
    t2_exp_lines = list(t2_lines)
    t2_exp_lines[2] = "const defaultTimeout = 30"
    t2_exp_lines[24] = "        return -1"
    t2_exp_lines[-2] = '    return "v2"'
    t2_exp = ("\n".join(t2_exp_lines) + "\n").encode("utf-8")

    # 3. Duplicate context blocks — modify ONLY the second block
    block = (
        "func handle_{name}() string {{\n"
        "    cfg := loadConfig()\n"
        "    if !cfg.Enabled {{\n"
        "        return \"disabled\"\n"
        "    }}\n"
        "    return \"ok\"\n"
        "}}\n\n"
    )
    t3_in = (
        "package api\n\n"
        + block.format(name="alpha")
        + block.format(name="beta")
        + block.format(name="gamma")
    ).encode("utf-8")
    t3_exp = (
        "package api\n\n"
        + block.format(name="alpha")
        + (
            "func handle_beta() string {\n"
            "    cfg := loadConfig()\n"
            "    if !cfg.Enabled {\n"
            "        return \"beta_off\"\n"
            "    }\n"
            "    return \"ok\"\n"
            "}\n\n"
        )
        + block.format(name="gamma")
    ).encode("utf-8")

    # 4. Delete a 35-line legacy block cleanly
    t4_head = ["package clean", "", "func KeepTop() int { return 1 }", ""]
    t4_dead = ["// BEGIN LEGACY"] + [f"var legacy_{i:02d} = {i}" for i in range(1, 34)] + ["// END LEGACY"]
    t4_tail = ["", "func KeepBottom() int { return 2 }"]
    t4_in = ("\n".join(t4_head + t4_dead + t4_tail) + "\n").encode("utf-8")
    t4_exp = ("\n".join(t4_head + t4_tail) + "\n").encode("utf-8")

    # 5. CRLF + no trailing EOF newline
    t5_in = b"host=127.0.0.1\r\nport=8080\r\nmode=dev\r\nretries=3"
    t5_exp = b"host=127.0.0.1\r\nport=18780\r\nmode=prod\r\nretries=3"

    # 6. Two files coordinated rename
    t6_a_in = b"package core\n\nfunc OldHelper(v int) int {\n\treturn v + 1\n}\n"
    t6_b_in = b"package core\n\nfunc Run() int {\n\treturn OldHelper(41)\n}\n"
    t6_a_exp = b"package core\n\nfunc NewHelper(v int) int {\n\treturn v + 1\n}\n"
    t6_b_exp = b"package core\n\nfunc Run() int {\n\treturn NewHelper(41)\n}\n"

    return [
        {
            "id": "t1_escaping",
            "instruction": (
                'In util.go: change tokenRe regex to `^mt_(?:adm|cli|mob)_[A-Za-z0-9_-]{8,}$` '
                'and change quoteMsg ending path from C:\\\\Users\\\\dev to C:\\\\Users\\\\prod\\\\v2. '
                'Keep all other lines byte-identical.'
            ),
            "files": {"util.go": t1_in},
            "expected": {"util.go": t1_exp},
        },
        {
            "id": "t2_three_hunks",
            "instruction": (
                'In worker.go make 3 edits: (1) defaultTimeout = 10 -> 30; '
                '(2) inside Process when x < 0, change `return 0` -> `return -1`; '
                '(3) inside Footer, change `return "v1"` -> `return "v2"`. '
                'Keep all other lines untouched.'
            ),
            "files": {"worker.go": t2_in},
            "expected": {"worker.go": t2_exp},
        },
        {
            "id": "t3_duplicate_ctx",
            "instruction": (
                'In api.go, ONLY inside handle_beta() change `return "disabled"` to `return "beta_off"`. '
                'Do NOT modify handle_alpha or handle_gamma.'
            ),
            "files": {"api.go": t3_in},
            "expected": {"api.go": t3_exp},
        },
        {
            "id": "t4_delete_block",
            "instruction": (
                'In clean.go, delete the entire legacy block from `// BEGIN LEGACY` through `// END LEGACY` inclusive '
                '(35 lines). Preserve the blank lines immediately before and after it.'
            ),
            "files": {"clean.go": t4_in},
            "expected": {"clean.go": t4_exp},
        },
        {
            "id": "t5_crlf_noeof",
            "instruction": (
                'In app.ini (CRLF line endings, NO trailing newline at EOF): '
                'change `port=8080` to `port=18780` and `mode=dev` to `mode=prod`. '
                'Preserve CRLF endings and NO trailing newline at EOF.'
            ),
            "files": {"app.ini": t5_in},
            "expected": {"app.ini": t5_exp},
        },
        {
            "id": "t6_two_files",
            "instruction": (
                'Rename OldHelper to NewHelper in both helper.go and run.go. Keep tabs and newlines exact.'
            ),
            "files": {"helper.go": t6_a_in, "run.go": t6_b_in},
            "expected": {"helper.go": t6_a_exp, "run.go": t6_b_exp},
        },
    ]


def line_hash4(line_bytes: bytes) -> str:
    return hashlib.sha256(line_bytes.rstrip(b"\r\n")).hexdigest()[:4]


def render_read_view(expr: str, root: Path, files: dict[str, bytes], snap: SnapshotStore) -> tuple[str, dict[str, str]]:
    parts = []
    ref_map = {}
    for rel, data in files.items():
        text = data.decode("utf-8")
        if expr in ("shell", "replace", "patch"):
            eol = "CRLF" if b"\r\n" in data else "LF"
            eof_nl = data.endswith((b"\n", b"\r\n"))
            parts.append(f"=== FILE: {rel} (eol={eol}, trailing_newline={eof_nl}) ===\n{text}")
        elif expr == "hashline":
            lines = data.splitlines(keepends=True)
            numbered = [f"{i+1}:{line_hash4(b)}|{b.decode('utf-8').rstrip(chr(10)).rstrip(chr(13))}" for i, b in enumerate(lines)]
            parts.append(f"=== FILE: {rel} ===\n" + "\n".join(numbered))
        elif expr == "snapshot":
            info = snap.read("bench", rel)
            ref_map[rel] = info["ref"]
            lines = data.splitlines(keepends=True)
            numbered = [f"{i+1}|{b.decode('utf-8').rstrip(chr(10)).rstrip(chr(13))}" for i, b in enumerate(lines)]
            parts.append(f"=== FILE: {rel} ref={info['ref']} ===\n" + "\n".join(numbered))
    return "\n\n".join(parts), ref_map


def expr_schema_prompt(expr: str) -> str:
    if expr == "shell":
        return (
            'Return ONLY a raw JSON object (no markdown fences) of shape:\n'
            '{"script": "<python3 script body that edits the files in current working directory in place>"}\n'
            'The script will be executed with `python3 -c <script>` in the workspace directory.'
        )
    if expr == "replace":
        return (
            'Return ONLY a raw JSON object (no markdown fences) of shape:\n'
            '{"edits": [{"path": "file.go", "old": "<exact substring to replace>", "new": "<replacement substring>"}]}\n'
            'Each `old` must match uniquely in the file. For CRLF files use \\r\\n in strings.'
        )
    if expr == "patch":
        return (
            'Return ONLY a raw JSON object (no markdown fences) of shape:\n'
            '{"diff": "<standard unified diff with --- a/file and +++ b/file headers>"}\n'
            'Make sure hunk line counts and context lines are exact.'
        )
    if expr == "hashline":
        return (
            'Return ONLY a raw JSON object (no markdown fences) of shape:\n'
            '{"edits": [{"path": "file.go", "hunks": [{"start": "N:HHHH", "end": "M:HHHH", "new_lines": ["line1", ...]}]}]}\n'
            'Line range [start..end] is 1-indexed inclusive; use new_lines=[] to delete lines; omit trailing newlines from new_lines items.'
        )
    if expr == "snapshot":
        return (
            'Return ONLY a raw JSON object (no markdown fences) of shape:\n'
            '{"edits": [{"ref": "<exact ref from header>", "hunks": [{"start": N, "end": M, "new_lines": ["line1", ...]}]}]}\n'
            'Line range [start..end] is 1-indexed inclusive; use new_lines=[] to delete lines; omit trailing newlines from new_lines items.'
        )
    raise ValueError(expr)


def call_codex(prompt: str, reasoning_effort: str = "low") -> tuple[str, dict, float]:
    t0 = time.monotonic()
    cmd = [
        "codex", "exec", "--json", "--ephemeral", "--skip-git-repo-check",
        "-s", "read-only",
        "-c", f'model_reasoning_effort="{reasoning_effort}"',
        "-",
    ]
    proc = subprocess.run(cmd, input=prompt, text=True, capture_output=True, timeout=90)
    elapsed_ms = (time.monotonic() - t0) * 1000.0
    text = ""
    usage = {}
    for line in proc.stdout.splitlines():
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            ev = json.loads(line)
        except json.JSONDecodeError:
            continue
        if ev.get("type") == "item.completed":
            item = ev.get("item") or {}
            if item.get("type") == "agent_message":
                text = item.get("text", "")
        elif ev.get("type") == "turn.completed":
            usage = ev.get("usage") or {}
    return text.strip(), usage, elapsed_ms


def extract_json(raw: str) -> dict:
    s = raw.strip()
    if s.startswith("```"):
        s = re.sub(r"^```[a-zA-Z0-9_-]*\n?", "", s)
        s = re.sub(r"\n?```$", "", s.strip())
    start = s.find("{")
    end = s.rfind("}")
    if start >= 0 and end > start:
        s = s[start:end + 1]
    return json.loads(s)


def apply_expression(expr: str, root: Path, payload: dict, snap: SnapshotStore) -> tuple[bool, str]:
    if expr == "shell":
        if os.environ.get("MAGTERM_BENCH_ALLOW_UNSAFE_HOST_SHELL") != "1":
            return False, "host_shell_disabled_by_default_requires_real_sandbox"
        script = payload.get("script")
        if not isinstance(script, str) or not script.strip():
            return False, "missing script string"
        p = subprocess.run(["python3", "-c", script], cwd=str(root), capture_output=True, text=True, timeout=10)
        if p.returncode != 0:
            return False, f"script_exit_{p.returncode}: {p.stderr[:240]}"
        return True, "ok"

    if expr == "replace":
        edits = payload.get("edits") or []
        if not edits:
            return False, "empty edits"
        for ed in edits:
            fp = root / ed["path"]
            cur = fp.read_bytes().decode("utf-8")
            old, new = ed["old"], ed["new"]
            cnt = cur.count(old)
            if cnt != 1:
                return False, f"replace_match_count={cnt} in {ed['path']}"
            fp.write_bytes(cur.replace(old, new, 1).encode("utf-8"))
        return True, "ok"

    if expr == "patch":
        diff = payload.get("diff")
        if not isinstance(diff, str) or not diff.strip():
            return False, "missing diff"
        if not diff.endswith("\n"):
            diff += "\n"
        # Preserve CRLF if target file is CRLF by running git apply or patch
        p = subprocess.run(["patch", "-p1", "--batch", "--no-backup-if-mismatch"], input=diff, text=True, cwd=str(root), capture_output=True, timeout=10)
        if p.returncode != 0:
            p2 = subprocess.run(["patch", "-p0", "--batch", "--no-backup-if-mismatch"], input=diff, text=True, cwd=str(root), capture_output=True, timeout=10)
            if p2.returncode != 0:
                return False, f"patch_failed: {(p.stderr or p.stdout)[:240]}"
        return True, "ok"

    if expr == "hashline":
        edits = payload.get("edits") or []
        if not edits:
            return False, "empty edits"
        for ed in edits:
            fp = root / ed["path"]
            cur_bytes = fp.read_bytes()
            raw_lines = cur_bytes.splitlines(keepends=True)
            eol = b"\r\n" if b"\r\n" in cur_bytes else b"\n"
            has_trailing_eol = len(cur_bytes) > 0 and cur_bytes.endswith((b"\n", b"\r\n"))
            parsed = []
            for h in ed.get("hunks") or []:
                s_num, s_h = str(h["start"]).split(":", 1)
                e_num, e_h = str(h["end"]).split(":", 1)
                sn, en = int(s_num), int(e_num)
                if sn < 1 or en > len(raw_lines) or sn > en:
                    return False, f"range_oob {sn}..{en}"
                if line_hash4(raw_lines[sn - 1]) != s_h or line_hash4(raw_lines[en - 1]) != e_h:
                    return False, f"hash_mismatch at {sn}..{en}"
                parsed.append((sn, en, h.get("new_lines")))
            out_lines = list(raw_lines)
            for sn, en, rep in sorted(parsed, key=lambda x: x[0], reverse=True):
                rep_bytes = []
                if rep:
                    for idx, line in enumerate(rep):
                        is_last = (en == len(out_lines)) and (idx == len(rep) - 1)
                        b = line.encode("utf-8")
                        rep_bytes.append(b if (is_last and not has_trailing_eol) else b + eol)
                out_lines[sn - 1:en] = rep_bytes
            fp.write_bytes(b"".join(out_lines))
        return True, "ok"

    if expr == "snapshot":
        res = snap.apply("bench", payload.get("edits") or [])
        if not res.get("ok"):
            return False, str(res.get("error"))
        return True, "ok"

    return False, f"unknown expr {expr}"


def run_trial(task: dict, expr: str, reasoning_effort: str = "low") -> dict:
    with tempfile.TemporaryDirectory(prefix=f"rmb-{task['id']}-{expr}-") as td:
        root = Path(td)
        for rel, data in task["files"].items():
            (root / rel).write_bytes(data)
        snap = SnapshotStore(root, node="local", workspace="main")
        read_view, _ = render_read_view(expr, root, task["files"], snap)
        res_bytes = len(read_view.encode("utf-8"))
        req_bytes = 0
        calls = len(task["files"])  # read calls
        in_tok = out_tok = reason_tok = 0
        total_ms = 0.0
        first_try_ok = False
        final_ok = False
        retries = 0
        last_err = ""

        base_prompt = (
            f"Task: {task['instruction']}\n\n"
            f"{expr_schema_prompt(expr)}\n\n"
            f"{read_view}\n"
        )
        prompt = base_prompt

        for attempt in range(2):
            raw_out, usage, ms = call_codex(prompt, reasoning_effort=reasoning_effort)
            total_ms += ms
            in_tok += int(usage.get("input_tokens", 0) or 0)
            out_tok += int(usage.get("output_tokens", 0) or 0)
            reason_tok += int(usage.get("reasoning_output_tokens", 0) or 0)
            req_bytes += len(raw_out.encode("utf-8"))
            calls += 1  # apply call

            # Reset workspace cleanly before each attempt so recovery starts from clean file state
            for rel, data in task["files"].items():
                (root / rel).write_bytes(data)
            snap = SnapshotStore(root, node="local", workspace="main")
            if expr == "snapshot":
                render_read_view(expr, root, task["files"], snap)

            try:
                payload = extract_json(raw_out)
                ok, err = apply_expression(expr, root, payload, snap)
            except Exception as exc:
                ok, err = False, f"parse_or_apply_error: {exc}"

            if ok:
                # Byte-exact oracle check
                calls += 1  # verify call
                mismatch = []
                for rel, exp in task["expected"].items():
                    got = (root / rel).read_bytes()
                    if got != exp:
                        mismatch.append(f"{rel}: expected {len(exp)}B, got {len(got)}B")
                if not mismatch:
                    if attempt == 0:
                        first_try_ok = True
                    final_ok = True
                    last_err = ""
                    break
                err = "oracle_mismatch: " + "; ".join(mismatch)

            last_err = err
            res_bytes += len(err.encode("utf-8"))
            if attempt == 0:
                retries += 1
                prompt = (
                    f"{base_prompt}\n"
                    f"Your previous attempt failed with error: {err}\n"
                    f"Fix the issue and return ONLY the corrected raw JSON object.\n"
                )

        return {
            "task": task["id"],
            "expr": expr,
            "reasoning_effort": reasoning_effort,
            "first_try_ok": first_try_ok,
            "final_ok": final_ok,
            "retries": retries,
            "calls": calls,
            "req_bytes": req_bytes,
            "res_bytes": res_bytes,
            "total_bytes": req_bytes + res_bytes,
            "input_tokens": in_tok,
            "output_tokens": out_tok,
            "reasoning_output_tokens": reason_tok,
            "latency_ms": round(total_ms, 1),
            "last_err": last_err,
        }


def main():
    only_task = sys.argv[1] if len(sys.argv) > 1 else ""
    effort = sys.argv[2] if len(sys.argv) > 2 else "low"
    tasks = build_tasks()
    if only_task and only_task != "all":
        tasks = [t for t in tasks if t["id"] == only_task]

    rng = random.Random(20261205)
    exprs = ["shell", "replace", "patch", "hashline", "snapshot"]
    schedule = []
    for t in tasks:
        order = list(exprs)
        rng.shuffle(order)
        for e in order:
            schedule.append((t, e))

    results = []
    with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
        futs = [pool.submit(run_trial, t, e, effort) for t, e in schedule]
        for fut in concurrent.futures.as_completed(futs):
            r = fut.result()
            results.append(r)
            print(
                f"[{r['task']}][{r['expr']}] first={r['first_try_ok']} final={r['final_ok']} "
                f"retries={r['retries']} req={r['req_bytes']}B total={r['total_bytes']}B "
                f"out_tok={r['output_tokens']} ms={r['latency_ms']} err={r['last_err'][:60]}",
                flush=True,
            )

    summary = {}
    for e in exprs:
        rows = [r for r in results if r["expr"] == e]
        if not rows:
            continue
        lats = sorted(r["latency_ms"] for r in rows)
        p50 = statistics.median(lats)
        p95 = lats[min(len(lats) - 1, int(len(lats) * 0.95))]
        summary[e] = {
            "n": len(rows),
            "first_try_ok": sum(1 for r in rows if r["first_try_ok"]),
            "final_ok": sum(1 for r in rows if r["final_ok"]),
            "retries": sum(r["retries"] for r in rows),
            "avg_calls": round(statistics.mean(r["calls"] for r in rows), 2),
            "avg_req_bytes": round(statistics.mean(r["req_bytes"] for r in rows), 1),
            "avg_res_bytes": round(statistics.mean(r["res_bytes"] for r in rows), 1),
            "avg_total_bytes": round(statistics.mean(r["total_bytes"] for r in rows), 1),
            "avg_out_tokens": round(statistics.mean(r["output_tokens"] for r in rows), 1),
            "avg_in_tokens": round(statistics.mean(r["input_tokens"] for r in rows), 1),
            "p50_ms": round(p50, 1),
            "p95_ms": round(p95, 1),
        }

    out_path = Path(f"experiments/edit-bench/real_model_results_{effort}.json")
    out_path.write_text(json.dumps({"effort": effort, "summary": summary, "trials": results}, indent=2), encoding="utf-8")
    print("\n=== SUMMARY ===", flush=True)
    print(json.dumps(summary, indent=2), flush=True)


if __name__ == "__main__":
    main()
