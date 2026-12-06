// Native capability-mining & asset-metabolism drawer for the Owner Issues surface.
const HEALTH_META = {
  observed_use: ["已命中", "is-healthy"],
  healthy: ["健康", "is-healthy"],
  zombie_zero_hit: ["零命中", "is-warning"],
  degraded_high_fallback: ["高回退", "is-danger"],
  observation_window_unknown: ["待观测", "is-muted"],
};

function el(tag, cls, text) {
  const node = document.createElement(tag);
  if (tag === "button") node.type = "button";
  if (cls) node.className = cls;
  if (text !== undefined && text !== null) node.textContent = String(text);
  return node;
}

const splitList = (raw) => String(raw || "").split(/[,，\n]/).map((s) => s.trim()).filter(Boolean);
const supportCount = (c) => c?.support_samples ?? c?.independent_instances ?? 0;

function buildCandidateBody(c) {
  const steps = (c.representative_steps || []).join(" -> ") || "无";
  const lines = [
    "## 能力挖掘沉淀候选",
    `- **行为族**: \`${c.behavior_family || "-"}\` (${c.direction || "-"})`,
    `- **推荐层级 / 证据等级**: \`${c.recommended_tier || "-"}\` / \`${c.evidence_grade || "-"}\``,
    `- **支撑样本**: ${supportCount(c)} 个支撑样本，跨 ${c.distinct_scopes ?? 0} 个作用域`,
    `- **典型步骤链**: \`${steps}\``,
    `- **定级依据**: ${c.tier_rationale || "无"}`,
  ];
  (c.reverse_lookup || []).forEach((r, i) => {
    if (!i) lines.push("### 既有资产反查");
    lines.push(`- [${r.layer}] \`${r.asset_id}\` (${r.status}): ${r.summary || ""}`);
  });
  (c.counterexamples || []).forEach((x, i) => {
    if (!i) lines.push("### 边界与反例约束");
    lines.push(`- [${x.disposition}] \`${x.rule}\`: ${x.reason || ""}`);
  });
  return lines.join("\n");
}

