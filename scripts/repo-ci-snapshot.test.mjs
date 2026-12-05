import test from "node:test";
import assert from "node:assert/strict";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { collectRepoCISnapshot } from "./repo-ci-snapshot.mjs";

test("A14 Sample S2: repo-ci-snapshot offline read-only contract", () => {
  const repoRoot = resolve(dirname(fileURLToPath(import.meta.url)), "..");
  const snap = collectRepoCISnapshot({ repo: repoRoot, ref: "HEAD", offline: true });
  assert.match(snap.commit, /^[0-9a-f]{40}$/);
  assert.equal(snap.short_commit, snap.commit.slice(0, 7));
  assert.ok(snap.worktree_count >= 1);
  assert.ok(Array.isArray(snap.recent_commits) && snap.recent_commits.length >= 1);
  assert.equal(snap.ci.queried, false);
  assert.equal(snap.release.queried, false);
});
