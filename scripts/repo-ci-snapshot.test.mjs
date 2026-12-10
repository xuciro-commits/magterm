import test from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve, dirname } from "node:path";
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

test("the annotated release tag and its commit produce the same exact snapshot", (t) => {
  const repo = mkdtempSync(join(tmpdir(), "magterm-repo-ci-snapshot-"));
  t.after(() => rmSync(repo, { recursive: true, force: true }));
  const git = (...args) => execFileSync(
    "git", ["-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", ...args],
    { cwd: repo, stdio: ["ignore", "pipe", "pipe"], encoding: "utf8" }
  ).trim();
  git("init", "--quiet");
  git("commit", "--quiet", "--allow-empty", "-m", "fixture");
  git("tag", "-a", "v0.0.1", "-m", "fixture");
  const commit = git("rev-parse", "HEAD");
  assert.notEqual(git("rev-parse", "v0.0.1"), commit);

  const byTag = collectRepoCISnapshot({ repo, ref: "v0.0.1", offline: true });
  assert.equal(byTag.commit, commit);
  assert.deepEqual(byTag.exact_tags, ["v0.0.1"]);
  assert.deepEqual(byTag, collectRepoCISnapshot({ repo, ref: commit, offline: true }));
  assert.throws(() => collectRepoCISnapshot({ repo, ref: "HEAD^{tree}", offline: true }));
});
