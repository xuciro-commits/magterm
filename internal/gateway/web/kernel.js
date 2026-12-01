// Derived from Magpie's plugin page/slot/kit pattern (MIT; see docs/THIRD_PARTY_MAGPIE.txt).
// Trusted built-in plugins only; no i18n, remote scripts, or execution permissions.
(() => {
  const factories = new Map(), loaded = new Map(), pages = new Map(), active = new Map();
  let epoch = 0, current = "";
  const el = (tag, cls, text) => { const n = document.createElement(tag); if (cls) n.className = cls; if (text !== undefined) n.textContent = text; return n; };
  const ui = {
    el,
    button(label, onClick, cls = "secondary") {
      const b = el("button", cls, label); b.type = "button"; b.onclick = onClick; return b;
    },
    toggle(on, label, onChange) {
      const b = el("button", "lib-switch" + (on ? " on" : ""));
      b.type = "button"; b.setAttribute("role", "switch"); b.setAttribute("aria-checked", String(on)); b.setAttribute("aria-label", label); b.append(el("i"));
      b.onclick = () => { on = !on; b.classList.toggle("on", on); b.setAttribute("aria-checked", String(on)); onChange(on); };
      return b;
    },
    row(title, description, control) {
      const r = el("div", "row pref"), who = el("div", "who");
      who.append(el("div", "name", title));
      if (description) who.append(el("div", "sub", description));
      r.append(who); if (control) r.append(control); return r;
    }
  };
  function disposePage(p) {
    try { p.part.close?.(); } catch (e) { console.error(e); }
    for (const f of p.disposers.splice(0).reverse()) try { f(); } catch (e) { console.error(e); }
  }
  function fail(p, hook, err) {
    if (pages.get(p.part.key) !== p || p.broken) return;
    p.broken = true; disposePage(p);
    const card = el("div", "list"), button = ui.button("重试", () => {
      p.broken = false; p.main.innerHTML = p.part.html || ""; run(p, "mount", p.main);
      if (current === p.part.key) run(p, "open");
    });
    card.append(ui.row("此插件页面停止工作", String(err?.message || err), button));
    p.main.replaceChildren(card); console.error("[magterm]", p.part.key, hook, err);
  }
  function run(p, hook, ...args) {
    if (p.broken || typeof p.part[hook] !== "function") return;
    try { Promise.resolve(p.part[hook](...args)).catch(e => fail(p, hook, e)); } catch (e) { fail(p, hook, e); }
  }
  function add(m, part, navigate) {
    if (!/^[a-z][a-z0-9-]*$/.test(part.key) || part.key !== m.page || pages.has(part.key) || document.getElementById(part.key)) throw Error("重复或无效插件页面");
    const main = el("section", "panel"); main.id = part.key; main.hidden = true; main.innerHTML = part.html || "";
    document.querySelector('template[data-slot="page"]').before(main);
    const nav = el("button", "nav nav-child admin-only", part.title || m.name); nav.type = "button";
    nav.dataset.panel = part.key; nav.dataset.group = "运行观测"; nav.dataset.crumb = part.title || m.name;
    if (part.icon) { const icon = document.createElementNS("http://www.w3.org/2000/svg", "svg"); icon.setAttribute("viewBox", "0 0 20 20"); icon.setAttribute("class", "nav-ic"); icon.innerHTML = part.icon; nav.prepend(icon); }
    nav.onclick = () => navigate(part.key);
    if(part.key==="routing"){
      nav.hidden=true;delete nav.dataset.panel; // existing activity tab is the only navigation entry
      document.querySelector("#activity-nav").dataset.panel="routing";
      document.querySelector("#activity-nav").onclick=()=>navigate("routing");
    }
    document.querySelector('template[data-slot="nav"]').before(nav);
    const p = { main, nav, part, disposers: [], broken: false }; pages.set(part.key,p);
    run(p, "mount", main);
    return p;
  }
  async function assets(m) {
    if (loaded.has(m.id)) return loaded.get(m.id);
    const prefix = "/plugins/" + m.id + "/";
    const promise = new Promise((resolve,reject) => {
      const css = el("link"); css.rel = "stylesheet"; css.href = prefix + m.css; document.head.append(css);
      const js = el("script"); js.src = prefix + m.script;
      js.onload = resolve; js.onerror = () => { js.remove(); css.remove(); reject(Error("插件资源加载失败：" + m.id)); };
      document.head.append(js);
    });
    loaded.set(m.id,promise);
    try { await promise; } catch(e) { loaded.delete(m.id); throw e; }
  }
  window.magterm = {
    ui,
    plugin(id, setup) { if(factories.has(id)) throw Error("插件重复注册：" + id); factories.set(id,setup); },
    async load(api,navigate) {
      const generation = ++epoch;
      const manifests = await api("/plugins");
      if (generation !== epoch) return;
      for (const m of manifests) {
        if (active.has(m.id)) continue;
        try {
          await assets(m); if (generation !== epoch) return;
          const setup = factories.get(m.id); if (!setup) throw Error("插件未注册：" + m.id);
          const owned = [];
          const ctx = { id:m.id, api, ui, onDispose(fn) { owned.push(fn); }, slots:{ add(slot,part) { if(slot !== "page") throw Error("未知插槽"); const p = add(m,part,navigate); p.disposers.push(...owned.splice(0)); return p; } } };
          setup(ctx); active.set(m.id,m);
        } catch(e) { console.error("[magterm] plugin setup",m.id,e); }
      }
    },
    navigate(key) {
      const old = pages.get(current); if (old && key !== current) run(old,"close");
      current = key; const page = pages.get(key); if(page) run(page,"open");
    },
    pages() { return [...pages.values()].map(p=>p.part); },
    reset() { epoch++; for(const p of pages.values()){ disposePage(p); p.main.remove(); p.nav.remove(); } pages.clear(); active.clear(); current=""; const n=document.querySelector("#activity-nav");n.dataset.panel="jobs";n.onclick=()=>{document.querySelector("#activity-tabs [data-panel=jobs]").click()}; }
  };
})();
