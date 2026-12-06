import assert from "node:assert/strict";
import test from "node:test";
import { createIssueMiningDrawer } from "../internal/gateway/web/modules/issue-mining.js";

function makeMiniDOM() {
  class MiniEl {
    constructor(tag) {
      this.tagName = tag.toUpperCase();
      this.className = "";
      this.textContent = "";
      this.hidden = false;
      this.disabled = false;
      this.open = false;
      this.value = "";
      this.name = "";
      this.placeholder = "";
      this.required = false;
      this.type = "";
      this.children = [];
      this.onclick = null;
      this.onsubmit = null;
    }
    append(...nodes) {
      for (const n of nodes) {
        if (n != null) this.children.push(typeof n === "string" ? { textContent: n, children: [] } : n);
      }
    }
    replaceChildren(...nodes) {
      this.children = [];
      this.append(...nodes);
    }
    reset() {
      const walk = (n) => {
        if ("value" in n) n.value = "";
        for (const c of n.children || []) walk(c);
      };
      walk(this);
    }
    findAll(pred, out = []) {
      if (pred(this)) out.push(this);
      for (const c of this.children || []) {
        if (c && typeof c.findAll === "function") c.findAll(pred, out);
      }
      return out;
    }
    allText() {
      return [this.textContent || "", ...(this.children || []).map((c) => (c.allText ? c.allText() : c.textContent || ""))].join(" ");
    }
  }
  return { createElement: (tag) => new MiniEl(tag) };
}

test("issue-mining drawer renders candidates, observed_use/zombie badges, and executes approve/merge/reject actions", async () => {
  const prevDoc = globalThis.document;
  globalThis.document = makeMiniDOM();
  try {
    const calls = [];
    const opened = [];
    const notices = [];
    let suppressed = false;

    const request = async (path, method = "GET", body) => {
      calls.push({ path, method, body });
      if (path.startsWith("/issues/mining")) {
        return {
          workspace: "ws1",
          report: {
            scan_elapsed_ms: 18,
            suppressed_count: suppressed ? 1 : 0,
            snapshot: { total_jobs: 120, recognized_jobs: 110, bound_jobs: 84, mcp_jobs_count: 6 },
            candidates: suppressed
              ? []
              : [
                  {
                    fingerprint: "cmfp_0123456789abcdef",
                    behavior_family: "transfer.verified_copy",
                    title: "可靠文件传输",
                    direction: "positive_pattern",
                    evidence_grade: "E1",
                    recommended_tier: "L1_discovery",
                    tier_rationale: "优先复用既有标准脚本",
                    support_samples: 9,
                    distinct_scopes: 2,
                    representative_steps: ["file.transfer", "file.checksum"],
                    reverse_lookup: [{ layer: "L3_script", asset_id: "scripts/verified-transfer.mjs", status: "needs_discoverability", summary: "已存在脚本" }],
                  },
                ],
            asset_metabolism: [
              { asset_id: "verified-transfer", tier: "L3_script", hits: 4, failures: 0, manual_bypasses: 0, status: "observed_use", advice: "识别到资产调用样本" },
            ],
          },
          assets: [
            { id: "verified-transfer", tier: "L3_script", title: "跨节点传输", call_template: 'exec(argv=["node","scripts/verified-transfer.mjs"])', enabled: true },
          ],
        };
      }
      if (path === "/issues" && method === "POST") {
        return { issue: { id: "mm_cand1", seq: 42 } };
      }
      if (path.startsWith("/issues/mm_cand1") && method === "PATCH") {
        if (body?.action === "review" && body?.review_state === "rejected") suppressed = true;
        return { id: "mm_cand1" };
      }
      return {};
    };

    const drawer = createIssueMiningDrawer({
      request,
      notify: (msg) => notices.push(msg),
      onOpenIssue: (id) => opened.push(id),
    });

    assert.equal(drawer.element.hidden, true);
    await drawer.refresh("ws1");
    const txt = drawer.element.allText();
    assert.match(txt, /9 支撑样本/);
    assert.match(txt, /已命中/);

    const btns = drawer.element.findAll((n) => n.tagName === "BUTTON");
    const approveBtn = btns.find((b) => b.textContent === "准入立项");
    await approveBtn.onclick();
    assert.deepEqual(opened, ["mm_cand1"]);

    const inputs = drawer.element.findAll((n) => n.tagName === "INPUT");
    const seqInp = inputs.find((i) => i.placeholder === "#编号");
    seqInp.value = "#18";
    const mergeBtn = drawer.element.findAll((n) => n.tagName === "BUTTON").find((b) => b.textContent === "并入已有 Issue");
    await mergeBtn.onclick();
    assert.ok(calls.some((c) => c.method === "PATCH" && c.body?.action === "link" && c.body?.relation_kind === "batch" && c.body?.target_id === "#18"));

    const rejectBtn = drawer.element.findAll((n) => n.tagName === "BUTTON").find((b) => b.textContent === "拒绝不再报");
    await rejectBtn.onclick();
    assert.match(drawer.element.allText(), /当前无待审阅沉淀候选/);
    assert.ok(notices.length >= 3);
  } finally {
    globalThis.document = prevDoc;
  }
});
