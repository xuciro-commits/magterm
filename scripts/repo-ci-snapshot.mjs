#!/usr/bin/env node
// Sample S2 (L3 Read-Only Snapshot): Single-call git worktree + exact commit CI & Release status
// Strictly 100% read-only; zero fetch/commit/push/release side effects.

import { execFileSync } from "node:child_process";
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";

function runReadOnly(cmd, args, cwd) {
  return execFileSync(cmd, args, {
    cwd,
    encoding: "utf8",
    stdio: ["ignore", "pipe", "pipe"],
    maxBuffer: 8 << 20,
  }).trim();
}

function tryRun(cmd, args, cwd) {
  try {
    return { ok: true, out: runReadOnly(cmd, args, cwd) };
  } catch (e) {
    return { ok: false, out: "", err: e.message };
  }
}

export function collectRepoCISnapshot({
  repo = process.cwd(),
  ref = "HEAD",
  offline = false,
} = {}) {
  const cwd = resolve(repo);
  const sha = runReadOnly("git", ["rev-parse", "--verify", "--end-of-options", ref + "^{commit}"], cwd);
  const branchRes = tryRun("git", ["branch", "--show-current"], cwd);
  const latestTagRes = tryRun("git", ["describe", "--tags", "--abbrev=0", sha], cwd);
  const pointsAtRes = tryRun("git", ["tag", "--points-at", sha], cwd);
  const statusRaw = runReadOnly("git", ["--no-optional-locks", "status", "--porcelain"], cwd);
  const dirtyLines = statusRaw ? statusRaw.split("\n").filter(Boolean) : [];
  const logRaw = runReadOnly("git", ["log", "-n", "5", "--oneline", sha], cwd);
  const wtRaw = runReadOnly("git", ["worktree", "list", "--porcelain"], cwd);

  const worktrees = [];
  let curWt = null;
  for (const line of wtRaw.split("\n")) {
    if (line.startsWith("worktree ")) {
      if (curWt) worktrees.push(curWt);
      curWt = { path: line.slice(9).trim() };
    } else if (curWt && line.startsWith("HEAD ")) {
      curWt.head = line.slice(5, 17);
    } else if (curWt && line.startsWith("branch ")) {
      curWt.branch = line.slice(7).replace(/^refs\/heads\//, "");
    }
  }
  if (curWt) worktrees.push(curWt);

  const exactTags = pointsAtRes.ok && pointsAtRes.out ? pointsAtRes.out.split("\n").filter(Boolean) : [];
  const latestTag = latestTagRes.ok ? latestTagRes.out : "";

  const snapshot = {
    commit: sha,
    short_commit: sha.slice(0, 7),
    branch: branchRes.ok ? branchRes.out : "",
    exact_tags: exactTags,
    latest_tag: latestTag,
    dirty_count: dirtyLines.length,
    dirty_preview: dirtyLines.slice(0, 10),
    worktree_count: worktrees.length,
    worktrees,
    recent_commits: logRaw ? logRaw.split("\n") : [],
    ci: { queried: false, runs: [] },
    release: { queried: false },
  };

  if (!offline) {
    const ciRes = tryRun(
      "gh",
      [
        "run",
        "list",
        "--commit",
        sha,
        "--limit",
        "5",
        "--json",
        "databaseId,workflowName,status,conclusion,event",
      ],
      cwd
    );
    if (ciRes.ok && ciRes.out) {
      snapshot.ci = {
        queried: true,
        runs: JSON.parse(ciRes.out),
      };
    } else {
      snapshot.ci = { queried: false, reason: "gh_unavailable_or_unauthenticated" };
    }

    const relTag = exactTags[0] || latestTag;
    if (relTag) {
      const relRes = tryRun(
        "gh",
        [
          "release",
          "view",
          relTag,
          "--json",
          "tagName,isDraft,isPrerelease,publishedAt,assets",
        ],
        cwd
      );
      if (relRes.ok && relRes.out) {
        const parsed = JSON.parse(relRes.out);
        snapshot.release = {
          queried: true,
          tag: parsed.tagName,
          matches_commit: exactTags.includes(parsed.tagName),
          draft: Boolean(parsed.isDraft),
          prerelease: Boolean(parsed.isPrerelease),
          published_at: parsed.publishedAt || "",
          asset_count: Array.isArray(parsed.assets) ? parsed.assets.length : 0,
        };
      }
    }
  }
  return snapshot;
}

function cli() {
  const args = process.argv.slice(2);
  let repo = process.cwd();
  let ref = "HEAD";
  let offline = false;
  for (let i = 0; i < args.length; i++) {
    const a = args[i];
    if (a === "--repo" && i + 1 < args.length) repo = args[++i];
    else if (a === "--commit" && i + 1 < args.length) ref = args[++i];
    else if (a === "--offline") offline = true;
    else throw new Error("unknown argument: " + a);
  }
  console.log(JSON.stringify(collectRepoCISnapshot({ repo, ref, offline })));
}

if (import.meta.url === pathToFileURL(process.argv[1] || "").href) {
  try {
    cli();
  } catch (err) {
    console.error(JSON.stringify({ status: "failed", error: err.message }));
    process.exitCode = 1;
  }
}