export function createIssueMiningDrawer({ request, notify, onOpenIssue }) {
  let workspace = "";
  let resolvedWorkspace = "";
  const element = el("section", "im-drawer");
  element.hidden = true;

  const headMeta = el("span", "im-meta");
  const refreshBtn = el("button", "im-btn", "刷新扫描");
  const closeBtn = el("button", "im-btn", "收起");
  const headRight = el("div", "im-row");
  headRight.append(headMeta, refreshBtn, closeBtn);
  const header = el("header", "im-header");
  header.append(el("strong", "im-title", "只读能力挖掘与资产代谢"), headRight);
  const snapBar = el("div", "im-snap");
  const candBox = el("div", "im-section");
  const assetBox = el("div", "im-section");

  async function withBusy(ctrls, fn) {
    ctrls.forEach((c) => { c.disabled = true; });
    try { await fn(); } catch (err) { notify?.(err?.message || String(err)); }
    finally { ctrls.forEach((c) => { c.disabled = false; }); }
  }

  async function ensureCandidateIssue(c, review_state) {
    const r = await request("/issues", "POST", {
      title: "[沉淀候选] " + (c.title || c.behavior_family || c.fingerprint),
      body: buildCandidateBody(c), kind: "idea",
      labels: ["capability-mining", String(c.recommended_tier || "l1_discovery").toLowerCase()],
      workspace: workspace || resolvedWorkspace, review_state, candidate_fingerprint: c.fingerprint,
    });
    const id = r?.issue?.id ?? r?.id;
    if (!id) throw new Error("创建候选 Issue 失败：未返回 ID");
    return id;
  }

  function renderCandidate(c) {
    const card = el("article", "im-card");
    const top = el("div", "im-row im-wrap");
    top.append(
      el("span", "im-badge is-accent", c.recommended_tier || "L1"),
      el("span", "im-badge", c.evidence_grade || "E0"),
      el("strong", "im-card-title", c.title || c.behavior_family),
      el("code", "im-code", c.behavior_family || "")
    );
    const scopeText = `${supportCount(c)} 支撑样本 · ${c.distinct_scopes ?? 0} 作用域 · ${c.direction || "-"}`;
    card.append(top, el("div", "im-meta", scopeText), el("p", "im-desc", c.tier_rationale || ""));
    if (c.representative_steps?.length) card.append(el("div", "im-steps", "步骤链: " + c.representative_steps.join(" → ")));
    (c.reverse_lookup || []).forEach((r) => card.append(el("div", "im-note", `反查 [${r.layer}] ${r.asset_id} (${r.status}): ${r.summary || ""}`)));
    (c.counterexamples || []).forEach((x) => card.append(el("div", "im-note is-warn", `约束 [${x.disposition}] ${x.rule}: ${x.reason || ""}`)));

    const approveBtn = el("button", "im-btn is-primary", "准入立项");
    const seqInput = el("input", "im-input im-seq");
    seqInput.placeholder = "#编号";
    const mergeBtn = el("button", "im-btn", "并入已有 Issue");
    const rejectBtn = el("button", "im-btn is-danger", "拒绝不再报");
    const ctrls = [approveBtn, seqInput, mergeBtn, rejectBtn];

    approveBtn.onclick = () => withBusy(ctrls, async () => {
      const id = await ensureCandidateIssue(c, "approved");
      notify?.("已准入立项");
      onOpenIssue?.(id);
      await refresh();
    });
    mergeBtn.onclick = () => withBusy(ctrls, async () => {
      const targetSeqInput = seqInput.value.trim();
      if (!targetSeqInput) return notify?.("请输入目标 #编号");
      const id = await ensureCandidateIssue(c, "approved");
      await request(`/issues/${encodeURIComponent(id)}`, "PATCH", { action: "link", relation_kind: "batch", target_id: targetSeqInput });
      notify?.(`已并入 ${targetSeqInput}`);
      await refresh();
    });
    rejectBtn.onclick = () => withBusy(ctrls, async () => {
      const id = await ensureCandidateIssue(c, "pending");
      await request(`/issues/${encodeURIComponent(id)}`, "PATCH", {
        action: "review", review_state: "rejected", evidence: "控制台能力挖掘审阅：拒绝并抑制重复上报",
      });
      notify?.("已拒绝并按工作区抑制重复上报");
      await refresh();
    });
    const actions = el("div", "im-actions");
    actions.append(approveBtn, seqInput, mergeBtn, rejectBtn);
    card.append(actions);
    return card;
  }

  function renderAsset(a, meta) {
    const row = el("div", `im-asset${a.enabled ? "" : " is-off"}`);
    const [hLabel, hCls] = (meta && HEALTH_META[meta.status]) || ["未统计", "is-muted"];
    const left = el("div", "im-asset-main");
    const head = el("div", "im-row im-wrap");
    head.append(el("span", `im-badge ${hCls}`, hLabel), el("strong", "", a.title || a.id), el("code", "im-code", `${a.tier || "-"} · ${a.id}`));
    left.append(head);
    if (a.call_template) left.append(el("code", "im-tpl", a.call_template));
    if (meta) {
      const stat = `命中 ${meta.hits ?? 0} · 失败 ${meta.failures ?? 0} · 绕过 ${meta.manual_bypasses ?? 0}`;
      left.append(el("div", "im-meta", meta.advice ? `${stat} · ${meta.advice}` : stat));
    }
    const toggleBtn = el("button", "im-btn", a.enabled ? "停用" : "启用");
    toggleBtn.onclick = () => withBusy([toggleBtn], async () => {
      const next = !a.enabled;
      await request(`/issues/assets/${encodeURIComponent(a.id)}`, "PATCH", { enabled: next });
      notify?.(`资产已${next ? "启用" : "停用"}`);
      await refresh();
    });
    row.append(left, toggleBtn);
    return row;
  }

  function buildRegForm() {
    const details = el("details", "im-reg");
    details.append(el("summary", "im-reg-sum", "登记沉淀资产入库（自动投影至 Catalog 供 AI 发现）"));
    const form = el("form", "im-form");
    const specs = [
      ["id", "资产 ID *", "如 verified-transfer", true], ["tier", "层级 *", "L1_discovery / L3_script / L4_skill", true],
      ["workspace", "工作区", "留空为全局资产", false], ["title", "标题 *", "简明能力名称", true],
      ["summary", "摘要", "适用场景与边界", false], ["call_template", "调用模板 *", 'exec(argv=["node","scripts/..."])', true],
      ["terms", "检索词", "逗号分隔", false], ["match_substrings", "匹配脚本名", "逗号分隔", false],
      ["replaces_families", "替代行为族", "逗号分隔", false],
    ];
    const inputs = {};
    for (const [k, label, ph, req] of specs) {
      const wrap = el("label", "im-field");
      const inp = el("input", "im-input");
      inp.name = k; inp.placeholder = ph; inp.required = req;
      inputs[k] = inp;
      wrap.append(el("span", "", label), inp);
      form.append(wrap);
    }
    const submitBtn = el("button", "im-btn is-primary", "入库并启用");
    submitBtn.type = "submit";
    form.append(submitBtn);
    form.onsubmit = (e) => {
      e.preventDefault();
      const v = (k) => inputs[k].value.trim();
      withBusy([submitBtn], async () => {
        await request("/issues/assets", "POST", {
          id: v("id"), workspace: v("workspace"), tier: v("tier"), title: v("title"),
          summary: v("summary"), call_template: v("call_template"),
          terms: splitList(v("terms")), match_substrings: splitList(v("match_substrings")),
          replaces_families: splitList(v("replaces_families")), enabled: true,
        });
        form.reset(); details.open = false;
        notify?.("沉淀资产已登记并同步至 Catalog");
        await refresh();
      });
    };
    details.append(form);
    return details;
  }

  async function refresh(nextWs) {
    if (typeof nextWs === "string") workspace = nextWs;
    await withBusy([refreshBtn], async () => {
      const data = await request(`/issues/mining?workspace=${encodeURIComponent(workspace)}`);
      resolvedWorkspace = data?.workspace || workspace;
      const rep = data?.report || {};
      const s = rep.snapshot || {};
      headMeta.textContent = `只读扫描 ${rep.scan_elapsed_ms ?? 0}ms · 已抑制 ${rep.suppressed_count ?? 0}`;
      snapBar.replaceChildren(
        el("span", "im-stat", `总任务 ${s.total_jobs ?? 0}`), el("span", "im-stat", `已识别 ${s.recognized_jobs ?? 0}`),
        el("span", "im-stat", `已绑定 ${s.bound_jobs ?? 0}`), el("span", "im-stat", `MCP ${s.mcp_jobs_count ?? 0}`)
      );
      const cands = rep.candidates || [];
      candBox.replaceChildren(el("h4", "im-sub", `沉淀候选 (${cands.length})`), ...(cands.length ? cands.map(renderCandidate) : [el("div", "im-empty", "当前无待审阅沉淀候选")]));
      const metaMap = new Map((rep.asset_metabolism || []).map((m) => [m.asset_id, m]));
      const assets = data?.assets || [];
      assetBox.replaceChildren(el("h4", "im-sub", `已登记资产与代谢 (${assets.length})`), ...(assets.length ? assets.map((a) => renderAsset(a, metaMap.get(a.id))) : [el("div", "im-empty", "暂无已登记沉淀资产")]));
    });
  }

  function toggle(arg1, arg2) {
    if (typeof arg1 === "string") workspace = arg1;
    const force = typeof arg1 === "boolean" ? arg1 : typeof arg2 === "boolean" ? arg2 : undefined;
    element.hidden = force !== undefined ? !force : !element.hidden;
    if (!element.hidden) refresh();
    return !element.hidden;
  }

  refreshBtn.onclick = () => refresh();
  closeBtn.onclick = () => toggle(false);
  element.append(header, snapBar, candBox, assetBox, buildRegForm());
  return { element, toggle, refresh };
}
