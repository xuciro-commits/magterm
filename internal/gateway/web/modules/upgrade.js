import {node,confirmDialog} from "./dom.js";

export function createUpgrade({api, toast, showError, getMe, getToken}) {
  const $ = id => document.getElementById(id);
  let updateState = null;
  let updatePollTimer = null;
  let updateWaitingReload = false;
  let updateReloadIssued = false;
  let updateCheckPromise = null;
  let updateCheckFresh = false;
  let updateSnapshotEpoch=0;

  function formatBytesSpeed(bps) {
    if (!bps || bps <= 0) return "";
    if (bps >= 1e6) return (bps / 1e6).toFixed(1) + " MB/s";
    if (bps >= 1e3) return Math.round(bps / 1e3) + " KB/s";
    return bps + " B/s";
  }

  function updateStepText(u) {
    const stepMap = { verifying: "校验签名与哈希…", unpacking: "解压安装包…", preflight: "预检新版本…", swapping: "原子替换中…" };
    if (u.step && stepMap[u.step]) return stepMap[u.step];
    if (u.total > 0) {
      const pct = Math.min(100, Math.max(0, Math.floor(((u.done || 0) / u.total) * 100)));
      const sp = formatBytesSpeed(u.speed);
      return "下载中 " + pct + "%" + (sp ? " · " + sp : "");
    }
    return "下载中…";
  }

  let releaseNotesEpoch=0,releaseHistoryEpoch=0;
  function renderReleaseNotes(target,releases){
   target.replaceChildren();
   if(!releases.length){target.append(node("p","暂无已公开的更新说明。"));return}
   for(const r of releases){
    const section=node("section"),heading=node("h4","v"+r.version);
    section.append(heading);
    if(r.published_at)section.append(node("small",new Date(r.published_at).toLocaleDateString()));
    const body=(r.notes||"").trim();
    if(!body){section.append(node("p","此版本没有发布更新说明。"));target.append(section);continue}
    let parent=section,list=null;
    for(const line of body.split(/\r?\n/)){
     const h=line.match(/^#{1,6}\s+(.+)$/),item=line.match(/^[-*]\s+(.+)$/);
     if(h){list=null;parent=section;
      if(/详细变更|技术细节|提交记录|完整变更|full changelog/i.test(h[1])){
       const details=node("details");details.append(node("summary",h[1]));section.append(details);parent=details;
      }else section.append(node("strong",h[1]));
     }else if(item){if(!list){list=node("ul");parent.append(list)}list.append(node("li",item[1]))}
     else if(line.trim()){list=null;parent.append(node("p",line))}
    }
    target.append(section);
   }
  }
  function loadUpgradeNotes(u) {
    renderReleaseNotes($("update-modal-notes"), [{ version: u.latest, notes: u.notes }]);
  }
  function closeUpdateModal() {
    ++releaseNotesEpoch;
    const b = $("update-backdrop");
    if (b) b.hidden = true;
  }

  function openUpdateModal(u) {
    const b = $("update-backdrop");
    if (!b || !u) return;
    $("update-modal-title").textContent = u.name || ("发现新版本 v" + u.latest);
    $("update-modal-ver").textContent = "v" + u.current + " → v" + u.latest;
    const sizeStr = u.asset_size ? ((u.asset_size / 1e6).toFixed(1) + " MB · ") : "";
    const modeStr = u.socket_activated ? "launchd 端口托管已启用，切换期间请求可能等待，窗口原位刷新" : "空闲时自动替换并重载，窗口原位刷新";
    const identityChange = u.state === "error" && (u.error || "").includes("签名身份不一致");
    $("update-modal-meta").textContent = identityChange ? u.error : sizeStr + modeStr;

    const link = $("update-modal-link");
    if (u.url) { link.href = u.url; link.hidden = false; } else { link.hidden = true; }
    const applyBtn = $("update-modal-apply");
    applyBtn.disabled = !u.can_apply || identityChange;
    applyBtn.textContent = identityChange ? "请前往 Release 手动安装" : u.can_apply ? "下载并无缝升级" : "请前往 Release 手动下载";
    applyBtn.onclick = () => {
      closeUpdateModal();
      triggerUpdateApply("idle");
    };
    b.hidden = false;
    loadUpgradeNotes(u);
  }

  function reloadAfterVersionChange(version, expected) {
    if (updateReloadIssued) return;
    updateReloadIssued = true;
    if (expected && version === expected) {
      try { sessionStorage.setItem("magterm_just_upgraded", version); } catch {}
    }
    location.reload();
  }

  function acceptUpdateSnapshot(u) {
    if (updateReloadIssued || !u) return;
    const prev = updateState;
    if (prev?.current && u.current && prev.current !== u.current) {
      reloadAfterVersionChange(u.current, prev.latest);
      return;
    }
    updateState = u;
    renderUpdateButton(u);
    scheduleUpdatePoll(u);
  }

  function waitForUpgradedDaemon(prevVer, expected) {
    if (updateWaitingReload || updateReloadIssued) return;
    updateWaitingReload = true;
    const started = Date.now();
    const poll = async () => {
      try {
        const response=await fetch("/healthz", {cache:"no-store",signal:AbortSignal.timeout(3000)});
        const h=response.ok?await response.json():null;
        if(h?.status==="ok"&&h.version&&h.version!==prevVer){
          reloadAfterVersionChange(h.version,expected);
          return;
        }
      } catch {}
      if(Date.now()-started<45000&&!updateReloadIssued)setTimeout(poll,400);
      else {updateWaitingReload=false;if(!updateReloadIssued){refreshUpdateStatus();showError(new Error("新版尚未确认启动，请查看更新状态与诊断记录。"))}}
    };
    setTimeout(poll,300);
  }

  function triggerUpdateApply(when) {
    ++updateSnapshotEpoch;
    api("/update/apply", "POST", { when })
      .then(acceptUpdateSnapshot)
      .catch(e => {
        showError(e);
        refreshUpdateStatus();
      });
  }

  function scheduleUpdatePoll(u) {
    clearTimeout(updatePollTimer);
    if (!u || updateReloadIssued) return;
    if (["downloading", "verifying", "waiting"].includes(u.state)) {
      updatePollTimer = setTimeout(refreshUpdateStatus, 700);
    } else if (u.state === "restarting") {
      waitForUpgradedDaemon(u.current,u.latest);
    }
  }

  function checkStatusText(u){
   if(!u)return "尚未检查软件更新";
   const version="当前 v"+(u.current||"—");
   const latest=u.latest&&u.latest!==u.current?" · 最新 v"+u.latest:"";
   if(u.state==="waiting")return version+latest+" · 安装包已校验，等待 "+Math.max(0,(u.busy_jobs||0)-(u.busy_sessions||0))+" 项任务 / "+(u.busy_sessions||0)+" 个终端会话空闲后升级";
   if(u.state==="ready")return version+latest+" · 安装包已就绪"+(u.error?" · "+u.error:"，可点击升级");
   if(["downloading","verifying","restarting"].includes(u.state))return version+latest+" · "+(u.state==="restarting"?"正在切换":updateStepText(u));
   if(u.check_error)return version+latest+" · 检查失败："+u.check_error;
   if(u.state==="error")return version+latest+" · "+(u.error||"升级失败");
   if(updateCheckPromise||u.checking)return version+latest+" · 正在检查最新发布…";
   return version+latest+(u.latest===u.current?" · 已是最新版本":u.latest?" · 发现新版本":" · 尚未确认最新版本")+(u.checked_at?" · "+new Date(u.checked_at).toLocaleString():"");
  }
  function renderCheckUpdate(u) {
   const checking=!!updateCheckPromise||!!u?.checking;
   for(const id of ["check-update-btn","system-check-update-btn"]){
    const btn=$(id);if(!btn)continue;
    if(id==="check-update-btn")btn.hidden=!getMe()?.admin;
    // A manual click while a background check is running may request a fresh
    // revalidation; multiple manual requests still coalesce.
    btn.disabled=checking&&updateCheckFresh;
    btn.textContent=checking?"检查中…":id==="system-check-update-btn"?"检查软件更新":"检查更新";
    btn.title=checkStatusText(u);
   }
   const status=$("system-update-status");if(status)status.textContent=checkStatusText(u);
  }
  function checkForUpdates(notify=false) {
   if(!getMe()?.admin)return Promise.resolve(null);
   if(updateCheckPromise){
    const flight=updateCheckPromise;
    if(notify&&!updateCheckFresh)return flight.catch(()=>null).then(()=>checkForUpdates(true));
    return flight.then(u=>{if(notify)reportCheck(u);return u});
   }
   const requestToken=getToken(),epoch=++updateSnapshotEpoch;
   updateCheckFresh=notify;
   updateCheckPromise=api("/update/check","POST",{fresh:notify}).then(u=>{
    if(getToken()!==requestToken||!getMe()?.admin||epoch!==updateSnapshotEpoch)return null;
    acceptUpdateSnapshot(u);return u;
   }).finally(()=>{updateCheckPromise=null;updateCheckFresh=false;renderCheckUpdate(updateState)});
   renderCheckUpdate(updateState);
   return updateCheckPromise.then(u=>{if(notify)reportCheck(u);return u});
  }
  function reportCheck(u){
   if(!u)return;
   if(u.check_error||u.state==="error"){showError(new Error(checkStatusText(u)));return}
   toast(checkStatusText(u));
  }
  $("check-update-btn").onclick=()=>checkForUpdates(true).catch(showError);
  document.addEventListener("magterm:console-open",()=>checkForUpdates(false).catch(()=>{}));
  function renderUpdateButton(u) {
    renderCheckUpdate(u);
    const btn = $("update-btn");
    const label = $("update-btn-label");
    if (!btn || !label) return;
    if (!u || !u.latest || u.state === "idle" || u.state === "checking") {
      btn.hidden = true;
      return;
    }
    btn.hidden = false;
    btn.classList.remove("busy", "waiting", "err");

    if (u.state === "downloading" || u.state === "verifying") {
      btn.classList.add("busy");
      label.textContent = updateStepText(u);
      btn.title = "正在下载并校验 v" + u.latest;
      btn.onclick = null;
      return;
    }
    if (u.state === "restarting") {
      btn.classList.add("busy");
      label.textContent = "正在无缝切换…";
      btn.title = "新版本 v" + u.latest + " 接管端口后将自动原位刷新";
      btn.onclick = null;
      waitForUpgradedDaemon(u.current,u.latest);
      return;
    }
    if (u.state === "waiting") {
      btn.classList.add("waiting");
      label.textContent = "等待空闲升级";
      btn.title = checkStatusText(u) + "；点击可选择立即切换";
      btn.onclick = async () => {if(await confirmDialog(checkStatusText(u)+"。立即切换可能中断现有任务，是否继续？",{confirmText:"立即切换",danger:true}))triggerUpdateApply("now");};
      return;
    }
    if (u.state === "error") {
      btn.classList.add("err");
      const identityChange = (u.error || "").includes("签名身份不一致");
      label.textContent = identityChange ? "需要迁移签名" : "升级失败 · 重试";
      btn.title = (u.error || "下载或校验失败") + (identityChange ? "（查看安装说明）" : "（点击重试）");
      btn.onclick = () => identityChange ? openUpdateModal(u) : triggerUpdateApply("idle");
      return;
    }
    label.textContent = "更新 v" + u.latest;
    btn.title = "发现新版本 v" + u.latest + "（当前 v" + u.current + "），点击查看更新内容并无缝升级";
    btn.onclick = () => openUpdateModal(u);
  }

  function refreshUpdateStatus() {
    if (!getMe()?.admin||updateCheckPromise) return;
    const epoch=updateSnapshotEpoch;
    api("/update")
      .then(u=>{if(epoch===updateSnapshotEpoch&&getMe()?.admin)acceptUpdateSnapshot(u)})
      .catch(() => {
        if(!updateReloadIssued&&["downloading","verifying","waiting","restarting"].includes(updateState?.state)){
          clearTimeout(updatePollTimer);
          updatePollTimer=setTimeout(refreshUpdateStatus,700);
        }
      });
  }

  if ($("update-modal-cancel")) $("update-modal-cancel").onclick = closeUpdateModal;
  if ($("update-backdrop")) {
    $("update-backdrop").onclick = e => { if (e.target === $("update-backdrop")) closeUpdateModal(); };
  }
  try {
    const upgraded = sessionStorage.getItem("magterm_just_upgraded");
    if (upgraded) {
      sessionStorage.removeItem("magterm_just_upgraded");
      setTimeout(() => toast("已更新至 v" + upgraded), 400);
    }
  } catch {}

  function reset() { clearTimeout(updatePollTimer); }

  return { checkForUpdates, refreshUpdateStatus, reloadAfterVersionChange, reset };
}
