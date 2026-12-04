// 桌面驱动：CUA Driver、macOS 权限与智能体浏览器状态。
// 主文件只注入依赖并调用返回的方法；本区的状态与事件绑定都收在这里。
import {brandIcon, node} from "./dom.js";

export function createDesktopDriver({api, connectionsCtl, panel, showError, toast, getMe}) {
  const $ = id => document.getElementById(id);
  let desktopInfo = null;

  /* ==================== DESKTOP DRIVER (CUA DRIVER + MACOS TCC) ==================== */
  async function refreshDesktop() {
    if (!getMe()?.admin) return;
    const [deskRes, glassRes] = await Promise.all([api("/desktop"), api("/glass/status").catch(() => null)]);
    desktopInfo = deskRes;
    const glass = glassRes || {};
    const box = $("desktop-list");
    box.replaceChildren();

    const cua = desktopInfo.cua_driver || {};
    const tcc = desktopInfo.magterm_tcc || {};
    const browser = desktopInfo.agent_browser || {};

    const cuaReady = cua.installed && cua.accessibility && cua.screen_recording;
    $("cua-strip-summary").textContent = "桌面操控：" + (cuaReady ? "已就绪" : (cua.installed ? "待开权限" : "未安装")) + " · 网页操作：" + (browser.installed ? "已安装" : "未安装") + (glass.installed ? (" · 画面接管：" + (glass.running ? "运行中" : "已安装")) : "");

    /* Row 1: System Permissions for Magterm.app */
    const r2 = node("div", undefined, "row conn");
    r2.append(brandIcon("", {
      fallbackSvg: '<svg viewBox="0 0 20 20" fill="none"><path d="M10 2.5 15.5 4.5v4.5c0 3.4-2.3 6.1-5.5 7.4-3.2-1.3-5.5-4-5.5-7.4V4.5Z" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round"/></svg>'
    }));
    const w2 = node("div", undefined, "who");
    const tl2 = node("div", undefined, "title-line");
    tl2.append(node("span","Magterm 本机系统权限","name"),node("span","按需开启","ag-ver"));
    w2.append(tl2);
    const items=Array.isArray(tcc.items)?tcc.items:[];
    if(items.length){
      const list=node("div",undefined,"permission-list");
      for(const item of items){
        const row=node("div",undefined,"permission-row");
        const info=node("div",undefined,"permission-info");
        const title=node("div",undefined,"title-line");
        const state=node("span",({granted:"已验证 ✓",not_verified:"未验证",unknown:"未知"})[item.state]||"未知","tag");
        state.dataset.statusTone=item.state==="granted"?"normal":item.tier==="recommended"&&item.state==="not_verified"?"attention":"neutral";
        title.append(node("span",item.title,"name"),state);
        info.append(title,node("div",item.purpose||"","ag-st-t"));
        if(item.limitation){
          const details=node("details",undefined,"permission-limit");
          details.append(node("summary","检查说明"),node("div",item.limitation));
          info.append(details);
        }
        const openBtn=node("button","系统设置","quiet");openBtn.type="button";
        openBtn.onclick=async()=>{try{await api("/desktop/permissions/open","POST",{item:item.id});toast("已打开对应系统设置，授权后可重新检查");}catch(e){showError(e);}};
        row.append(info,openBtn);list.append(row);
      }
      w2.append(list);
      const check=node("button","重新检查","quiet");check.type="button";
      check.onclick=()=>refreshDesktop().catch(showError);
      r2.append(w2,check);
    }else{
      w2.append(node("div",tcc.supported?"暂未取得权限检查结果":"当前环境不支持 macOS 权限自检","ag-st-t"));
      r2.append(w2);
    }
    box.append(r2);

    /* Row 2: Desktop Window Control (Cua Driver) */
    const r1 = node("div", undefined, "row conn");
    r1.append(brandIcon("", {
      fallbackSvg: '<svg viewBox="0 0 20 20" fill="none"><rect x="3" y="3.5" width="14" height="9.5" rx="1.6" stroke="currentColor" stroke-width="1.5"/><circle cx="10" cy="8.2" r="2" stroke="currentColor" stroke-width="1.4"/><path d="M7.5 16.5h5M10 13v3.5" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg>'
    }));
    const w1 = node("div", undefined, "who");
    const tl1 = node("div", undefined, "title-line");
    tl1.append(node("span", "操控电脑桌面软件（后台点按与看窗口）", "name"), node("span", cua.version || (cua.installed ? "已安装" : "未安装"), "ag-ver"));
    const st1 = node("div", undefined, "ag-st " + (cuaReady ? "on" : cua.installed ? "wait" : ""));
    st1.append(
      node("i", undefined, "ag-dot"),
      node("span", !cua.installed ? "尚未安装桌面操控组件" : cuaReady ? "已就绪 · AI 可在后台查看和操作软件窗口，不会抢走你的鼠标" : "还差一步：请点右侧按钮打开辅助功能与屏幕录制开关", "ag-st-t"),
      node("span", "辅助功能：" + (cua.accessibility ? "已开启 ✓" : "未开启"), "ag-acc"),
      node("span", "屏幕录制：" + (cua.screen_recording ? "已开启 ✓" : "未开启"), "ag-acc")
    );
    w1.append(tl1, st1);
    r1.append(w1);
    if (cua.installed) {
      const grantBtn = node("button", cuaReady ? "重新检查权限" : "去开启桌面权限", cuaReady ? "secondary" : "primary");
      grantBtn.type = "button";
      grantBtn.onclick = async () => {
        try {
          await api("/desktop/grant", "POST", { target: "cua" });
          toast("已打开权限引导窗口，请在系统设置里打开开关");
        } catch (e) { showError(e); }
      };
      r1.append(grantBtn);
    }
    box.append(r1);

    /* Row 3: Automated Web Browser */
    const br = node("div", undefined, "row conn"), bw = node("div", undefined, "who");
    br.append(brandIcon("", {fallbackSvg:'<svg viewBox="0 0 20 20" fill="none"><circle cx="10" cy="10" r="7" stroke="currentColor" stroke-width="1.5"/><path d="M3 10h14M10 3c-4 4-4 10 0 14M10 3c4 4 4 10 0 14" stroke="currentColor" stroke-width="1.3"/></svg>'}));
    const bt = node("div", undefined, "title-line");
    bt.append(node("span", "自动操作网页浏览器", "name"), node("span", browser.version || (browser.installed ? "已安装" : "未安装"), "ag-ver"));
    bw.append(bt, node("div", "让 AI 自动打开网页、查资料和填表，可直接使用你浏览器里已登录的账号", "cap-muted"));
    br.append(bw);
    if (!browser.installed) br.append(connectionsCtl.copyControl("npm install -g agent-browser", "复制安装命令"));
    else br.append(connectionsCtl.copyControl("npm install -g agent-browser@latest", "复制升级命令"));
    const assign = node("button", "查看操作技能", "secondary");
    assign.type = "button"; assign.onclick = () => { $("skill-search").value = ""; panel("capabilities", "skills"); };
    br.append(assign);
    box.append(br);

    /* Row 4: Glass Visual Takeover Sidecar */
    const gr = node("div", undefined, "row conn"), gw = node("div", undefined, "who");
    gr.append(brandIcon("", {fallbackSvg:'<svg viewBox="0 0 20 20" fill="none"><rect x="2.5" y="4" width="15" height="10.5" rx="1.8" stroke="currentColor" stroke-width="1.5"/><path d="M7 17h6M10 14.5V17" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg>'}));
    const gt = node("div", undefined, "title-line");
    gt.append(node("span", "远程桌面画面临时接管（Glass 侧车）", "name"), node("span", !glass.installed ? "按需选装" : (glass.running ? "运行中" : "已安装"), "ag-ver"));
    const gst = node("div", undefined, "ag-st " + (glass.running ? "on" : glass.installed ? "wait" : ""));
    gst.append(
      node("i", undefined, "ag-dot"),
      node("span", !glass.installed ? "未安装 Glass 侧车；平时填验证码无需安装，仅在需要在手机浏览器里直接点按电脑画面时选装" : (glass.running ? "已就绪 · AI 遇到扫码或滑块验证时可生成一次性加密画面链接供你亲自操作" : "已安装 Glass，启动后即可随时远程画面接管"), "ag-st-t")
    );
    if (glass.installed) {
      gst.append(
        node("span", "画面采集：" + (glass.capturing ? "开启 ✓" : "待命"), "ag-acc"),
        node("span", "远程就绪：" + (glass.remote_ready ? "已就绪 ✓" : "仅局域网/待配置"), "ag-acc")
      );
    }
    gw.append(gt, gst);
    gr.append(gw);
    box.append(gr);
  }

  $("refresh-desktop-btn").onclick = () => refreshDesktop().then(() => toast("已刷新内置工具状态")).catch(showError);

  return { refreshDesktop };
}
