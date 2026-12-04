// 存储占用统计与旧版本缓存清理。
// 主文件只注入依赖并调用返回的方法；本区的状态与事件绑定都收在这里。
import {active, node} from "./dom.js";

export function createStorage({api, toast, showError, refresh, getMe}) {
  const $ = id => document.getElementById(id);
  /* ==================== STORAGE & UPDATE CACHE PRUNE ==================== */
  function fmtStorageBytes(bytes) {
    if (!Number.isFinite(bytes) || bytes <= 0) return "0 KB";
    if (bytes >= 1024 * 1024 * 1024) return (bytes / (1024 * 1024 * 1024)).toFixed(2) + " GB";
    if (bytes >= 1024 * 1024) return (bytes / (1024 * 1024)).toFixed(1) + " MB";
    return Math.max(1, Math.round(bytes / 1024)) + " KB";
  }

  const storageClassLabels = {
    "update-cache": "历史升级安装包缓存（过期可安全清理）",
    "execution-history": "命令与终端执行输出日志",
    "authoritative-database": "核心数据库（权限、拓扑与通信记录）",
    "rollback-and-configuration-backups": "宿主配置与自动回滚备份",
    "relay-artifacts": "跨网中继组件制品",
    "active-runtime": "当前运行态锁与临时句柄",
    "configuration-or-unknown": "本机密钥与连接配置"
  };

  async function refreshStorage() {
    if (!getMe()?.admin) return;
    const sumEl = $("storage-summary"), listEl = $("storage-items-list"), pruneBtn = $("storage-prune-btn");
    if (!sumEl || !listEl || !pruneBtn) return;
    const rep = await api("/storage");
    const reclaim = rep.reclaimable_bytes || 0;
    sumEl.textContent = "总计 " + fmtStorageBytes(rep.total_bytes || 0) + (reclaim > 0 ? (" · 可安全释放 " + fmtStorageBytes(reclaim)) : " · 无冗余缓存");
    pruneBtn.disabled = reclaim <= 0;
    pruneBtn.textContent = reclaim > 0 ? ("一键清理旧版升级缓存（释放 " + fmtStorageBytes(reclaim) + "）") : "暂无可清理的旧版缓存";

    const grouped = new Map();
    for (const it of (rep.items || [])) {
      const prev = grouped.get(it.class) || { bytes: 0, files: 0, names: [] };
      prev.bytes += it.bytes || 0;
      prev.files += it.files || 0;
      prev.names.push(it.path);
      grouped.set(it.class, prev);
    }
    listEl.replaceChildren();
    const ordered = [...grouped.entries()].sort((a, b) => b[1].bytes - a[1].bytes);
    for (const [cls, info] of ordered) {
      if (info.bytes <= 0) continue;
      const row = node("div", undefined, "cap-row");
      const who = node("div", undefined, "cap-who");
      who.append(
        node("strong", storageClassLabels[cls] || cls),
        node("div", info.names.slice(0, 4).join(", ") + (info.names.length > 4 ? " 等" : "") + " · " + info.files + " 个文件", "cap-muted")
      );
      row.append(who, node("span", fmtStorageBytes(info.bytes), "ag-ver"));
      listEl.append(row);
    }
  }

  if ($("storage-refresh-btn")) {
    $("storage-refresh-btn").onclick = () => refreshStorage().then(() => toast("已重新统计本机存储占用")).catch(showError);
  }
  if ($("storage-prune-btn")) {
    $("storage-prune-btn").onclick = async () => {
      const btn = $("storage-prune-btn");
      btn.disabled = true;
      try {
        const rep = await api("/storage/prune-updates", "POST", { apply: true });
        toast("已清理 " + (rep.removed?.length || 0) + " 个旧版本缓存，释放 " + fmtStorageBytes(rep.removed_bytes || 0));
        await refreshStorage();
      } catch (e) { showError(e); await refreshStorage().catch(() => {}); }
    };
  }

  return { refreshStorage };
}
