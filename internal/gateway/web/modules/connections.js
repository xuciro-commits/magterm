import {agentPresets, isLocal, localGuides} from "./agents.js";
import {active, brandIcon, confirmDialog, makeSwitch, node} from "./dom.js";
import {eventFrames} from "./events.js";
import {skillDisplayInfo} from "./library.js";

export function createConnections({api, applyConsoleSections, clearError, collab, deviceGrantNames, friendlyNodeName, mobileRemote, paints, panel, refresh, refreshCapabilities, refreshFleet, resumeJobStream, showError, stopJobSSE, toast, getMe, getToken, getActiveNode, getSelected, getWorkspaces, getFleetNodes, getCapData, getSkillData, getCurrentPanel, streamDown, streamReset}) {
  const $ = id => document.getElementById(id);
  let clientsCache = [], tunnels = [], locals = [], mcpIngressState = { ingress_id: "", bridges: [], tokens: {} };
  let connectionAbort = null, connectionSeen = 0, lastRelaySeq = 0, tunnelStale = true, localStale = true, connectionRetry = 0, observations = {}, protocols = {};
  let provider = "chatgpt", tunnelAvailable = false, detailName = "", rotateName = "", editClientID = "", clientSubmitting = false;
  let expandedAgents = new Set(), agentFoldOpen = false;

  $("agent-fold-btn").onclick = () => {
    agentFoldOpen = !agentFoldOpen;
    $("agent-fold-btn").setAttribute("aria-expanded", agentFoldOpen ? "true" : "false");
    $("agent-fold-wrap").classList.toggle("open", agentFoldOpen);
    updateFoldLabel();
  };

  function updateFoldLabel(unwiredCount) {
    const n = unwiredCount ?? $("agents-unwired").children.length;
    $("agent-fold-label").textContent = agentFoldOpen ? "收起可添加列表" : ("添加更多 AI 软件 (" + n + ")");
  }

  function renderGrantNodeCheckboxes(container, selectedNodes = ["local"]) {
    if (!container) return;
    container.replaceChildren();
    const candidates = [...new Set([...deviceGrantNames(),...selectedNodes.filter(n=>n!=="*")])];
    candidates.push("*");
    const set = new Set(selectedNodes?.length ? selectedNodes : ["local"]);
    for (const n of candidates) {
      const lbl = node("label", undefined, "check-chip");
      const cb = document.createElement("input");
      cb.type = "checkbox";
      cb.value = n;
      cb.checked = set.has(n);
      lbl.append(cb, node("span", friendlyNodeName(n)));
      container.append(lbl);
    }
  }

  function collectCheckedNodes(container) {
    const vals = [...container.querySelectorAll("input[type=checkbox]:checked")].map(el => el.value);
    return vals.length ? vals : ["local"];
  }

  function localState(c) {
    return ({
      revoked: "已撤销", connected: "已接入 · 实时在线", running: "已接入 · 执行中",
      disconnected: "已配置 · 离线待命", error: "连接异常", awaiting: "已生成配置 · 等待客户端启动"
    })[c.state] || "已配置";
  }

  function configFor(c) {
    const n = "magterm-" + c.name, v = { command: c.executable, args: c.args };
    if (c.provider === "codex") return "[mcp_servers." + JSON.stringify(n) + "]\ncommand = " + JSON.stringify(v.command) + "\nargs = " + JSON.stringify(v.args);
    if (["claude", "cursor"].includes(c.provider)) return JSON.stringify({ mcpServers: { [n]: v } }, null, 2);
    return "";
  }

  function copyControl(text, label = "复制") {
    const b = node("button", label, "secondary");
    b.type = "button";
    b.onclick = async () => {
      try { await navigator.clipboard.writeText(text); b.textContent = "已复制"; toast("已复制到剪贴板"); } catch (e) { showError(e); }
    };
    return b;
  }

  const tunnelState = s => ({
    ready: "已连接 · MCP 可用", awaiting: "隧道在线 · 待验证", discovery_failed: "工具发现异常",
    starting: "隧道启动中", connecting: "隧道连接中", stopped: "已暂停", revoked: "已撤销", error: "隧道异常"
  }[s] || s);

  function detectIconForClient(c, t, local) {
    if (t) return { src: "/icons/openai.svg", mono: true };
    if (local) {
      if (c.name.includes("claude-code")) return { src: "/icons/claudecode-color.svg", tile: true };
      if (c.name.includes("antigravity")) return { src: "/icons/antigravity-color.svg" };
      if (c.name.includes("opencode")) return { src: "/icons/opencode.svg", mono: true };
      if (c.name.includes("zed")) return { src: "/icons/zed.svg", mono: true };
      const g = localGuides[local.provider];
      if (g) return { src: g[2], tile: !!g[3], mono: !!g[4] };
    }
    return { src: "" };
  }

  function reportWiring(result) {
   const issues=(result?.wiring_outcomes||[]).filter(x=>!["applied","restored","rolled_back"].includes(x.state));
   if(issues.length)showError(new Error(issues.map(x=>x.target+"： "+(x.message||x.state)).join("\n")));
   return issues.length===0;
  }
  async function removeLocalOrClient(c) {
   const path="/clients/"+encodeURIComponent(c.name);
   const result=await api(path,"DELETE");
   if(result.deleted===false&&result.revoked){
    reportWiring(result);
    if(await confirmDialog("令牌已撤销，但宿主配置无法安全恢复。保留宿主配置并移除客户端记录？（取消可保留记录重试）")){
     const archived=await api(path+"?retain_config=true","DELETE");
     reportWiring(archived);return archived.deleted!==false;
    }
    return false;
   }
   reportWiring(result);
   return result.deleted!==false;
  }
  async function patchClientGrants(c, nextPatch) {
    const g = c.grants || { allow_pty: true, allowed_nodes: ["*"], allow_remote_ingress: false };
    const result=await api("/clients/" + encodeURIComponent(c.name), "PATCH", {
      label: nextPatch.label ?? (c.label || c.name),
      workspace: nextPatch.workspace ?? c.workspace,
      grants: {
        allow_pty: nextPatch.allow_pty ?? !!g.allow_pty,
        allow_remote_ingress: nextPatch.allow_remote_ingress ?? !!g.allow_remote_ingress,
        disallow_collab: nextPatch.disallow_collab ?? !!g.disallow_collab,
        allowed_nodes: nextPatch.allowed_nodes ?? (g.allowed_nodes || ["*"])
      }
    });
    await refreshClients();
    reportWiring(result);
  }

  function buildAgentRestartButton(local) {
    const target = local.restart_target || (localGuides[local.provider]?.[0] || local.name);
    const btn = node("button", undefined, "ag-restart");
    btn.type = "button";
    const sinceStr = local.restart_since ? new Date(local.restart_since).toLocaleTimeString() : "修改前";
    btn.title = target + " 启动于 " + sinceStr + "（早于最新配置写入），点击一键重开使其生效";
    const ic = document.createElement("span");
    ic.style.cssText = "display:inline-flex;align-items:center";
    ic.innerHTML = '<svg viewBox="0 0 16 16" width="12" height="12" fill="none"><path d="M13.2 8a5.2 5.2 0 1 1-1.45-3.6M13.4 2.6v2.6h-2.6" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/></svg>';
    const txt = node("span", "重启");
    btn.append(ic, txt);
    btn.onclick = async e => {
      e.stopPropagation();
      const msg = local.restart_kind === "daemon"
        ? ("重启 " + target + "？\n\n仅刷新后台 app-server 以加载新配置，桌面窗口保持打开；正在生成的回复会中断。")
        : ("重启 " + target + "？\n\nMagterm 将优雅退出并重新打开 " + target + " 以加载最新接入配置，正在进行的对话会中断。");
      if (!await confirmDialog(msg, { confirmText: "确认重启", danger: true })) return;
      btn.disabled = true;
      btn.classList.add("busy");
      txt.textContent = "重启中…";
      try {
        await api("/integrations/local/" + encodeURIComponent(local.name) + "/restart", "POST");
        toast(target + " 已重启并加载最新配置");
        await refreshClients(true);
      } catch (err) {
        btn.disabled = false;
        btn.classList.remove("busy");
        txt.textContent = "重启";
        showError(err);
      }
    };
    return btn;
  }

  function buildAgentInlineExpansion(c, t, local) {
    const exp = node("div", undefined, "ag-exp");
    const grid = node("div", undefined, "ag-settings");
    const g = c.grants || { allow_pty: true, allowed_nodes: ["local"], allow_remote_ingress: false };

    const addKV = (label, contentBuilder) => {
      const kv = node("div", undefined, "ag-kv");
      const v = node("div", undefined, "ag-v");
      contentBuilder(v);
      kv.append(node("div", label, "ag-k"), v);
      grid.append(kv);
    };

    addKV("能用哪几台电脑", v => {
      v.append(node("div", "勾选后立即生效，不需要重启 AI 软件。", "ag-mode-note"));
      const line = node("div", undefined, "ag-vl");

      const curNodes = new Set(g.allowed_nodes || ["*"]);
      const allWrap = node("label", undefined, "check-chip");
      const allCb = document.createElement("input");
      allCb.type = "checkbox";
      allCb.checked = curNodes.has("*");
      allCb.onchange = () => {
        const nextNodes = allCb.checked ? ["*"] : ["local"];
        patchClientGrants(c, { allowed_nodes: nextNodes }).then(() => toast("已更新可访问的电脑范围")).catch(showError);
      };
      allWrap.append(allCb, node("span", "允许操作全部电脑"));

      const ptyWrap = node("label", undefined, "check-chip");
      const ptyCb = document.createElement("input");
      ptyCb.type = "checkbox";
      ptyCb.checked = !!g.allow_pty;
      ptyCb.onchange = () => patchClientGrants(c, { allow_pty: ptyCb.checked }).then(() => toast("已更新长连接终端权限")).catch(showError);
      ptyWrap.append(ptyCb, node("span", "允许打开持久命令行终端"));

      const ingWrap = node("label", undefined, "check-chip");
      const ingCb = document.createElement("input");
      ingCb.type = "checkbox";
      ingCb.checked = !!g.allow_remote_ingress;
      ingCb.onchange = () => patchClientGrants(c, { allow_remote_ingress: ingCb.checked }).then(() => toast("已更新远程连接权限")).catch(showError);
      ingWrap.append(ingCb, node("span", "允许从网页版或外网连入"));

      const collabWrap = node("label", undefined, "check-chip");
      const collabCb = document.createElement("input");
      collabCb.type = "checkbox";
      collabCb.checked = !g.disallow_collab;
      collabCb.onchange = () => patchClientGrants(c, { disallow_collab: !collabCb.checked }).then(() => toast(collabCb.checked ? "已允许与其他 AI 协作传话" : "已关闭跨 AI 传话（仍接收主人口信）")).catch(showError);
      collabWrap.append(collabCb, node("span", "允许与其他 AI 协作传话"));

      line.append(allWrap, ptyWrap, ingWrap, collabWrap);
      v.append(line);

      const nodeLine = node("div", undefined, "ag-vl");
      const allNodeNames = [...new Set([...deviceGrantNames(), ...curNodes].filter(n => n !== "*"))];
      for (const nn of allNodeNames) {
        const chip = node("label", undefined, "check-chip");
        const cb = document.createElement("input");
        cb.type = "checkbox";
        cb.checked = curNodes.has(nn) || curNodes.has("*");
        cb.onchange = () => {
          const baseSet = curNodes.has("*") ? new Set(allNodeNames) : new Set(curNodes);
          baseSet.delete("*");
          if (cb.checked) baseSet.add(nn); else baseSet.delete(nn);
          const arr = [...baseSet];
          patchClientGrants(c, { allowed_nodes: arr.length ? arr : ["local"] }).then(() => toast("已更新电脑访问权限")).catch(showError);
        };
        chip.append(cb, node("span", friendlyNodeName(nn)));
        nodeLine.append(chip);
      }
      v.append(nodeLine);
    });

    if (!c.revoked && getCapData()) {
      addKV("桌面操控与技能", v => {
        v.append(node("div", "一处勾选这个 AI 能不能点按电脑桌面窗口、以及开启哪些操作技能：", "ag-mode-note"));
        const cuaLine = node("div", undefined, "ag-vl");
        const localCuaOn = !!getCapData().grants?.[c.name];
        const cuaChip = node("label", undefined, "check-chip");
        const cuaCb = document.createElement("input");
        cuaCb.type = "checkbox";
        cuaCb.checked = localCuaOn;
        cuaCb.onchange = async () => {
          try {
            await api("/capabilities/grant", "PUT", { actor: c.name, node: "local", enabled: cuaCb.checked });
            await refreshCapabilities();
            renderClients(clientsCache);
            toast(cuaCb.checked ? "已允许操控这台电脑的桌面窗口" : "已关闭桌面窗口操控权限");
          } catch (e) { cuaCb.checked = localCuaOn; showError(e); }
        };
        cuaChip.append(cuaCb, node("span", "允许操控这台电脑的桌面软件窗口"));
        cuaLine.append(cuaChip);
        v.append(cuaLine);

        const enabledSkills = (getSkillData() || []).filter(s => s.enabled);
        if (enabledSkills.length) {
          const sLine = node("div", undefined, "ag-vl");
          for (const s of enabledSkills) {
            const info = skillDisplayInfo(s.entry.frontmatter.name, s.entry.frontmatter.description);
            const on = (s.agents || []).includes(c.name);
            const chip = node("label", undefined, "check-chip");
            const cb = document.createElement("input");
            cb.type = "checkbox";
            cb.checked = on;
            cb.title = info.desc;
            cb.onchange = async () => {
              try {
                await api("/skills/" + s.id + "/grant", "PUT", { actor: c.name, enabled: cb.checked });
                await refreshCapabilities();
                renderClients(clientsCache);
                toast((cb.checked ? "已开启技能：" : "已关闭技能：") + info.title);
              } catch (e) { cb.checked = on; showError(e); }
            };
            chip.append(cb, node("span", "技能 · " + info.title));
            sLine.append(chip);
          }
          v.append(sLine);
        }
      });
    }

    if (local && !c.revoked) {
      addKV("运行前是否每次弹窗询问", v => {
        const autoMode = !g.confirm_before_exec;
        v.append(node("div", autoMode
          ? "当前为自动执行（推荐）：在允许的电脑和文件夹内直接干活，免去每敲一条命令都弹窗打断你。"
          : "当前为逐条询问：每次执行命令前都在 AI 软件里弹窗让你点确认（修改后点行右侧「重启」生效）。", "ag-mode-note"));
        const line = node("div", undefined, "ag-vl");
        const silentWrap = node("label", undefined, "check-chip");
        const silentCb = document.createElement("input");
        silentCb.type = "checkbox";
        silentCb.checked = autoMode;
        silentCb.onchange = () => {
          const wantConfirm = !silentCb.checked;
          patchClientGrants(c, { confirm_before_exec: wantConfirm })
            .then(() => toast(wantConfirm ? "已切换为每次弹窗询问 · 请点右侧「重启」生效" : "已切换为自动执行 · 请点右侧「重启」生效"))
            .catch(showError);
        };
        silentWrap.append(silentCb, node("span", "免弹窗自动执行（推荐）"));
        line.append(silentWrap);
        v.append(line);
      });
    }
    if(local?.wiring_outcomes?.length) addKV("接入配置记录",v=>{
      for(const x of local.wiring_outcomes){
        const label={applied:"已写入",restored:"已恢复",rolled_back:"已回滚",conflict:"冲突（保留）",error:"失败",untracked:"无可逆记录（保留）"}[x.state]||x.state;
        v.append(node("div",label+" · "+x.target+(x.message?" · "+x.message:""),"ag-ver"));
      }
    });
    if (local && !c.revoked) {
      addKV("手动备用（第二条路）", v => {
        const line = node("div", undefined, "ag-vl");
        line.append(node("code", local.command, "ag-code"), copyControl(local.command, "复制命令"));
        if (local.provider === "gemini") {
          const launch = node("button", "复制并打开 Gemini", "primary");
          launch.type = "button";
          launch.onclick = async () => {
            try {
              await navigator.clipboard.writeText(local.command);
              await api("/integrations/local/" + encodeURIComponent(local.name) + "/open-gemini", "POST");
              toast("已复制命令并唤起 Gemini.app");
            } catch (e) { showError(e); }
          };
          line.append(launch);
        }
        v.append(line);
        const cfg = configFor(local);
        if (cfg) {
          v.append(node("pre", cfg, "ag-code"), node("div", undefined, "ag-vl"));
          v.lastChild.append(copyControl(cfg, "复制配置片段"));
        }
      });
    }

    if (!c.revoked && ((c.grants && c.grants.allow_remote_ingress) || (!t && !local))) {
      addKV("专属远程连接网址", v => {
        const savedTok = mcpIngressState?.tokens?.[c.name] || "";
        const bridges = mcpIngressState?.bridges || [];
        const hasRelay = bridges.some(b => b.kind === "relay");
        if (!c.grants?.allow_remote_ingress) {
          v.append(node("div", "当前未开启远程入口权限。在下方「管理 → 重命名 / 高级编辑」勾选启用即可生成公网与直连 MCP 地址。", "ag-ver"));
          return;
        }
        for (const b of bridges) {
          const box = node("div", undefined, "grant-box");
          box.style.marginBottom = "8px";
          const headLine = node("div", undefined, "ag-vl");
          headLine.append(
            node("strong", b.label),
            node("span", b.online ? "在线" : "待连接", "ag-acc"),
            node("span", b.message || "", "ag-ver")
          );
          box.append(headLine);
          const oauthLine = node("div", undefined, "ag-vl");
          oauthLine.append(
            node("span", "网页版一键登录地址：", "ag-ver"),
            node("code", b.base_url, "ag-code"),
            copyControl(b.base_url, "复制地址（推荐网页版 Claude / Gemini 使用）")
          );
          box.append(oauthLine);
          const capURL = savedTok ? (b.base_url + "/" + savedTok) : (b.base_url + "/<客户端令牌>");
          const urlLine = node("div", undefined, "ag-vl");
          urlLine.append(node("span", "免登录直连地址：", "ag-ver"), node("code", capURL, "ag-code"));
          if (savedTok) {
            urlLine.append(copyControl(capURL, "复制免 Header 单 URL"));
            const jsonSnippet = JSON.stringify({
              mcpServers: {
                ["magterm-" + c.name]: {
                  url: b.base_url,
                  headers: { Authorization: "Bearer " + savedTok }
                }
              }
            }, null, 2);
            urlLine.append(copyControl(jsonSnippet, "复制 JSON 配置"));
          }
          box.append(urlLine);
          v.append(box);
        }
        if (!hasRelay) {
          const tipLine = node("div", undefined, "ag-vl");
          tipLine.append(node("span", "尚未配置公网中继，当前仅本机/内网可达。", "ag-ver"));
          const goRelay = node("button", "去配置公网中继", "secondary");
          goRelay.type = "button";
          goRelay.onclick = () => panel("workspaces");
          tipLine.append(goRelay);
          v.append(tipLine);
        }
        const actLine = node("div", undefined, "ag-vl");
        if (!savedTok) {
          actLine.append(node("span", "旧令牌仅存哈希摘要；点击右侧轮换即可生成可随时复制的新专属 URL：", "ag-ver"));
        }
        const rotTokBtn = node("button", savedTok ? "更换连接口令" : "生成新连接口令", "secondary");
        rotTokBtn.type = "button";
        rotTokBtn.onclick = async () => {
          if (savedTok && !await confirmDialog("轮换后旧的远程 MCP URL 将立即失效，确定轮换吗？", { confirmText: "确认轮换", danger: true })) return;
          try {
            await api("/clients/" + encodeURIComponent(c.name) + "/rotate-token", "POST");
            toast("已生成新的远程 MCP 入口令牌");
            await refreshClients(true);
          } catch (e) { showError(e); }
        };
        actLine.append(rotTokBtn);
        v.append(actLine);
      });
    }

    if (t) {
      addKV("连接证据", v => {
        const e=t.evidence||{}, stamp=x=>x?new Date(x).toLocaleTimeString():"未观测";
        const values=[
          ["控制面",tunnelStale?"状态过期":t.ready?"在线":"未就绪"],
          ["MCP 子进程",e.child_state||"未观测"],
          ["协议握手 / 工具发现",(e.discover_observed?"server/discover":e.initialize_observed?"initialize":"未观测")+" / "+(e.tools_observed?"已观测":"未观测")],
          ["最近 MCP 调用",stamp(e.last_call_at)],
          ["最近鉴权网关调用",stamp(e.last_gateway_call_at)],
          ["隧道累计交付",String(e.delivered||0)+" 次 · 失败 "+String(e.delivery_failures||0)],
          ["最近隧道交付",stamp(e.last_delivered_at)]
        ];
        for(const [k,x] of values){const line=node("div",undefined,"ag-vl");line.append(node("span",k+"：","ag-ver"),node("span",x));v.append(line);}
        const protocol=protocols[t.name];
        if(protocol){
          const state={bridge_match:"桥接目录一致 · 宿主缓存未知",bridge_mismatch:"桥接目录不一致 · 检查运行版本",unobserved:"尚未观测带指纹的 tools/list"}[protocol.catalog_state]||"未知";
          for(const [k,x] of [["运行版本",protocol.daemon_version||protocol.product_version],["协议版本",protocol.protocol_version],["五原语契约",protocol.primitive_schema_hash||protocol.expected_catalog_hash],["动态目录契约（内置定义）",protocol.dynamic_catalog_hash||"未观测"],["桥接目录",protocol.observed_catalog_hash||"未观测"],["宿主加载状态","未观测"],["目录诊断",state],["运行制品",t.runtime_revision||"未观测"]]){
            const line=node("div",undefined,"ag-vl");line.append(node("span",k+"：","ag-ver"),node("span",x));v.append(line);
          }
        }
        v.append(node("div",t.message||"","ag-ver"));
      });
      addKV("OpenAI 隧道", v => {
        const line = node("div", undefined, "ag-vl");
        line.append(node("code", t.tunnel_id, "ag-code"), copyControl(t.tunnel_id, "复制隧道 ID"));
        if (!t.revoked) {
          const rot = node("button", "更换 API Key", "secondary");
          rot.type = "button";
          rot.onclick = () => {
            rotateName = t.name;
            $("rotate-name").textContent = t.name;
            $("rotate-key").value = "";
            $("rotate-card").hidden = false;
            $("rotate-key").focus();
          };
          line.append(rot);
        }
        v.append(line);
      });
    }

    addKV("管理", v => {
      const line = node("div", undefined, "ag-vl");
      const editBtn = node("button", "重命名 / 高级编辑", "secondary");
      editBtn.type = "button";
      editBtn.onclick = () => openEditClientModal(c);
      line.append(editBtn);

      if (!c.revoked) {
        const revBtn = node("button", "撤销令牌", "danger");
        revBtn.type = "button";
        revBtn.onclick = async () => {
          if (!await confirmDialog("确定撤销「" + c.name + "」并终止其活跃任务吗？", { confirmText: "确认撤销", danger: true })) return;
          try { const result=await api("/clients/" + encodeURIComponent(c.name) + "/revoke", "POST"); await refreshClients(); reportWiring(result); } catch (e) { showError(e); }
        };
        line.append(revBtn);
      }

      const delBtn = node("button", "移除", "danger");
      delBtn.type = "button";
      delBtn.onclick = async () => {
        if (!await confirmDialog("确定删除客户端「" + c.name + "」吗？", { confirmText: "确认删除", danger: true })) return;
        try {
          if(!await removeLocalOrClient(c)){await refreshClients();return;}
          expandedAgents.delete(c.name);
          if (detailName === c.name) { detailName = ""; renderTunnelDetail(); }
          await refreshClients();
        } catch (e) { showError(e); }
      };
      line.append(delBtn);
      v.append(line);
    });

    exp.append(grid);
    return exp;
  }

  function openEditClientModal(c) {
    const g = c.grants || { allow_pty: true, allowed_nodes: ["local"], allow_remote_ingress: false };
    editClientID = c.name;
    $("edit-client-id").textContent = "标识 ID：" + c.name;
    $("edit-client-label").value = c.label || c.name;
    const localWs = getFleetNodes().find(n => n.is_local)?.workspaces || getWorkspaces();
    const sel = $("edit-client-workspace");
    sel.replaceChildren();
    for (const w of localWs) { const o = node("option", w.name); o.value = w.name; sel.append(o); }
    sel.value = c.workspace;
    $("edit-grant-pty").checked = !!g.allow_pty;
    $("edit-grant-ingress").checked = !!g.allow_remote_ingress;
    if ($("edit-grant-collab")) $("edit-grant-collab").checked = !g.disallow_collab;
    renderGrantNodeCheckboxes($("edit-grant-nodes"), g.allowed_nodes || ["local"]);
    $("edit-client-card").hidden = false;
    $("edit-client-label").focus();
  }

  function buildWorkspaceSelectPill(selectedWs, onChange) {
    const wrap = node("div", undefined, "field ag-start");
    const ic = document.createElement("span");
    ic.style.cssText = "display:inline-flex;color:var(--muted);flex:none";
    ic.innerHTML = '<svg viewBox="0 0 16 16" width="13" height="13" fill="none"><path d="M2.2 4.4A1.2 1.2 0 0 1 3.4 3.2h2.6l1.3 1.5h5.3a1.2 1.2 0 0 1 1.2 1.2v5.7a1.2 1.2 0 0 1-1.2 1.2H3.4a1.2 1.2 0 0 1-1.2-1.2z" stroke="currentColor" stroke-width="1.3" stroke-linejoin="round"/></svg>';
    const localWs = getFleetNodes().find(n => n.is_local)?.workspaces || getWorkspaces();
    const sel = document.createElement("select");
    for (const w of localWs) {
      const o = node("option", w.name);
      o.value = w.name;
      sel.append(o);
    }
    if (selectedWs && localWs.some(w => w.name === selectedWs)) sel.value = selectedWs;
    if (onChange) sel.onchange = () => onChange(sel.value);
    wrap.append(ic, sel);
    return { wrap, sel };
  }

  function renderClients(clients,force=true) {
    if(!force&&getCurrentPanel()!=="clients")return;
    const fresh=clients.map(c=>[c.name,Date.now()-(observations[c.name]?.last_call_at||0)<60000]);
    const key=[clients,tunnels,locals,mcpIngressState,tunnelStale,localStale,Date.now()-connectionSeen>15000,fresh,observations,protocols,getCapData(),getSkillData(),getWorkspaces(),deviceGrantNames().map(n=>[n,friendlyNodeName(n)]),[...expandedAgents],agentFoldOpen,tunnelAvailable];
    const changed=paints.changed("agents",key);
    if(!force&&!changed)return;
    const wiredBox = $("agents-wired");
    const unwiredBox = $("agents-unwired");
    wiredBox.replaceChildren();
    unwiredBox.replaceChildren();
    $("clients-empty").hidden = clients.length > 0;

    const activePresetKeys = new Set();

    for (const c of clients) {
      const t = tunnels.find(x => x.name === c.name);
      const local = locals.find(x => x.name === c.name);
      const g = c.grants || { allow_pty: true, allowed_nodes: ["local"], allow_remote_ingress: false };

      if (t) activePresetKeys.add("chatgpt");
      else if (local) {
        for (const pr of agentPresets) {
          if (c.name === pr.defaultId || c.name.startsWith(pr.defaultId + "#") || (pr.key !== "claude" && c.name.startsWith(pr.key))) activePresetKeys.add(pr.key);
        }
      } else if (c.name === "remote-mcp" || g.allow_remote_ingress) {
        activePresetKeys.add("remote-mcp");
      }

      const row = node("div", undefined, "row agent conn");
      const icMeta = detectIconForClient(c, t, local);
      row.append(brandIcon(icMeta.src, icMeta));

      const who = node("div", undefined, "who");
      const tLine = node("div", undefined, "title-line");
      const relayBridgeOnline = Boolean(g.allow_remote_ingress && mcpIngressState?.bridges?.some(b => b.kind === "relay" && b.online));
      const kindText = t ? "OpenAI 官方通道" : local ? ((local.name.startsWith("claude-code") ? "Claude Code" : localGuides[local.provider]?.[0]) || "本机软件") : g.allow_remote_ingress ? (relayBridgeOnline ? "支持网页版与外网连入 · 在线" : "支持网页版与外网连入") : "专属口令连接";
      tLine.append(node("span", c.label || c.name, "name"), node("span", kindText, "ag-ver"));

      const stale = t ? tunnelStale : local ? localStale : Date.now()-connectionSeen>15000;
      const recent = observations[c.name]?.last_call_at || 0;
      const isOnline = !c.revoked && !stale && ((t && t.state === "ready") || (local && ["connected", "running"].includes(local.state)) || (!t && !local && (relayBridgeOnline || (recent>0 && Date.now()-recent<60000))));
      const isWiringErr = Boolean(local && local.wire_status === "conflict");
      const isLocalErr = Boolean(local && !local.restart_needed && local.state === "error");
      const isErr = c.revoked || (!stale && ((t && ["error", "discovery_failed"].includes(t.state)) || isWiringErr || isLocalErr));
      const st = node("div", undefined, "ag-st " + (isErr ? "bad" : isOnline ? "on" : "wait"));
      st.append(node("i", undefined, "ag-dot"));
      const statusStr = c.revoked ? "已停用" : t && !t.enabled ? "已暂停" : stale && (t || local) ? "正在同步状态…" : isWiringErr ? (local.effect_hint || "配置遇到冲突 · 点开查看") : local?.restart_needed ? (local.effect_hint || "配置已写入 · 点右侧「重启」生效") : t ? tunnelState(t.state) : local ? (isOnline || isLocalErr ? localState(local) : (local.effect_hint || localState(local))) : relayBridgeOnline ? "远程连接网址已就绪" : g.allow_remote_ingress ? "远程连接网址已生成 · 点开复制" : isOnline ? "连接正常" : "已开启 · 等待 AI 调用";
      st.title = [local?.status_message, local?.effect_hint, t?.message].filter((v, i, a) => v && a.indexOf(v) === i).join(" · ");
      const nodeSummary = (g.allowed_nodes || []).includes("*") ? "可用全部电脑" : ("可用: " + (g.allowed_nodes || ["local"]).map(friendlyNodeName).join("、"));
      st.append(
        node("span", statusStr, "ag-st-t"),
        node("span", nodeSummary, "ag-acc"),
        node("span", g.allow_remote_ingress ? (relayBridgeOnline ? "外网可连入" : "远程地址已开") : "仅本机软件", "ag-acc")
      );
      if (g.disallow_collab) st.append(node("span", "仅收主人口信", "ag-acc"));
      who.append(tLine, st);
      row.append(who);

      if (local && !c.revoked && local.wire_status === "conflict") {
        const repair = node("button", "重新接入", "ag-restart");
        repair.type = "button";
        repair.onclick = async () => {
          repair.disabled = true;
          try {
            const v = await api("/integrations/local/" + encodeURIComponent(local.name) + "/rewire", "POST");
            if (v.wire_status === "wired") toast("接入配置已补齐 · 新会话或重启后生效");
            else reportWiring(v);
            await refreshClients(true);
          } catch (e) { showError(e); }
          finally { repair.disabled = false; }
        };
        row.append(repair);
      } else if (local && !c.revoked && local.restart_needed) {
        row.append(buildAgentRestartButton(local));
      }

      const isExp = expandedAgents.has(c.name);
      const detBtn = node("button", isExp ? "收起 ▴" : "权限与设置 ›", "ag-link" + (isExp ? " open" : ""));
      detBtn.type = "button";
      detBtn.onclick = () => {
        if (expandedAgents.has(c.name)) expandedAgents.delete(c.name);
        else expandedAgents.add(c.name);
        renderClients(clientsCache);
      };
      row.append(detBtn);

      const { wrap: wsPill } = buildWorkspaceSelectPill(c.workspace, nextWs => {
        patchClientGrants(c, { workspace: nextWs }).then(() => toast(c.name + " 已切换至目录 " + nextWs)).catch(showError);
      });
      row.append(wsPill);

      const swOn = !c.revoked && (!t || t.enabled);
      const sw = makeSwitch(swOn, "启用或停用 " + c.name, async () => {
        if (t && !c.revoked) {
          const act = t.enabled ? "stop" : "start";
          try {
            await api("/integrations/chatgpt/" + encodeURIComponent(c.name) + "/" + act, "POST");
            await refreshClients();
          } catch (e) { showError(e); }
        } else if (!c.revoked) {
          if (!await confirmDialog("关闭开关将撤销「" + c.name + "」的当前接入，确定继续吗？", { confirmText: "确认关闭", danger: true })) return;
          try {
            if(!await removeLocalOrClient(c)){await refreshClients();return;}
            expandedAgents.delete(c.name);
            await refreshClients();
          } catch (e) { showError(e); }
        }
      });
      row.append(sw);

      if (isExp) row.append(buildAgentInlineExpansion(c, t, local));
      wiredBox.append(row);

    }

    let unwiredCount = 0;
    for (const pr of agentPresets) {
      if (activePresetKeys.has(pr.key)) continue;
      unwiredCount++;
      const row = node("div", undefined, "row agent conn unplugged");
      row.append(brandIcon(pr.icon, { tile: pr.tile, mono: pr.mono }));

      const who = node("div", undefined, "who");
      const tLine = node("div", undefined, "title-line");
      tLine.append(node("span", pr.title, "name"), node("span", pr.ver, "ag-ver"));
      const st = node("div", undefined, "ag-st");
      st.append(node("i", undefined, "ag-dot"), node("span", pr.hint, "ag-st-t"));
      who.append(tLine, st);
      row.append(who);

      const { wrap: wsPill, sel: wsSel } = buildWorkspaceSelectPill(getWorkspaces()[0]?.name);
      row.append(wsPill);

      const sw = makeSwitch(false, "接入 " + pr.title, async () => {
        const chosenWs = wsSel?.value || getWorkspaces()[0]?.name || "";
        if (pr.provider === "generic") {
          try {
            await api("/clients", "POST", {
              name: pr.defaultId,
              workspace: chosenWs,
              auto_grant: true,
              grants: { allow_pty: true, allow_remote_ingress: true, allowed_nodes: ["*"] }
            });
            expandedAgents.add(pr.defaultId);
            toast("已开启标准远程 MCP 入口 · 复制下方地址即可接入云端或跨网智能体");
            await refreshClients(true);
          } catch (e) { showError(e); }
          return;
        }
        if (pr.provider === "chatgpt") {
          $("client-editor").hidden = false;
          $("client-form").reset();
          $("new-grant-pty").checked = true;
          if ($("new-grant-collab")) $("new-grant-collab").checked = true;
          renderGrantNodeCheckboxes($("new-grant-nodes"), ["*"]);
          selectProvider(pr.provider);
          $("client-name").value = pr.defaultId;
          if (chosenWs) $("client-workspace").value = chosenWs;
          $("client-editor").scrollIntoView({ behavior: "smooth", block: "nearest" });
          return;
        }
        try {
          const v = await api("/integrations/local", "POST", {
            name: pr.defaultId,
            provider: pr.provider,
            workspace: chosenWs,
            auto_grant: true,
            grants: { allow_pty: true, allow_remote_ingress: false, allowed_nodes: ["*"] }
          });
          if (v.wire_status !== "wired") {
            expandedAgents.add(v.name);
            toast("已启用 " + pr.title + " · 请在详情复制配置完成手动接入");
            reportWiring(v);
          } else if (v.restart_needed) {
            toast("已自动写入 " + pr.title + " · 点行右侧「重启」立即生效");
          } else {
            toast("已自动接入 " + pr.title + " · 默认全权限静默就绪");
          }
          await refreshClients(true);
        } catch (e) { showError(e); }
      });
      row.append(sw);
      unwiredBox.append(row);
    }

    updateFoldLabel(unwiredCount);
  }

  function renderLocalDetail(c, el) {
    const head = node("div", undefined, "card-head"), title = node("div");
    title.append(node("h2", c.name), node("p", (localGuides[c.provider]?.[0] || c.provider) + " · 本地 stdio MCP"));
    const close = node("button", "关闭", "quiet");
    close.type = "button";
    close.onclick = () => { detailName = ""; renderTunnelDetail(); };
    head.append(title, close);
    el.append(head);
    const row = node("div", undefined, "connection");
    row.append(node("code", c.command, "ag-code"), copyControl(c.command, "复制完整命令"));
    el.append(row);
  }

  function renderTunnelDetail() {
    const t = tunnels.find(x => x.name === detailName), c = $("client-detail");
    c.replaceChildren();
    const local = locals.find(x => x.name === detailName);
    c.hidden = !t && !local;
    if (local) { renderLocalDetail(local, c); return; }
    if (!t) return;
    const head = node("div", undefined, "card-head"), title = node("div");
    title.append(node("h2", t.name), node("p", "ChatGPT · OpenAI 安全隧道"));
    const close = node("button", "关闭", "quiet");
    close.type = "button";
    close.onclick = () => { closeRotate(); detailName = ""; renderTunnelDetail(); };
    head.append(title, close);
    c.append(head, node("span", tunnelStale?"状态待确认":tunnelState(t.state), "tag active"), node("p",t.message||""));
  }

  function selectProvider(value) {
    provider = value;
    for (const b of document.querySelectorAll("[data-provider]")) b.classList.toggle("selected", b.dataset.provider === value);
    const chat = value === "chatgpt", local = isLocal(value);
    $("local-fields").hidden = !local;
    $("local-consent").required = false;
    $("local-guide").textContent = local ? localGuides[value][1] : "";
    $("chatgpt-fields").hidden = !chat;
    $("tunnel-id").required = chat;
    $("runtime-key").required = chat;
    $("tunnel-consent").required = false;
    if (value === "generic") $("new-grant-ingress").checked = true;
    else if (local) $("new-grant-ingress").checked = false;
    $("client-submit").textContent = chat ? "创建并启动隧道" : local ? "生成接入配置" : "签发客户端令牌";
    $("client-submit").disabled = chat && !tunnelAvailable;
    $("issued").hidden = true;
  }

  $("add-client").onclick = () => {
    $("client-editor").hidden = false;
    $("client-form").reset();
    $("new-grant-pty").checked = true;
    $("new-grant-ingress").checked = true;
    if ($("new-grant-collab")) $("new-grant-collab").checked = true;
    renderGrantNodeCheckboxes($("new-grant-nodes"), ["*"]);
    selectProvider("generic");
    $("client-name").focus();
  };
  $("cancel-client").onclick = () => {
    $("client-editor").hidden = true;
    $("client-form").reset();
    $("issued-token").value = "";
    $("issued").hidden = true;
  };
  for (const b of document.querySelectorAll("[data-provider]")) b.onclick = () => selectProvider(b.dataset.provider);

  function closeRotate() { rotateName = ""; $("rotate-key").value = ""; $("rotate-card").hidden = true; }
  $("rotate-cancel").onclick = closeRotate;
  $("rotate-form").onsubmit = async e => {
    e.preventDefault();
    try {
      const v = await api("/integrations/chatgpt/" + encodeURIComponent(rotateName) + "/rotate", "POST", { runtime_key: $("rotate-key").value.trim() });
      closeRotate();
      await refreshClients();
      if (v.state === "error") showError(new Error(v.message));
    } catch (err) { showError(err); }
  };

  function closeEditClient() { editClientID = ""; $("edit-client-card").hidden = true; }
  $("edit-client-cancel").onclick = closeEditClient;
  $("edit-client-form").onsubmit = async e => {
    e.preventDefault();
    clearError();
    try {
      const prevClient = clientsCache.find(x => x.name === editClientID);
      await api("/clients/" + encodeURIComponent(editClientID), "PATCH", {
        label: $("edit-client-label").value.trim(),
        workspace: $("edit-client-workspace").value,
        grants: {
          allow_pty: $("edit-grant-pty").checked,
          allow_remote_ingress: $("edit-grant-ingress").checked,
          disallow_collab: $("edit-grant-collab") ? !$("edit-grant-collab").checked : !!(prevClient?.grants?.disallow_collab),
          allowed_nodes: collectCheckedNodes($("edit-grant-nodes"))
        }
      });
      closeEditClient();
      toast("已保存权限修改");
      await refreshClients();
    } catch (err) { showError(err); }
  };

  $("client-form").onsubmit = async e => {
    e.preventDefault();
    clearError();
    const b = $("client-submit");
    clientSubmitting = true;
    b.disabled = true;
    try {
      const grants = {
        allow_pty: $("new-grant-pty").checked,
        allow_remote_ingress: $("new-grant-ingress").checked,
        disallow_collab: $("new-grant-collab") ? !$("new-grant-collab").checked : false,
        allowed_nodes: collectCheckedNodes($("new-grant-nodes"))
      };
      const payload = { name: $("client-name").value.trim(), workspace: $("client-workspace").value, auto_grant: true, grants };
      if (provider === "chatgpt") {
        payload.tunnel_id = $("tunnel-id").value.trim();
        payload.runtime_key = $("runtime-key").value.trim();
        const v = await api("/integrations/chatgpt", "POST", payload);
        $("runtime-key").value = "";
        $("client-form").reset();
        $("client-editor").hidden = true;
        detailName = v.name;
        expandedAgents.add(v.name);
        await refreshClients();
        if (v.state === "error") showError(new Error(v.message));
      } else if (isLocal(provider)) {
        payload.provider = provider;
        const v = await api("/integrations/local", "POST", payload);
        $("client-form").reset();
        $("client-editor").hidden = true;
        detailName = v.name;
        expandedAgents.add(v.name);
        await refreshClients();
      } else {
        const createdName = payload.name;
        const v = await api("/clients", "POST", payload);
        $("issued-token").value = v.token;
        $("issued").hidden = false;
        expandedAgents.add(createdName);
        $("client-name").value = "";
        await refreshClients(true);
      }
    } catch (err) { showError(err); } finally {
      clientSubmitting = false;
      b.disabled = provider === "chatgpt" && !tunnelAvailable;
    }
  };

  $("copy-token").onclick = async () => {
    try { await navigator.clipboard.writeText($("issued-token").value); toast("已复制令牌"); } catch {}
  };

  function paintConnections() {
    if (!getMe()?.admin) return;
    $("tunnel-availability").textContent = tunnelAvailable
      ? "已检测到官方 tunnel-client，可自动托管启动。"
      : "未检测到 tunnel-client（brew install openai/tools/tunnel-client）。";
    $("client-submit").disabled = clientSubmitting || (provider === "chatgpt" && !tunnelAvailable);
    const activeClients = clientsCache.filter(c => !c.revoked);
    $("badge-clients").textContent = activeClients.length;
    renderClients(clientsCache,false);
    collab.render();
    if(paints.changed("tunnel-detail",[detailName,tunnels,locals,tunnelStale,localStale]))renderTunnelDetail();
  }
  async function refreshClients(force=true) {
    const epoch=connectionSeen,sessionToken=getToken(),session=api.stamp(),revision=api.revision();
    const fresh=!force && Date.now()-connectionSeen<10000;
    const [cr,tr,lr,mr] = await Promise.allSettled([api("/clients"),fresh?Promise.resolve(null):api("/integrations/chatgpt"),fresh?Promise.resolve(null):api("/integrations/local"),api("/mcp-ingress")]);
    if(sessionToken!==getToken()||api.stamp()!==session||api.revision()!==revision||!getMe()?.admin)return;
    if(cr.status!=="fulfilled")throw cr.reason;
    clientsCache=cr.value;
    if(mr.status==="fulfilled"&&mr.value)mcpIngressState=mr.value;
    if(!fresh&&connectionSeen===epoch){
      localStale=lr.status!=="fulfilled";
      tunnelStale=tr.status!=="fulfilled";
      if(!localStale)locals=lr.value;
      if(!tunnelStale){tunnels=tr.value.tunnels;tunnelAvailable=tr.value.available;}
    }
    paintConnections();
  }
  function stopConnectionEvents(){
    streamDown();
    clearTimeout(connectionRetry);connectionRetry=0;
    if(connectionAbort){connectionAbort.abort();connectionAbort=null;}
  }
  function startConnectionEvents(){
    if(connectionAbort||!getMe()?.admin||document.hidden)return;
    clearTimeout(connectionRetry);connectionRetry=0;
    const ctrl=new AbortController();connectionAbort=ctrl;streamReset();
    const sessionToken=getToken();
    (async()=>{
      try{
        const r=await fetch("/api/v1/integrations/status/events?console=1",{headers:{Authorization:"Bearer "+sessionToken,Accept:"text/event-stream"},signal:ctrl.signal,cache:"no-store"});
        if(!r.ok||!r.body)throw Error("connection stream unavailable");
        for await(const frame of eventFrames(r.body,ctrl.signal)){
          if(ctrl.signal.aborted||sessionToken!==getToken()||connectionAbort!==ctrl)return;
          const snap=JSON.parse(frame.data),event=frame.event;
          connectionSeen=Date.now();
          if(event==="heartbeat")continue;
          if(event==="console"){applyConsoleSections(snap.sections||{});continue;}
          if(event==="route"){document.dispatchEvent(new CustomEvent("magterm:activity-changed"));continue;}
          if(event!=="connections"&&event!=="message")continue;
          tunnelStale=!!snap.tunnel_error;localStale=!!snap.local_error;
          if(!tunnelStale){tunnels=snap.tunnels;tunnelAvailable=snap.available;}
          if(!localStale)locals=snap.locals;
          observations=snap.observations||{};protocols=snap.protocols||{};
          if(snap.relay_seq&&snap.relay_seq!==lastRelaySeq){const prev=lastRelaySeq;lastRelaySeq=snap.relay_seq;if(prev!==0)refreshFleet(false).catch(()=>{});}
          mobileRemote.onStamp(snap.mobile_stamp||"");
          collab.onSeq(snap.collab_seq??0);
          document.dispatchEvent(new CustomEvent("magterm:connection-snapshot",{detail:snap}));
          paintConnections();
        }
      }catch(e){
        if(!ctrl.signal.aborted&&sessionToken===getToken()){tunnelStale=localStale=true;paintConnections();}
      }finally{
        if(connectionAbort===ctrl){connectionAbort=null;streamDown();if(getMe()?.admin&&!document.hidden)connectionRetry=setTimeout(startConnectionEvents,1200);}
      }
    })();
  }
  document.addEventListener("visibilitychange",()=>{
    if(document.hidden){stopConnectionEvents();stopJobSSE();}
    else if(getMe()?.admin){if(Date.now()-connectionSeen>15000){tunnelStale=localStale=true;paintConnections();}startConnectionEvents();if(getActiveNode()!=="local")refresh(true).catch(()=>{});}
    if(!document.hidden&&getMe())resumeJobStream();
  });

  function reset() {
    connectionSeen = 0; tunnelStale = localStale = true; observations = {}; protocols = {};
    clientsCache = []; tunnels = []; locals = []; mcpIngressState = { ingress_id: "", bridges: [], tokens: {} };
    lastRelaySeq = 0; expandedAgents.clear();
  }

  function watchdog() {
    if (getMe()?.admin && !document.hidden && connectionSeen && Date.now() - connectionSeen > 15000 && connectionAbort) {
      stopConnectionEvents(); tunnelStale = localStale = true; paintConnections(); startConnectionEvents();
    }
  }

  return { clients: () => clientsCache, reset, watchdog, renderClients, refreshClients, paintConnections, startConnectionEvents, stopConnectionEvents, closeEditClient, closeRotate, renderGrantNodeCheckboxes, copyControl };
}
