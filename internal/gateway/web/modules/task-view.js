// 任务视图：工作区行、任务列表、实时终端与会话。
// 选中任务、日志游标、实时流与筛选状态都收在这里；主文件只注入依赖并调用返回的方法。
import {active, brandIcon, formatDuration, node, stateLabel} from "./dom.js";
import {eventFrames} from "./events.js";

export function createTaskView({api, clearError, fillSelect, jobCalls, jobView, nodePath, panel, refresh, showError, toast, getMe, getToken, getActiveNode, getCurrentPanel, getJobs, getWorkspaces}) {
  const $ = id => document.getElementById(id);
  let selected = "", offset = 0, logFlight = null, logDrained = false, autoScroll = true, sseAbort = null;
  let jobFilterState = "all", activeStreamFilter = "all";

  /* ==================== WORKSPACE ROWS (MAGPIE STYLE) ==================== */
  async function startNewSession(mode = "pty", wsName = "") {
    clearError();
    const targetWs = wsName || $("workspace").value || getWorkspaces()[0]?.name;
    if (!targetWs) { showError(new Error("没有可用的工作区目录")); return; }
    try {
      const res = await api(nodePath("/sessions"), "POST", { workspace: targetWs, mode: mode === "pty" ? "pty" : "stream", cols: 120, rows: 36 });
      toast("已开启持久 " + (mode === "pty" ? "PTY 终端" : "Pipe 会话") + " @" + getActiveNode());
      await refresh();
      await openJob((res.job || res.session || res).id);
    } catch (e) { showError(e); }
  }

  $("new-pty-session").onclick = () => startNewSession("pty");
  $("new-pipe-session").onclick = () => startNewSession("stream");

  function renderWorkspaces() {
    fillSelect($("workspace"));
    if (getActiveNode() === "local") {
      fillSelect($("client-workspace"));
      fillSelect($("edit-client-workspace"));
    }
    fillSelect($("job-ws-filter"), "全部目录");

    const listEl = $("workspace-cards");
    listEl.replaceChildren();
    for (const w of getWorkspaces()) {
      const row = node("div", undefined, "row conn");
      row.append(brandIcon("", {
        fallbackSvg: '<svg viewBox="0 0 20 20" fill="none"><path d="M3 5.5A1.5 1.5 0 0 1 4.5 4h3.2l1.6 1.8h6.2A1.5 1.5 0 0 1 17 7.3v7.2a1.5 1.5 0 0 1-1.5 1.5h-11A1.5 1.5 0 0 1 3 14.5z" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round"/></svg>'
      }));
      const who = node("div", undefined, "who");
      const tLine = node("div", undefined, "title-line");
      tLine.append(node("span", w.name, "name"), node("span", w.root, "ag-ver"));
      who.append(tLine);
      row.append(who);
      const ptyBtn = node("button", "开启终端", "secondary");
      ptyBtn.type = "button";
      ptyBtn.onclick = () => startNewSession("pty", w.name);
      row.append(ptyBtn);

      if (getMe()?.admin) {
        const editBtn = node("button", "编辑", "ag-link");
        editBtn.type = "button";
        editBtn.onclick = () => startEditWorkspace(w);
        const delBtn = node("button", "移除", "ag-link");
        delBtn.type = "button";
        delBtn.style.color = "var(--red)";
        delBtn.onclick = async () => {
          if (!confirm("确定移除工作区「" + w.name + "」吗？")) return;
          try {
            await api(nodePath("/workspaces/" + encodeURIComponent(w.name)), "DELETE");
            toast("已移除工作区：" + w.name);
            await refresh(true);
          } catch (e) { showError(e); }
        };
        row.append(editBtn, delBtn);
      }
      listEl.append(row);
    }
  }

  function startEditWorkspace(w) {
    panel("workspaces","directories");
    $("ws-editor-box").hidden = false;
    $("ws-editing-name").value = w.name;
    $("ws-form-title").textContent = "编辑工作区：" + w.name;
    $("ws-name").value = w.name;
    $("ws-name").disabled = true;
    $("ws-root").value = w.root;
    $("ws-submit-btn").textContent = "保存修改";
  }

  function resetWorkspaceEditor() {
    $("ws-editing-name").value = "";
    $("ws-form-title").textContent = "添加工作区目录";
    $("ws-name").disabled = false;
    $("workspace-form").reset();
    $("ws-submit-btn").textContent = "保存工作区";
    $("ws-editor-box").hidden = true;
  }

  $("ws-cancel-edit").onclick = resetWorkspaceEditor;
  $("focus-add-ws").onclick = () => {
    panel("workspaces","directories");
    resetWorkspaceEditor();
    $("ws-editor-box").hidden = false;
    $("ws-name").focus();
  };

  $("workspace-form").onsubmit = async e => {
    e.preventDefault();
    clearError();
    const editing = $("ws-editing-name").value;
    const payload = {
      name: (editing || $("ws-name").value).trim(),
      root: $("ws-root").value.trim()
    };
    try {
      if (editing) {
        await api(nodePath("/workspaces/" + encodeURIComponent(editing)), "PATCH", payload);
        toast("已更新工作区：" + editing);
      } else {
        await api(nodePath("/workspaces"), "POST", payload);
        toast("已添加工作区：" + payload.name);
      }
      resetWorkspaceEditor();
      await refresh(true);
    } catch (err) { showError(err); }
  };

  /* ==================== LIVE TERMINAL & SESSIONS ==================== */
  function commandLabel(j) {
   if(j.mode==="mcp")return "MCP · "+(j.operation||"调用");
    if (j.persistent) return "持久会话 (" + (j.mode || "pty").toUpperCase() + ") · " + (j.spec.command || "shell");
    return j.spec.command || j.spec.argv?.join(" ") || "";
  }

  let pinnedJobs = new Set(JSON.parse(localStorage.getItem("magterm.console.pins") || "[]"));
  let openGroups = new Set();
  function persistPins() { localStorage.setItem("magterm.console.pins", JSON.stringify([...pinnedJobs])); }
  function jobGroupKey(j) { return j.mode === "mcp" ? ("mcp·" + j.node + "·" + j.actor) : ("local·" + (j.cwd || j.spec.workspace || "~")); }
  function jobGroupLabel(j) { return j.mode === "mcp" ? (j.node + " · " + j.actor) : (j.cwd || j.spec.workspace || "~"); }
  function needsAttention(j) { return (active(j) && j.state === "waiting_for_human") || (!active(j) && j.state !== "succeeded" && j.state !== "cancelled"); }

  function buildJobRow(j) {
    const row = node("div", undefined, "row conn");
    row.style.cursor = "pointer";
    if (j.id === selected) row.style.background = "var(--card-2)";
    row.append(brandIcon("", {
      fallbackSvg: j.persistent
        ? '<svg viewBox="0 0 20 20" fill="none"><path d="M4 6l4 4-4 4M10 14h6" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"/></svg>'
        : '<svg viewBox="0 0 20 20" fill="none"><path d="M6 5l9 5-9 5z" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round"/></svg>'
    }));
    const who = node("div", undefined, "who");
    const tLine = node("div", undefined, "title-line");
    tLine.append(
      node("span", commandLabel(j), "name"),
      node("span", (j.persistent ? "SESSION·" : "") + (j.mode || "exec").toUpperCase(), "ag-ver")
    );
    const dur = formatDuration((active(j) ? Date.now() : j.updated) - j.created);
    const stCls = active(j) || j.state === "succeeded" ? "on" : j.state === "cancelled" ? "wait" : "bad";
    const st = node("div", undefined, "ag-st " + stCls);
    st.append(node("i", undefined, "ag-dot"));
    let stMsg = active(j) && j.persistent ? "在线交互" : stateLabel(j.state);
    if (!active(j) && j.exit_code !== undefined) stMsg += " (exit=" + j.exit_code + ")";
    if (j.signal) stMsg += " [" + j.signal + "]";
    stMsg += " · " + (j.mode === "mcp" ? (j.node + " · " + j.actor) : (j.cwd || j.spec.workspace)) + (dur ? " · " + dur : "");
    st.append(node("span", stMsg, "ag-st-t"));
    who.append(tLine, st);
    row.append(who);

    const pinBtn = node("button", "", "pin-btn" + (pinnedJobs.has(j.id) ? " pinned" : ""));
    pinBtn.type = "button";
    pinBtn.title = pinnedJobs.has(j.id) ? "取消常显" : "始终显示在最上方";
    pinBtn.innerHTML = '<svg width="14" height="14" viewBox="0 0 20 20" fill="none"><path d="M6 2h8l-1 6 3 3v2H5v-2l3-3-1-6z" stroke="currentColor" stroke-width="1.4" stroke-linejoin="round"/><path d="M10 13v5" stroke="currentColor" stroke-width="1.4" stroke-linecap="round"/></svg>';
    pinBtn.onclick = e => {
      e.stopPropagation();
      if (pinnedJobs.has(j.id)) pinnedJobs.delete(j.id); else pinnedJobs.add(j.id);
      persistPins();
      renderJobs();
    };
    row.append(pinBtn);

    const openBtn = node("button", j.mode === "mcp" ? "查看调用" : active(j) ? "接入终端" : "查看输出", active(j) ? "primary" : "secondary");
    openBtn.type = "button";
    openBtn.onclick = e => { e.stopPropagation(); openJob(j.id); };
    row.append(openBtn);
    row.onclick = () => openJob(j.id);
    return row;
  }

  function renderJobs() {
    const activeJobs = getJobs().filter(active);
    $("badge-jobs").textContent = activeJobs.length || getJobs().length;

    const q = $("job-search").value.trim().toLowerCase();
    const wsFilter = $("job-ws-filter").value;
    const filtered = getJobs().filter(j => {
      if (wsFilter && j.spec.workspace !== wsFilter) return false;
      if (jobFilterState === "session" && !j.persistent) return false;
      if (jobFilterState === "active" && !active(j)) return false;
      if (jobFilterState === "failed" && (active(j) || j.state === "succeeded")) return false;
      if (!q) return true;
      return commandLabel(j).toLowerCase().includes(q) || j.id.includes(q) || String(j.pid || "").includes(q) || (j.cwd || "").toLowerCase().includes(q);
    });

    for (const id of [...pinnedJobs]) if (!getJobs().some(j => j.id === id)) pinnedJobs.delete(id);

    const pinnedBox = $("job-pinned");
    const pinnedList = filtered.filter(j => pinnedJobs.has(j.id));
    pinnedBox.replaceChildren();
    pinnedBox.hidden = pinnedList.length === 0;
    for (const j of pinnedList) pinnedBox.append(buildJobRow(j));

    const rest = filtered.filter(j => !pinnedJobs.has(j.id));
    const groups = new Map();
    for (const j of rest) {
      const key = jobGroupKey(j);
      if (!groups.has(key)) groups.set(key, []);
      groups.get(key).push(j);
    }
    const groupEntries = [...groups.entries()].sort((a, b) => {
      const aAttn = a[1].some(needsAttention), bAttn = b[1].some(needsAttention);
      if (aAttn !== bAttn) return aAttn ? -1 : 1;
      const aT = Math.max(...a[1].map(j => j.updated)), bT = Math.max(...b[1].map(j => j.updated));
      return bT - aT;
    });

    const jobList = $("job-list");
    jobList.replaceChildren();
    $("jobs-empty").hidden = filtered.length > 0;

    for (const [key, groupJobs] of groupEntries) {
      groupJobs.sort((a, b) => b.updated - a.updated);
      const attn = groupJobs.some(needsAttention);
      const isOpen = openGroups.has(key) || attn || groupEntries.length === 1;
      const wrap = node("div", undefined, "job-group");
      const head = node("div", undefined, "job-group-head" + (isOpen ? " open" : ""));
      head.append(node("span", "▸", "chev"));
      head.append(node("span", jobGroupLabel(groupJobs[0]), "job-group-title"));
      const runningN = groupJobs.filter(active).length;
      head.append(node("span", runningN ? (runningN + " 个正在运行") : (formatDuration(Date.now() - groupJobs[0].updated) + "前"), "job-group-meta"));
      head.append(node("span", String(groupJobs.length), "job-group-count"));
      const body = node("div", undefined, "job-group-body" + (isOpen ? " open" : ""));
      const inner = node("div", undefined, "job-group-body-inner");
      for (const j of groupJobs) inner.append(buildJobRow(j));
      body.append(inner);
      head.onclick = () => {
        if (openGroups.has(key)) openGroups.delete(key); else openGroups.add(key);
        renderJobs();
      };
      wrap.append(head, body);
      jobList.append(wrap);
    }
  }

  $("job-search").oninput = renderJobs;
  $("job-ws-filter").onchange = renderJobs;
  for (const b of document.querySelectorAll("#job-state-tabs .seg")) {
    b.onclick = () => {
      jobFilterState = b.dataset.state;
      for (const x of document.querySelectorAll("#job-state-tabs .seg")) x.classList.toggle("active", x === b);
      renderJobs();
    };
  }

  function stopJobSSE() {
    jobView.advance();
    if (sseAbort) { sseAbort.abort(); sseAbort = null; }
  }

  function applyStreamChunk(v) {
    const j = v.job;
    jobCalls.show(j);
    const nodeBadge = getActiveNode() !== "local" ? ("@" + getActiveNode() + " · ") : "";
    $("detail-title").textContent = nodeBadge + commandLabel(j);
    const metaParts = ["id=" + j.id.slice(0, 12), "mode=" + (j.mode || "exec")];
    if (j.pid) metaParts.push("pid=" + j.pid);
    if (j.cwd) metaParts.push("cwd=" + j.cwd);
    if (j.exit_code !== undefined && !active(j)) metaParts.push("exit=" + j.exit_code);
    $("detail-meta").textContent = metaParts.join(" · ");

    const isRunning = active(j);
    const acceptsStdin = isRunning && (j.persistent || j.mode === "pty" || j.mode === "stream" || j.stdin_open);
    $("term-signal-bar").hidden = !isRunning;
    $("resize-pty-btn").hidden = !(isRunning && j.mode === "pty");
    if (j.cols && j.rows) $("resize-pty-btn").textContent = j.cols + "×" + j.rows;
    $("term-input-form").hidden = !acceptsStdin;
    $("term-prompt-cwd").textContent = j.mode === "pty" ? ((j.cwd || "~").split("/").pop() + " %") : "stdin>";

    if (v.reset) $("output").textContent = "";
    const chunk = activeStreamFilter === "stdout" ? (v.stdout || "")
      : activeStreamFilter === "stderr" ? (v.stderr || "")
      : (v.text || "");
    if (chunk) {
      $("output").textContent += chunk;
      if (autoScroll) $("output").scrollTop = $("output").scrollHeight;
    }
    offset = v.next_cursor ?? v.offset ?? offset;
    logDrained=!isRunning&&v.more===false;
    $("log-note").textContent = j.truncated
      ? "较早日志已按容量上限截断。"
      : ("SSE 实时流游标 " + offset + " B · 视图: " + activeStreamFilter);
  }

  function resumeJobStream(){
    if(!selected||logDrained||sseAbort||getCurrentPanel()!=="jobs"||document.hidden||selected.startsWith("mcpjob-"))return;
    const cur=getJobs().find(j=>j.id===selected);
    if(!cur||active(cur))startJobSSE(selected);
    else loadLog().catch(()=>{});
  }

  async function startJobSSE(id) {
    stopJobSSE();
    const ctrl = new AbortController();
    sseAbort = ctrl;
    try {
      const res = await fetch("/api/v1" + nodePath("/jobs/" + encodeURIComponent(id) + "/events?cursor=" + offset + "&stream=" + activeStreamFilter), {
        headers: { Authorization: "Bearer " + getToken(), Accept: "text/event-stream" },
        signal: ctrl.signal
      });
      if (!res.ok || !res.body) {
        if(sseAbort!==ctrl||ctrl.signal.aborted)return;
        sseAbort=null;
        await loadLog();
        return;
      }
      for await(const frame of eventFrames(res.body,ctrl.signal,8<<20)){
        if(selected!==id||sseAbort!==ctrl||ctrl.signal.aborted)return;
        try{applyStreamChunk(JSON.parse(frame.data));}catch{}
      }
    } catch {
      if(sseAbort===ctrl&&!ctrl.signal.aborted){sseAbort=null;await loadLog().catch(()=>{});}
    } finally {
      if (sseAbort === ctrl) sseAbort = null;
    }
  }

  async function openJob(id) {
    stopJobSSE();
    selected=""; // navigation must not resume the previous task
    panel("jobs");
    selected = id;
    logDrained=false;
   lastRPCView="";
    offset = 0;
    $("output").textContent = "";
    jobCalls.clear();
    $("detail").hidden = false;
    renderJobs();
    const stamp=jobView.current();
    await loadLog();
    if(!jobView.valid(stamp)||selected!==id||getCurrentPanel()!=="jobs"||document.hidden)return;
    const cur = getJobs().find(j => j.id === id);
   if(!logDrained&&!id.startsWith("mcpjob-")&&(!cur || active(cur))) startJobSSE(id);
    if (!$("term-input-form").hidden) $("term-stdin-input").focus();
  }

  let lastRPCView="";
  function applyRPCResult(v){
   const j=v.job;
   jobCalls.show(j);
   $("detail-title").textContent=commandLabel(j);
   $("detail-meta").textContent=["id="+j.id,"node="+j.node,"actor="+j.actor,"revision="+j.revision,(j.state==="failed"?"调用失败":stateLabel(j.state))].join(" · ");
   $("term-signal-bar").hidden=true;$("resize-pty-btn").hidden=true;$("term-input-form").hidden=true;$("stream-filter-tabs").hidden=true;
   $("rpc-cancel").hidden=!active(j);
   const box=$("rpc-result");box.hidden=false;$("output").hidden=true;
   $("toggle-autoscroll").hidden=true;
   const viewKey=[j.id,j.state,j.updated,v.result_unavailable,!!v.result,v.message].join("|");
   if(lastRPCView===viewKey)return;
   lastRPCView=viewKey;box.replaceChildren();
   if(v.message)box.append(node("p",v.message,"cap-muted"));
   if(v.result){
    for(const item of v.result.content||[]){
     if(item.type==="text"){box.append(node("pre",item.text||"","pg-pre"));continue}
     if((item.type==="image"&&["image/png","image/jpeg","image/gif","image/webp"].includes(item.mimeType))||(item.type==="audio"&&["audio/wav","audio/mpeg","audio/ogg","audio/mp4"].includes(item.mimeType))){
      const media=document.createElement(item.type==="image"?"img":"audio");media.src="data:"+item.mimeType+";base64,"+item.data;
      if(item.type==="image"){media.alt="MCP 图片结果";media.style.maxWidth="100%"}else media.controls=true;
      box.append(media);continue
     }
     box.append(node("pre",JSON.stringify(item,null,2),"pg-pre"));
    }
    if(v.result.structuredContent!==undefined)box.append(node("pre",JSON.stringify(v.result.structuredContent,null,2),"pg-pre"));
   }
   $("log-note").textContent=active(j)?"RPC 正在运行，等待完整结果（不是终端输出流）":"RPC 调用结果 · 取消不保证撤销远端副作用";
  }
  $("rpc-cancel").onclick=async()=>{
   if(!selected?.startsWith("mcpjob-"))return;
   try{await api(nodePath("/jobs/"+encodeURIComponent(selected)+"/stop"),"POST");await loadLog();await refresh()}catch(e){showError(e)}
  };
  function loadLog(){
    if(!selected||logDrained||sseAbort)return Promise.resolve();
    const id=selected,stamp=jobView.current(),target=getActiveNode(),filter=activeStreamFilter,session=api.stamp(),cursor=offset;
    const valid=()=>jobView.valid(stamp)&&selected===id&&getActiveNode()===target&&activeStreamFilter===filter&&api.stamp()===session&&offset===cursor;
    const key=JSON.stringify([stamp,id,target,filter,cursor,session]);
    if(logFlight?.key===key)return logFlight.promise;
    const promise=(async()=>{
      if(id.startsWith("mcpjob-")){
        const v=await api(nodePath("/jobs/"+encodeURIComponent(id)+"/result"));
        if(valid())applyRPCResult(v);return;
      }
      $("rpc-result").hidden=true;$("rpc-cancel").hidden=true;$("output").hidden=false;$("stream-filter-tabs").hidden=false;$("toggle-autoscroll").hidden=false;
      const v=await api(nodePath("/jobs/"+encodeURIComponent(id)+"/logs?offset="+cursor+"&stream="+filter));
      if(valid())applyStreamChunk(v);
    })().finally(()=>{if(logFlight?.promise===promise)logFlight=null;});
    logFlight={key,promise};return promise;
  }

  for (const b of document.querySelectorAll("#stream-filter-tabs .seg")) {
    b.onclick = () => {
      activeStreamFilter = b.dataset.stream;
      for (const x of document.querySelectorAll("#stream-filter-tabs .seg")) x.classList.toggle("active", x === b);
      stopJobSSE();
      offset = 0;logDrained=false;
      $("output").textContent = "";
      const stamp=jobView.current();
      loadLog().then(() => { if(jobView.valid(stamp))resumeJobStream(); }).catch(showError);
    };
  }
  $("copy-output").onclick = async () => {
    try { await navigator.clipboard.writeText(selected?.startsWith("mcpjob-")?$("rpc-result").textContent:$("output").textContent); toast("已复制输出"); } catch {}
  };
  $("toggle-autoscroll").onclick = () => {
    autoScroll = !autoScroll;
    $("toggle-autoscroll").classList.toggle("active", autoScroll);
  };
  for (const btn of document.querySelectorAll("#term-signal-bar [data-sig]")) {
    btn.onclick = async () => {
      if (!selected) return;
      const sig = btn.dataset.sig;
      try {
        await api(nodePath("/jobs/" + encodeURIComponent(selected) + "/io"), "POST", sig === "EOF" ? { eof: true } : { signal: sig });
        toast("已发送 " + sig);
        setTimeout(() => { loadLog().catch(() => {}); refresh().catch(() => {}); }, 180);
      } catch (e) { showError(e); }
    };
  }
  $("resize-pty-btn").onclick = async () => {
    if (!selected) return;
    const val = prompt("输入伪终端列×行（例如 140x40）：", "140x40");
    if (!val) return;
    const m = val.trim().match(/^(\d+)\s*[xX×,]\s*(\d+)$/);
    if (!m) { showError(new Error("格式示例：140x40")); return; }
    try {
      await api(nodePath("/jobs/" + encodeURIComponent(selected) + "/io"), "POST", { cols: Number(m[1]), rows: Number(m[2]) });
      toast("已调整窗口尺寸：" + m[1] + "×" + m[2]);
      await loadLog();
    } catch (e) { showError(e); }
  };
  $("stop-job").onclick = async () => {
    if (!selected) return;
    try {
      await api(nodePath("/jobs/" + encodeURIComponent(selected) + "/stop"), "POST");
      await refresh();
      await loadLog();
    } catch (err) { showError(err); }
  };
  $("term-input-form").onsubmit = async e => {
    e.preventDefault();
    if (!selected) return;
    const raw = $("term-stdin-input").value;
    $("term-stdin-input").value = "";
    try {
      await api(nodePath("/jobs/" + encodeURIComponent(selected) + "/io"), "POST", {
        stdin: raw + "\n",
        cursor: offset,
        stream: activeStreamFilter,
        wait_ms: 180
      });
      await loadLog();
      await refresh();
    } catch (err) { showError(err); }
  };

  function resetSelection() { stopJobSSE(); selected = ""; offset = 0; logDrained = false; lastRPCView = ""; }
  function resetCursor() { selected = ""; offset = 0; logDrained = false; }
  // 定时巡检：选中任务且没有实时流时按轮询补日志。
  function pollLog() { if (selected && !$("jobs").hidden && !sseAbort) loadLog().catch(() => {}); }

  return { openJob, renderWorkspaces, renderJobs, resetWorkspaceEditor, startNewSession, resumeJobStream, stopJobSSE, selected: () => selected, resetSelection, resetCursor, pollLog };
}
