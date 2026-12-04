// 库：MCP 服务、技能与桌面授权的列表、表单与绑定。
// 主文件只注入依赖并调用返回的方法；本区的状态与事件绑定都收在这里。
import {agentPresets} from "./agents.js";
import {active, brandIcon, node} from "./dom.js";
import {skillDisplayInfo} from "./library.js";

export function createCapabilities({api, showError, storageView, syncNavigation, toast, getMe, getToken, getCurrentPanel, setCurrentView}) {
  const $ = id => document.getElementById(id);

  /* ==================== LIBRARY: MCP SERVERS, SKILLS & CUA GRANTS ==================== */
  let capData = null, capEpoch = 0, libTab = "mcp", skillData = [], skillPending = null, sharedMCP = [], mcpEditing = null;
  const skillExpanded = new Set(), mcpExpanded = new Set(), mcpProbes = new Map(), oauthDrafts = new Map();

  function capButton(label, fn) {
    const b = node("button", label, "secondary");
    b.type = "button";
    b.onclick = async () => { b.disabled = true; try { await fn(); } catch (e) { showError(e); } finally { b.disabled = false; } };
    return b;
  }
  function capFillSelect(el, items) {
    const prior = el.value; el.replaceChildren();
    for (const [id, label] of items) { const o = node("option", label); o.value = id; el.append(o); }
    if (items.some(([id]) => id === prior)) el.value = prior;
  }
  function skillSwitch(label, on, change) {
    const b = node("button", undefined, "lib-switch" + (on ? " on" : ""));
    b.type = "button"; b.setAttribute("role", "switch"); b.setAttribute("aria-label", label); b.setAttribute("aria-checked", String(on)); b.append(node("i"));
    b.onclick = async () => { b.disabled = true; try { await change(); await refreshCapabilities(); } catch (e) { showError(e); b.disabled = false; } };
    return b;
  }

  async function refreshCapabilities() {
    if (!getMe()?.admin) return;
    const epoch = ++capEpoch, t = getToken();
    const [d, skills, servers] = await Promise.all([api("/capabilities"), api("/skills"), api("/mcp-servers")]);
    if (epoch !== capEpoch || getToken() !== t || !getMe()?.admin) return;
    capData = d; skillData = skills; sharedMCP = servers;
    capFillSelect($("cap-node"), d.nodes.map(x => [x, x === "local" ? "本机 (local)" : x]));
    $("badge-capabilities").textContent = d.bindings.filter(b => b.enabled).length + servers.filter(s => s.enabled).length;
    renderCapabilityBindings(); renderCapabilityGrants(); renderSkillsLibrary(); renderSharedMCP();
  }

  function selectLibraryTab(tab) {
    libTab = tab;
    $("mcp-library").hidden = tab !== "mcp";
    if (getCurrentPanel() === "capabilities") { setCurrentView(tab); syncNavigation(); }
    if ($("cap-lib-head")) $("cap-lib-head").hidden = (tab === "agents" || tab === "system");
    $("cap-library-pane").hidden = tab !== "mcp";
    $("cap-agent-pane").hidden = tab !== "agents";
    $("cap-skills-pane").hidden = tab !== "skills";
    if ($("cap-system-pane")) $("cap-system-pane").hidden = tab !== "system";
    if (tab === "system") storageView.refreshStorage().catch(() => {});
    if (capData) { renderCapabilityBindings(); if (tab === "skills") renderSkillsLibrary(); if (tab === "mcp") renderSharedMCP(); }
  }

  function resourceRuntimeDetail(resource, target) {
    const box = node("div", undefined, "cap-muted");
    const leases = (capData?.runtime || []).filter(x => x.resource === resource && x.node === target);
    if (!leases.length) { box.textContent = "运行态 · 无活动连接"; return box; }
    for (const l of leases) {
      const labels = { queued: "排队", connecting: "连接中", active: "调用中", idle: "空闲复用", disconnected: "已断开" };
      box.append(node("div", [l.actor, labels[l.state] || l.state, l.server_name, l.server_version].filter(Boolean).join(" · ")));
    }
    return box;
  }

  function renderCapabilityBindings() {
    if (!capData) return;
    const target = $("cap-node").value, box = $("cap-list"); box.replaceChildren();
    const q = $("cap-search").value.trim().toLowerCase(), enabledOnly = $("cap-enabled-only").checked;
    const items = capData.catalog.filter(d => {
      const b = capData.bindings.find(x => x.id === d.id && x.node === target);
      return (!enabledOnly || b?.enabled) && (!q || (d.name + " " + d.description + " " + d.id).toLowerCase().includes(q));
    });
    for (const d of items) {
      const b = capData.bindings.find(x => x.id === d.id && x.node === target);
      const group = node("div", undefined, "cap-item"), row = node("div", undefined, "cap-row"), who = node("div", undefined, "cap-who");
      const head = node("div", undefined, "cap-title");
      head.append(node("strong", d.name), node("span", "系统内置能力", "tag"));
      who.append(head, node("div", d.description, "cap-muted"));
      const sw = skillSwitch(d.name + " " + target + " 启用", !!b?.enabled, () => api("/capabilities/binding", "PUT", { id: d.id, node: target, enabled: !b?.enabled }));
      row.append(who, sw); group.append(row); box.append(group);
    }
  }
  $("cap-search").oninput = () => { renderCapabilityBindings(); renderSharedMCP(); };
  $("cap-enabled-only").onchange = () => { renderCapabilityBindings(); renderSharedMCP(); };
  $("cap-node").onchange = () => { renderCapabilityBindings(); renderCapabilityGrants(); };
  $("cap-refresh").onclick = () => refreshCapabilities().catch(showError);

  function renderCapabilityGrants() {
    const box = $("cap-grants"); box.replaceChildren();
    const target = $("cap-node")?.value || "local";
    const bound = capData.bindings.some(x => x.id === "cua-driver" && x.node === target && x.enabled);
    for (const c of capData.clients.filter(x => !x.revoked)) {
      const row = node("div", undefined, "cap-row"), who = node("div", undefined, "cap-who");
      who.append(node("strong", c.label || c.name), node("div", "节点 " + target + " · 默认目录 " + c.workspace, "cap-muted"));
      const on = target === "local" ? !!capData.grants[c.name] : !!(capData.grants_by_node?.[c.name]?.[target]);
      const sw = skillSwitch(c.name + " Cua 授权", on, () => api("/capabilities/grant", "PUT", { actor: c.name, node: target, enabled: !on }));
      sw.disabled = !bound;
      const preset = agentPresets.find(a => a.defaultId === c.name);
      row.append(brandIcon(preset?.icon || "", { mono: !!preset?.mono, tile: !!preset?.tile }), who, sw);
      box.append(row);
    }
    $("cap-test").disabled = !bound;
  }
  $("cap-test").onclick = async () => {
    const b = $("cap-test"), status = $("cap-test-status"); b.disabled = true; status.hidden = false; status.textContent = "正在检查…";
    try {
      const r = await api("/tools/exec", "POST", { node: "local", capability: "cua-driver", operation: "list_windows", arguments: { on_screen_only: true } });
      status.textContent = r.is_error ? "暂不可用" : "检查通过 · 可后台读取窗口";
      $("cap-test-output").hidden = false; $("cap-test-output").textContent = r.text || "";
    } catch (e) {
      status.textContent = "检查失败"; $("cap-test-output").hidden = false; $("cap-test-output").textContent = e.message || String(e);
    } finally { b.disabled = false; }
  };

  const skillPackageExpanded = new Set(["@builtin"]);
  function renderSkillsLibrary() {
    const box = $("skill-list"); box.replaceChildren();
    const q = $("skill-search").value.trim().toLowerCase();
    const groups = new Map();
    for (const s of skillData || []) {
      const key = s.source?.package || (s.builtin ? "@builtin" : s.source?.path ? "@local" : "@manual");
      if (!groups.has(key)) groups.set(key, []);
      groups.get(key).push(s);
    }
    const labels = {"@builtin":"Magterm 内置", "@local":"本机独立技能", "@manual":"手动导入"};
    const ordered = [...groups].sort(([a],[b]) => a === "@builtin" ? -1 : b === "@builtin" ? 1 : a.localeCompare(b));
    for (const [key, members] of ordered) {
      const title = labels[key] || key.split("/").pop();
      const packageMatch = (key + " " + title).toLowerCase().includes(q);
      const matched = members.filter(s => {
        const info = skillDisplayInfo(s.entry.frontmatter.name, s.entry.frontmatter.description);
        return packageMatch || (s.entry.frontmatter.name + " " + s.entry.frontmatter.description + " " + info.title + " " + info.desc).toLowerCase().includes(q);
      }).sort((a,b) => a.entry.frontmatter.name.localeCompare(b.entry.frontmatter.name));
      if (!matched.length) continue;
      const open = !!q || skillPackageExpanded.has(key);
      const group = node("div", undefined, "cap-item skill-package");
      const header = node("div", undefined, "cap-row");
      const who = node("div", undefined, "cap-who");
      const expand = capButton((open ? "▾ " : "▸ ") + title, () => {
        if (skillPackageExpanded.has(key)) skillPackageExpanded.delete(key); else skillPackageExpanded.add(key);
        renderSkillsLibrary();
      });
      const count = members.filter(s => s.enabled).length;
      const commits = [...new Set(members.map(s => s.source?.commit).filter(Boolean))];
      const subtitle = [labels[key] ? "" : key, members.length + " 个技能 · " + count + " 已启用", commits.length === 1 ? commits[0].slice(0,8) : commits.length ? "混合版本" : "", members.some(s=>s.source?.missing) ? "部分或全部原文件已移除" : ""].filter(Boolean).join(" · ");
      who.append(expand, node("div", subtitle, "cap-muted"));
      header.append(who);
      if (!labels[key]) {
        const actions = node("div", undefined, "cap-controls");
        const setEnabled = async enabled => {
          try { await api("/skills/package", "PUT", {package:key, enabled}); await refreshCapabilities(); } catch(e) {showError(e);}
        };
        if (count < members.length) actions.append(capButton("全部启用", () => setEnabled(true)));
        if (count > 0) actions.append(capButton("全部停用", () => setEnabled(false)));
        if (members.some(s=>s.source?.missing)) actions.append(capButton("清理已卸载副本", async () => {
          if (!confirm("只清理原文件已移除的 Magterm 技能副本，不删除电脑文件。继续？")) return;
          try { await api("/skills/package/remove-missing","POST",{package:key}); await refreshCapabilities(); } catch(e) {showError(e);}
        }));
        header.append(actions);
      }
      group.append(header); box.append(group);
      if (!open) continue;
      if (!labels[key]) {
        const controls = node("div", undefined, "cap-detail");
        controls.append(node("div", "整包分配给 AI（保留单项调整）", "cap-muted"));
        for (const c of (capData?.clients || []).filter(c => !c.revoked)) {
          const row = node("div", undefined, "cap-row");
          const n = members.filter(s => s.agents.includes(c.name)).length;
          row.append(node("span", (c.label || c.name) + " · " + n + "/" + members.length));
          const setGrant = async enabled => {
            try { await api("/skills/package/grant","PUT",{package:key,actor:c.name,enabled}); await refreshCapabilities(); } catch(e) {showError(e);}
          };
          if(n<members.length) row.append(capButton("全部分配",()=>setGrant(true)));
          if(n>0) row.append(capButton("全部取消",()=>setGrant(false)));
          controls.append(row);
        }
        group.append(controls);
      }
      const list = node("div", undefined, "cap-detail");
      for (const s of matched) renderSkillRow(list,s);
      group.append(list);
    }
    if (!box.childNodes.length) box.append(node("div", "没有符合条件的技能", "cap-empty"));
  }

  function renderSkillRow(box,s) {
      const { name, description } = s.entry.frontmatter;
      const info = skillDisplayInfo(name, description);
      const group = node("div", undefined, "cap-item"), r = node("div", undefined, "cap-row"), who = node("div", undefined, "cap-who"), title = node("div", undefined, "cap-title");
      title.append(node("strong", info.title), node("span", s.builtin ? "官方内置" : s.source?.missing ? "原文件已移除" : s.source?.path ? "本机同步" : "我导入的", "tag"));
      who.append(title, node("div", info.desc, "cap-muted"), node("div", (s.enabled ? "已开启" : "已关闭") + " · 已开放给 " + s.agents.length + " 个 AI 软件", "cap-muted"));
      const actions = node("div", undefined, "cap-controls");
      actions.append(
        capButton(skillExpanded.has(s.id) ? "收起" : "分配给哪些 AI ›", async () => { if (skillExpanded.has(s.id)) skillExpanded.delete(s.id); else skillExpanded.add(s.id); renderSkillsLibrary(); }),
        skillSwitch(info.title + " 启用", s.enabled, () => api("/skills/" + s.id, "PUT", { enabled: !s.enabled }))
      );
      r.append(who, actions); group.append(r);
      if (skillExpanded.has(s.id)) {
        const detail = node("div", undefined, "cap-detail");
        detail.append(node("strong", "允许哪些 AI 使用这项技能"));
        for (const c of (capData?.clients || []).filter(c => !c.revoked)) {
          const line = node("div", undefined, "cap-row"), on = s.agents.includes(c.name);
          line.append(node("span", c.label || c.name), skillSwitch(name + " 分配给 " + c.name, on, () => api("/skills/" + s.id + "/grant", "PUT", { actor: c.name, enabled: !on })));
          detail.append(line);
        }
        if (s.source?.path && !s.source?.missing) {
          detail.append(node("div", "来源：" + s.source.path + " · 由安装器管理；可停用，不会删除原始文件。", "cap-muted"));
        } else if (!s.builtin) {
          detail.append(capButton("移除技能", async () => { if (!confirm("移除此技能？")) return; await api("/skills/" + s.id, "DELETE"); await refreshCapabilities(); }));
        }
        group.append(detail);
      }
      box.append(group);
  }
  $("skill-search").oninput = renderSkillsLibrary;
  $("skill-add").onclick = () => { $("skill-folder").value = ""; $("skill-folder").click(); };
  $("skill-folder").onchange = () => {
    const fs = [...$("skill-folder").files]; if (!fs.length) return;
    const folder = fs[0].webkitRelativePath.split("/")[0];
    if (!folder || fs.length > 512) { showError(Error("请选择有效的技能目录")); return; }
    skillPending = { folder, fs };
    $("skill-import-preview").hidden = false;
    $("skill-import-summary").textContent = folder + " · " + fs.length + " 个文件";
    $("skill-import-files").textContent = fs.map(f => f.webkitRelativePath.slice(folder.length + 1) + " · " + f.size + " B").join("\n");
  };
  $("skill-import-cancel").onclick = () => { skillPending = null; $("skill-import-preview").hidden = true; };
  $("skill-import-confirm").onclick = async () => {
    if (!skillPending) return;
    const b = $("skill-import-confirm"), pending = skillPending; b.disabled = true;
    try {
      const files = Object.create(null);
      for (const f of pending.fs) {
        const data = new Uint8Array(await f.arrayBuffer());
        let text = "";
        for (let i = 0; i < data.length; i += 16384) text += String.fromCharCode(...data.subarray(i, i + 16384));
        files[f.webkitRelativePath.slice(pending.folder.length + 1)] = btoa(text);
      }
      await api("/skills/import", "POST", { folder: pending.folder, files });
      skillPending = null; $("skill-import-preview").hidden = true; await refreshCapabilities(); toast("技能已导入");
    } catch (e) { showError(e); } finally { b.disabled = false; }
  };

  function oauthPanel(s) {
    const outer = node("div", undefined, "editor-card"), status = node("div", undefined, "cap-muted");
    const names = { pending: "等待浏览器授权", authorized: "已授权", refreshable: "可自动刷新", reauthorize: "需要重新授权" };
    status.textContent = "OAuth · " + (names[s.oauth_status] || "未配置");
    outer.append(status);
    const link = oauthDrafts.get(s.id);
    if (link && s.oauth_status === "pending") {
      const a = document.createElement("a"); a.href = link; a.target = "_blank"; a.rel = "noopener noreferrer"; a.textContent = "打开授权页面"; outer.append(a);
    }
    const form = document.createElement("form"); form.hidden = true;
    const field = (title, ph) => { const l = document.createElement("label"); l.textContent = title; const i = document.createElement("input"); i.placeholder = ph; l.append(i); form.append(l); return i; };
    const issuer = field("Issuer", "https://auth.example.com"), client = field("Client ID", "client-id"), scope = field("Scope（可选）", "read");
    issuer.required = true; client.required = true;
    const start = node("button", "生成授权链接", "primary"); start.type = "submit"; form.append(start);
    const configure = capButton(s.oauth_status ? "重新授权" : "配置 OAuth", async () => {
      const state = await api("/mcp-servers/" + s.id + "/oauth");
      issuer.value = state.issuer || ""; client.value = state.client_id || ""; scope.value = state.scope || "";
      form.hidden = false;
    });
    configure.disabled = s.enabled;
    outer.append(configure, form);
    form.onsubmit = async e => {
      e.preventDefault(); start.disabled = true;
      try {
        const result = await api("/mcp-servers/" + s.id + "/oauth", "POST", { revision: s.revision, issuer: issuer.value.trim(), client_id: client.value.trim(), scope: scope.value.trim() });
        oauthDrafts.set(s.id, result.authorization_url); await refreshCapabilities(); toast("请打开授权页面完成登录");
      } catch (err) { showError(err); } finally { start.disabled = false; }
    };
    if (s.oauth_status) {
      outer.append(capButton("解除 OAuth", async () => {
        await api("/mcp-servers/" + s.id + "/oauth", "DELETE", { revision: s.revision });
        oauthDrafts.delete(s.id); await refreshCapabilities();
      }));
    }
    return outer;
  }

  function renderSharedMCP() {
    const box = $("mcp-list"); box.replaceChildren();
    const q = $("cap-search").value.trim().toLowerCase();
    for (const s of sharedMCP.filter(s => (!q || s.name.toLowerCase().includes(q)) && (!$("cap-enabled-only").checked || s.enabled))) {
      const group = node("div", undefined, "cap-item"), row = node("div", undefined, "cap-row"), who = node("div", undefined, "cap-who"), title = node("div", undefined, "cap-title");
      title.append(node("strong", s.name), node("span", s.transport === "http" ? "HTTP" : s.transport === "ssh" ? ("SSH · " + s.node) : "本机", "tag"));
      who.append(title, node("div", (s.enabled ? "已启用" : "未启用") + " · " + s.agents.length + " 个智能体", "cap-muted"));
      const actions = node("div", undefined, "cap-controls");
      actions.append(
        capButton(mcpExpanded.has(s.id) ? "收起" : "详情 ›", async () => { if (mcpExpanded.has(s.id)) mcpExpanded.delete(s.id); else mcpExpanded.add(s.id); renderSharedMCP(); }),
        skillSwitch(s.name + " 启用", s.enabled, async () => { await api("/mcp-servers/" + s.id, "PUT", { enabled: !s.enabled }); mcpProbes.delete(s.id); })
      );
      row.append(who, actions); group.append(row);
      if (mcpExpanded.has(s.id)) {
        const detail = node("div", undefined, "cap-detail"), buttons = node("div", undefined, "cap-controls");
        const probe = capButton("检查连接", async () => {
          try { const r = await api("/mcp-servers/" + s.id + "/probe", "POST"); mcpProbes.set(s.id, { ok: true, tools: r.tools || [] }); }
          catch (e) { mcpProbes.set(s.id, { ok: false, error: e.message }); }
          await refreshCapabilities();
        });
        probe.disabled = !s.enabled;
        const edit = capButton("编辑", async () => openMCPForm(s)); edit.disabled = s.enabled || !!s.oauth_status;
        buttons.append(probe, edit, capButton("移除", async () => { if (!confirm("移除此服务器？")) return; await api("/mcp-servers/" + s.id, "DELETE"); mcpProbes.delete(s.id); await refreshCapabilities(); }));
        detail.append(buttons, resourceRuntimeDetail(s.id, s.node || "local"));
        if (s.transport === "http") detail.append(oauthPanel(s));
        const result = mcpProbes.get(s.id);
        if (result) detail.append(node("pre", result.ok ? ("可用工具 (" + result.tools.length + ")：\n" + result.tools.map(t => t.name).join(", ")) : ("连接失败：" + result.error), "pg-pre"));
        detail.append(node("strong", "分配给智能体"));
        for (const c of (capData?.clients || []).filter(c => !c.revoked)) {
          const r = node("div", undefined, "cap-row"), on = s.agents.includes(c.name);
          const sw = skillSwitch(s.name + " 分配给 " + c.name, on, () => api("/mcp-servers/" + s.id + "/grant", "PUT", { actor: c.name, enabled: !on }));
          sw.disabled = !s.enabled;
          r.append(node("span", c.label || c.name), sw); detail.append(r);
        }
        group.append(detail);
      }
      box.append(group);
    }
    if (!box.childNodes.length) box.append(node("div", "暂无共享 MCP 服务器", "cap-empty"));
  }

  function syncMCPForm() {
    const mode = $("mcp-transport").value, http = mode === "http", ssh = mode === "ssh";
    $("mcp-stdio-fields").hidden = http; $("mcp-http-fields").hidden = !http; $("mcp-ssh-fields").hidden = !ssh;
    capFillSelect($("mcp-node"), (capData?.ssh_nodes || []).map(n => [n, n]));
    $("mcp-command").required = !http; $("mcp-endpoint").required = http; $("mcp-node").required = ssh;
  }
  $("mcp-transport").onchange = syncMCPForm;
  function openMCPForm(s = null) {
    mcpEditing = s; $("mcp-form").reset();
    $("mcp-form-title").textContent = s ? "编辑 MCP 服务器" : "添加 MCP 服务器";
    $("mcp-transport").disabled = !!s; $("mcp-node").disabled = !!s;
    $("mcp-env-remove-row").hidden = !s; $("mcp-bearer-clear-row").hidden = !s;
    if (s) {
      $("mcp-name").value = s.name; $("mcp-transport").value = s.transport;
      $("mcp-command").value = s.command || ""; $("mcp-args").value = (s.args || []).join("\n");
      $("mcp-endpoint").value = s.endpoint || ""; $("mcp-cwd").value = s.cwd || "";
    }
    syncMCPForm(); if (s && s.transport === "ssh") $("mcp-node").value = s.node;
    $("mcp-form").hidden = false; $("mcp-name").focus();
  }
  $("mcp-add").onclick = () => openMCPForm();
  $("mcp-cancel").onclick = () => { $("mcp-form").hidden = true; $("mcp-form").reset(); mcpEditing = null; };
  $("mcp-form").onsubmit = async e => {
    e.preventDefault(); const b = e.currentTarget.querySelector("[type=submit]"); b.disabled = true;
    try {
      const http = $("mcp-transport").value === "http", editing = mcpEditing;
      const env = JSON.parse($("mcp-env").value || "{}");
      const payload = { name: $("mcp-name").value, command: http ? "" : $("mcp-command").value, args: http ? [] : $("mcp-args").value.split(/\r?\n/).filter(Boolean), endpoint: http ? $("mcp-endpoint").value : "", cwd: http ? "" : $("mcp-cwd").value };
      if (http) { if ($("mcp-bearer-clear").checked) payload.bearer = ""; else if ($("mcp-bearer").value) payload.bearer = $("mcp-bearer").value; }
      else { payload.env = env; if (editing) payload.remove_env = $("mcp-env-remove").value.split(/\r?\n/).map(x => x.trim()).filter(Boolean); }
      if (editing) payload.revision = editing.revision; else { payload.transport = $("mcp-transport").value; payload.node = payload.transport === "ssh" ? $("mcp-node").value : "local"; }
      const v = await api("/mcp-servers" + (editing ? "/" + encodeURIComponent(editing.id) : ""), editing ? "PATCH" : "POST", payload);
      mcpExpanded.add(v.id); $("mcp-form").reset(); $("mcp-form").hidden = true; mcpEditing = null; await refreshCapabilities(); toast(editing ? "配置已更新" : "服务器已添加");
    } catch (e) { showError(e); } finally { b.disabled = false; }
  };

  function reset() {
    capData = null; skillData = []; sharedMCP = []; capEpoch++; oauthDrafts.clear(); mcpProbes.clear();
  }

  return { refreshCapabilities, selectLibraryTab, capData: () => capData, skillData: () => skillData, reset };
}
