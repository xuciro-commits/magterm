// ==================== 五原子通用组件 ====================
// 全系统唯一的视觉语法：任何域（AI/活动/协同/设备/远程）里的任何一条信息，
// 本质上只能是以下五种原子之一。域决定内容，这个模块决定长相和交互。
// 依据：docs/adaptive-disclosure.md 第73行 Fact/Reference/Outstanding/Action/Receipt。
import { node } from "./dom.js";

/* ==================== 边沿触发入场（"信息跳到眼前"） ====================
   严格对应 docs/adaptive-disclosure.md 的边沿/电平触发区分：
   真实新事件首次出现时给一次就地动效；同一事件重绘多次绝不重放，
   否则就是用强制重复弥补无效提示——这是文档明确禁止的反模式。
   seenIds 由调用方持久化传入（不跨刷新保留是有意的：新一次会话重新"初见"一次）。 */
export function markEntrance(el, id, seenIds) {
  if (!seenIds.has(id)) {
    seenIds.add(id);
    el.classList.add("atom-enter");
    el.addEventListener("animationend", () => el.classList.remove("atom-enter"), { once: true });
  }
  return el;
}

/* ---- Fact 事实：已经发生、不会变的陈述。灰色文字，无交互。 ---- */
export function atomFact(text, { icon } = {}) {
  const el = node("span", undefined, "atom-fact");
  if (icon) el.append(node("i", undefined, "atom-fact-ic " + icon));
  el.append(node("span", text));
  return el;
}

/* ---- Reference 引用：指向另一实体的稳定链接。下划线样式，点击跳转但不离开当前上下文。 ---- */
export function atomReference(label, { onClick, title } = {}) {
  const el = node("button", label, "atom-ref");
  el.type = "button";
  if (title) el.title = title;
  if (onClick) el.onclick = e => { e.stopPropagation(); onClick(e); };
  return el;
}

/* ---- Outstanding 未决事项：需要响应才能消解。永远带颜色强调，永远可钉，永远计入全局未决。
   urgency: "normal"（琥珀，等待但不紧急）| "blocking"（红，真正阻塞执行）
   pinned 由调用方传入当前钉住状态；onPinToggle 由调用方决定钉住语义（不是所有 Outstanding 都允许取消钉，如主人指令）。 */
export function atomOutstanding({ text, urgency = "normal", pinned = false, pinnable = true, onPinToggle } = {}) {
  const wrap = node("div", undefined, "atom-outstanding " + urgency + (pinned ? " pinned" : ""));
  wrap.append(node("i", undefined, "atom-outstanding-dot"));
  wrap.append(node("span", text, "atom-outstanding-text"));
  if (pinnable) {
    const pinBtn = node("button", "", "atom-pin" + (pinned ? " pinned" : ""));
    pinBtn.type = "button";
    pinBtn.title = pinned ? "取消常显" : "始终显示在最上方";
    pinBtn.innerHTML = '<svg width="13" height="13" viewBox="0 0 20 20" fill="none"><path d="M6 2h8l-1 6 3 3v2H5v-2l3-3-1-6z" stroke="currentColor" stroke-width="1.4" stroke-linejoin="round"/><path d="M10 13v5" stroke="currentColor" stroke-width="1.4" stroke-linecap="round"/></svg>';
    pinBtn.onclick = e => { e.stopPropagation(); onPinToggle?.(!pinned); };
    wrap.append(pinBtn);
  }
  return wrap;
}

/* ---- Action 可发现动作：当前上下文里能做的下一步。按钮，只有主/次两级样式，全局统一。 ---- */
export function atomAction(label, { primary = false, onClick, disabled = false, danger = false } = {}) {
  const el = node("button", label, "atom-action" + (primary ? " primary" : " secondary") + (danger ? " danger" : ""));
  el.type = "button";
  el.disabled = !!disabled;
  if (onClick) el.onclick = e => { e.stopPropagation(); onClick(e); };
  return el;
}

/* ---- Receipt 回执：一个 Outstanding 被消解后留下的记录。带时间戳，默认收进历史，不占空间。 ---- */
export function atomReceipt({ text, time, domain } = {}) {
  const row = node("div", undefined, "atom-receipt");
  if (domain) row.append(node("span", domain, "atom-receipt-domain"));
  row.append(node("span", text, "atom-receipt-text"));
  if (time) row.append(node("span", time, "atom-receipt-time"));
  return row;
}

/* ==================== 通用分组折叠骨架 ====================
   任意域都可复用：钉住区常显 + 其余按 key 分组默认折叠 + 组内有 Outstanding 自动展开。
   这是所有域的列表（活动的任务、协同的消息线程、设备的事件……）共用的唯一折叠语法。 */
export function createFoldState() {
  return { openGroups: new Set() };
}

export function renderFoldedGroups({
  container,           // 承载分组的 DOM 容器（会被清空重建）
  items,                // 待分组的数据数组
  groupKey,             // (item) => string 分组键
  groupLabel,           // (firstItemInGroup) => string 组标题
  groupMeta,            // (groupItems) => string 组摘要（如"3 个在跑"）
  hasOutstanding,       // (item) => boolean 判断单项是否未决
  renderItem,           // (item) => HTMLElement 渲染单项为 DOM
  sortItem,             // (a, b) => number 组内排序
  state,                // createFoldState() 返回的状态对象
}) {
  container.replaceChildren();
  const groups = new Map();
  for (const it of items) {
    const key = groupKey(it);
    if (!groups.has(key)) groups.set(key, []);
    groups.get(key).push(it);
  }
  const entries = [...groups.entries()].sort((a, b) => {
    const aAttn = a[1].some(hasOutstanding), bAttn = b[1].some(hasOutstanding);
    if (aAttn !== bAttn) return aAttn ? -1 : 1;
    return 0;
  });
  for (const [key, groupItems] of entries) {
    if (sortItem) groupItems.sort(sortItem);
    const attn = groupItems.some(hasOutstanding);
    const isOpen = state.openGroups.has(key) || attn || entries.length === 1;
    const wrap = node("div", undefined, "fold-group");
    const head = node("div", undefined, "fold-group-head" + (isOpen ? " open" : ""));
    head.append(node("span", "▸", "chev"));
    head.append(node("span", groupLabel(groupItems[0]), "fold-group-title"));
    if (groupMeta) head.append(node("span", groupMeta(groupItems), "fold-group-meta"));
    head.append(node("span", String(groupItems.length), "fold-group-count"));
    const body = node("div", undefined, "fold-group-body" + (isOpen ? " open" : ""));
    const inner = node("div", undefined, "fold-group-body-inner");
    for (const it of groupItems) inner.append(renderItem(it));
    body.append(inner);
    head.onclick = () => {
      if (state.openGroups.has(key)) state.openGroups.delete(key); else state.openGroups.add(key);
      renderFoldedGroups({ container, items, groupKey, groupLabel, groupMeta, hasOutstanding, renderItem, sortItem, state });
    };
    wrap.append(head, body);
    container.append(wrap);
  }
}

/* ==================== 钉住区（常显，不受任何折叠规则影响） ==================== */
export function renderPinnedRail({ container, items, pinnedIds, renderItem }) {
  const pinnedList = items.filter(it => pinnedIds.has(it.id));
  container.replaceChildren();
  container.hidden = pinnedList.length === 0;
  for (const it of pinnedList) container.append(renderItem(it));
}
