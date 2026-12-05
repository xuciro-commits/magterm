import test from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, writeFileSync, readFileSync, readdirSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { applySafePatch } from "./safe-patch.mjs";

test("A15 Sample S3: safe-patch enforces unique match, rejects zero/ambiguous, atomic write", () => {
  const dir = mkdtempSync(join(tmpdir(), "magterm-sp-"));
  try {
    const file = join(dir, "sample.go");
    const original = "package main\n\nfunc f() int {\n\treturn 1\n}\n// dup\n// dup\n";
    writeFileSync(file, original);

    // 1. Zero match fails cleanly without touching file.
    assert.throws(
      () => applySafePatch({ file, oldText: "nonexistent", newText: "x" }),
      (err) => err.code === "EZERO"
    );
    assert.equal(readFileSync(file, "utf8"), original);

    // 2. Ambiguous multi-match fails cleanly unless allowMultiple=true.
    assert.throws(
      () => applySafePatch({ file, oldText: "// dup", newText: "// ok" }),
      (err) => err.code === "EAMBIGUOUS"
    );
    assert.equal(readFileSync(file, "utf8"), original);

    // 3. Dry run succeeds without mutating file.
    const dry = applySafePatch({ file, oldText: "return 1", newText: "return 2", dryRun: true });
    assert.equal(dry.status, "dry_run_ok");
    assert.equal(dry.replacements, 1);
    assert.equal(readFileSync(file, "utf8"), original);

    // 4. Unique match patches atomically with zero temp residue.
    const res = applySafePatch({ file, oldText: "return 1", newText: "return 2" });
    assert.equal(res.status, "patched");
    assert.equal(res.replacements, 1);
    assert.notEqual(res.sha256_before, res.sha256_after);
    assert.ok(readFileSync(file, "utf8").includes("return 2"));
    assert.equal(
      readdirSync(dir).filter((n) => n.startsWith(".safe-patch.")).length,
      0
    );
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
