// Only injected by the native desktop host. Publish actual header gaps,
// not a hard-coded strip that would intercept buttons or form controls.
(() => {
  const bridge = window.webkit?.messageHandlers?.magtermDragRegions;
  if (!bridge) return;
  const top = document.querySelector("header.top");
  const actions = document.querySelector(".top-actions");
  const side = document.querySelector(".side-top");
  if (!top || !actions || !side) return;
  const gap = document.createElement("div");
  gap.className = "native-window-drag";
  gap.setAttribute("aria-hidden", "true");
  top.insertBefore(gap, actions);
  const sideGap = gap.cloneNode();
  side.append(sideGap);
  let pending = false, last = "";
  function publish() {
    pending = false;
    const regions = [gap, sideGap].flatMap(el => {
      const r = el.getBoundingClientRect();
      if (r.width < 3 || r.height < 3 || r.right <= 0 || r.left >= innerWidth) return [];
      const x = Math.max(0,r.left), right = Math.min(innerWidth,r.right);
      if (right <= x || document.elementFromPoint((x+right)/2,r.top+r.height/2) !== el) return [];
      return [[x,r.top,right-x,r.height]];
    });
    // When logged out, the empty top of the login page is also a titlebar.
    const login = document.querySelector("#login");
    if (login && !login.hidden && login.getClientRects().length && document.elementFromPoint(innerWidth/2,20)?.closest("#login")) {
      regions.push([96,0,Math.max(0,innerWidth-96),46]);
    }
    const next = JSON.stringify(regions);
    if (last !== next) { last = next; bridge.postMessage(regions); }
  }
  function schedule() { if (!pending) {pending = true; requestAnimationFrame(publish);} }
  const resize = new ResizeObserver(schedule);
  for (const el of [top,side,gap,sideGap,actions,document.documentElement]) resize.observe(el);
  new MutationObserver(schedule).observe(document.body,{subtree:true,childList:true,attributes:true,attributeFilter:["class","hidden","style","open"]});
  window.addEventListener("resize",schedule);
  document.addEventListener("transitionend",schedule,true);
  schedule();
})();
