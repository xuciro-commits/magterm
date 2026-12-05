import test from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, writeFileSync, readFileSync, readdirSync, rmSync, symlinkSync, lstatSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { applySafePatch } from "./safe-patch.mjs";

test("A15 Sample S3: safe-patch unique match, fatal UTF-8 guard, symlink guard, and expectSha256 conflict", () => {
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

    // 3. Peer-reproduced regression: invalid UTF-8 bytes (0xff 0x61 0x62 0x63) MUST be rejected with zero mutation!
    const badUtf8 = join(dir, "bad_utf8.bin");
    const rawBad = Buffer.from([0xff, 0x61, 0x62, 0x63]);
    writeFileSync(badUtf8, rawBad);
    assert.throws(
      () => applySafePatch({ file: badUtf8, oldText: "abc", newText: "xyz" }),
      (err) => err.code === "EINVALID_UTF8"
    );
    assert.deepEqual(readFileSync(badUtf8), rawBad);

    // 3b. Peer-reproduced regression: UTF-8 BOM (ef bb bf) MUST be preserved intact!
    const bomFile = join(dir, "bom.txt");
    const rawBom = Buffer.from([0xef, 0xbb, 0xbf, 0x61, 0x62, 0x63]);
    writeFileSync(bomFile, rawBom);
    const bomRes = applySafePatch({ file: bomFile, oldText: "abc", newText: "xyz" });
    assert.equal(bomRes.status, "patched");
    assert.deepEqual(readFileSync(bomFile), Buffer.from([0xef, 0xbb, 0xbf, 0x78, 0x79, 0x7a]));

    // 3c. Peer-reproduced regression: NUL binary file and lone surrogate replacement MUST be refused!
    const nulFile = join(dir, "nul.bin");
    const rawNul = Buffer.from([0x61, 0x62, 0x63, 0x00, 0x64]);
    writeFileSync(nulFile, rawNul);
    assert.throws(
      () => applySafePatch({ file: nulFile, oldText: "abc", newText: "xyz" }),
      (err) => err.code === "EBINARY"
    );
    assert.deepEqual(readFileSync(nulFile), rawNul);
    assert.throws(
      () => applySafePatch({ file, oldText: "return 1", newText: "bad-\ud800-surrogate" }),
      (err) => err.code === "EINVALID_UTF8"
    );
    assert.equal(readFileSync(file, "utf8"), original);

    // 4. Peer-reproduced regression: symlink MUST be refused and remain untouched!
    const realTarget = join(dir, "real.txt");
    const symLink = join(dir, "link.txt");
    writeFileSync(realTarget, "abc");
    symlinkSync(realTarget, symLink);
    assert.throws(
      () => applySafePatch({ file: symLink, oldText: "abc", newText: "xyz" }),
      (err) => err.code === "ESYMLINK"
    );
    assert.equal(lstatSync(symLink).isSymbolicLink(), true);
    assert.equal(readFileSync(realTarget, "utf8"), "abc");

    // 5. Optimistic expectSha256 mismatch rejected cleanly.
    assert.throws(
      () => applySafePatch({ file, oldText: "return 1", newText: "return 2", expectSha256: "0".repeat(64) }),
      (err) => err.code === "ECONFLICT"
    );

    // 6. Dry run succeeds without mutating file.
    const dry = applySafePatch({ file, oldText: "return 1", newText: "return 2", dryRun: true });
    assert.equal(dry.status, "dry_run_ok");
    assert.equal(dry.replacements, 1);
    assert.equal(readFileSync(file, "utf8"), original);

    // 7. Unique match with matching expectSha256 patches atomically with zero temp residue.
    const res = applySafePatch({
      file,
      oldText: "return 1",
      newText: "return 2",
      expectSha256: dry.sha256_before,
    });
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
