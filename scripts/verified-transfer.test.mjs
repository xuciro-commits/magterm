import test from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, writeFileSync, readFileSync, readdirSync, rmSync, symlinkSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createHash, randomBytes } from "node:crypto";
import { verifiedTransfer } from "./verified-transfer.mjs";

const sha = (buf) => createHash("sha256").update(buf).digest("hex");

test("A13 Sample S1: verified transfer normal, idempotent, clobber guard, checksum & symlink negative cases", async () => {
  const dir = mkdtempSync(join(tmpdir(), "magterm-vt-"));
  try {
    const srcSmall = join(dir, "clip_holdout_3.bin");
    const dst = join(dir, "dest", "clip_holdout_3.bin");
    const payload = randomBytes(64 * 1024);
    writeFileSync(srcSmall, payload);

    // 1. Fresh transfer succeeds with matching SHA256 and zero temp residue.
    const r1 = await verifiedTransfer({ src: srcSmall, dst });
    assert.equal(r1.status, "transferred");
    assert.equal(r1.transferred, true);
    assert.equal(r1.src_sha256, r1.dst_sha256);
    assert.equal(r1.size_bytes, payload.length);
    assert.equal(r1.temp_cleaned, true);
    assert.deepEqual(readFileSync(dst), payload);
    assert.equal(
      readdirSync(join(dir, "dest")).filter((n) => n.startsWith(".verified-stage.")).length,
      0
    );

    // 2. Repeat transfer on identical destination is idempotent skip (no re-copy).
    const r2 = await verifiedTransfer({ src: srcSmall, dst });
    assert.equal(r2.status, "already_identical");
    assert.equal(r2.transferred, false);
    assert.equal(r2.src_sha256, r2.dst_sha256);

    // 3. Peer-reproduced regression: src='aaaa', dst='bbbb', expectSha256=hash('bbbb') MUST reject with ECHECKSUM!
    const srcA = join(dir, "a.txt");
    const dstB = join(dir, "b.txt");
    writeFileSync(srcA, "aaaa");
    writeFileSync(dstB, "bbbb");
    await assert.rejects(
      () => verifiedTransfer({ src: srcA, dst: dstB, expectSha256: sha(Buffer.from("bbbb")) }),
      (err) => err.code === "ECHECKSUM"
    );
    assert.equal(readFileSync(dstB, "utf8"), "bbbb");

    // 4. Different source targeting existing destination refuses clobber by default.
    const srcDiff = join(dir, "clip_different.bin");
    writeFileSync(srcDiff, randomBytes(1024));
    await assert.rejects(
      () => verifiedTransfer({ src: srcDiff, dst }),
      (err) => err.code === "EEXIST_DIFF"
    );
    assert.deepEqual(readFileSync(dst), payload);

    // 5. Symlink destination or source refused.
    const symDst = join(dir, "sym_dst.bin");
    symlinkSync(dst, symDst);
    await assert.rejects(
      () => verifiedTransfer({ src: srcSmall, dst: symDst, overwrite: true }),
      (err) => err.code === "ESYMLINK"
    );

    // 6. Mismatched expectSha256 aborts before touching destination and leaves zero residue.
    const dstCorrupt = join(dir, "dest", "corrupt_target.bin");
    await assert.rejects(
      () =>
        verifiedTransfer({
          src: srcSmall,
          dst: dstCorrupt,
          expectSha256: "0".repeat(64),
        }),
      (err) => err.code === "ECHECKSUM"
    );
    assert.equal(
      readdirSync(join(dir, "dest")).filter((n) => n.includes("corrupt_target")).length,
      0
    );
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
