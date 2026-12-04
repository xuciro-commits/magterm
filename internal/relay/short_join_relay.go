package relay

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// ShortJoinAlphabet excludes visually ambiguous characters (0, O, 1, I, L).
const ShortJoinAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

type JoinSlotAnnouncement struct {
	SlotHash string `json:"slot_hash"`
	TTLS     int    `json:"ttl_s"`
}

type joinSlotLease struct {
	ingressID string
	expiresAt int64
}

// NormalizeShortJoinCode strips hyphens/spaces, uppercases, and validates an 8-char code.
func NormalizeShortJoinCode(raw string) (full string, slot string, ok bool) {
	var b [8]byte
	n := 0
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '-' || c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '_' {
			continue
		}
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if strings.IndexByte(ShortJoinAlphabet, c) < 0 {
			return "", "", false
		}
		if n >= 8 {
			return "", "", false
		}
		b[n] = c
		n++
	}
	if n != 8 {
		return "", "", false
	}
	full = string(b[:])
	return full, full[:4], true
}

// FormatShortJoinCode formats an 8-char normalized code as XXXX-YYYY.
func FormatShortJoinCode(full string) string {
	if len(full) != 8 {
		return full
	}
	return full[:4] + "-" + full[4:]
}

// JoinSlotHash hashes the 4-char routing slot so a stateless public relay can route
// /j claim requests to the owning controller ingress without storing plaintext codes or keys.
func JoinSlotHash(slot string) string {
	norm := strings.ToUpper(strings.TrimSpace(slot))
	if len(norm) > 4 {
		norm = norm[:4]
	}
	sum := sha256.Sum256([]byte("magterm-join-slot-v1:" + norm))
	return hex.EncodeToString(sum[:])
}

func clientRemoteIP(r *http.Request) string {
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		if ip := strings.TrimSpace(first); ip != "" {
			return ip
		}
	}
	if host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr)); err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func (h *Hub) registerJoinSlot(slotHash, ingressID string, ttl time.Duration) bool {
	if len(slotHash) != 64 || ingressID == "" {
		return false
	}
	now := time.Now().UnixMilli()
	exp := now + ttl.Milliseconds()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.joinSlots == nil {
		h.joinSlots = make(map[string]joinSlotLease)
	}
	for k, v := range h.joinSlots {
		if v.expiresAt <= now {
			delete(h.joinSlots, k)
		}
	}
	if existing, ok := h.joinSlots[slotHash]; ok && existing.ingressID != ingressID && existing.expiresAt > now {
		if len(h.mcpIngresses[existing.ingressID]) > 0 {
			return false
		}
	}
	if _, exists := h.joinSlots[slotHash]; !exists && len(h.joinSlots) >= 4096 {
		var oldestKey string
		var oldestExp int64
		for k, v := range h.joinSlots {
			if oldestKey == "" || v.expiresAt < oldestExp {
				oldestKey = k
				oldestExp = v.expiresAt
			}
		}
		if oldestKey != "" {
			delete(h.joinSlots, oldestKey)
		}
	}
	h.joinSlots[slotHash] = joinSlotLease{ingressID: ingressID, expiresAt: exp}
	return true
}

func (h *Hub) resolveJoinSlotIngress(slotHash string) string {
	now := time.Now().UnixMilli()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.joinSlots != nil && slotHash != "" {
		if lease, ok := h.joinSlots[slotHash]; ok {
			if lease.expiresAt > now && len(h.mcpIngresses[lease.ingressID]) > 0 {
				return lease.ingressID
			}
			if lease.expiresAt <= now {
				delete(h.joinSlots, slotHash)
			}
		}
	}
	if len(h.mcpIngresses) == 1 {
		for id, list := range h.mcpIngresses {
			if len(list) > 0 {
				return id
			}
		}
	}
	return ""
}

func ServeShortJoinLandingHTML(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, shortJoinLandingDocument)
}

type slotRegisteringWriter struct {
	http.ResponseWriter
	hub       *Hub
	ingressID string
	done      bool
}

func (w *slotRegisteringWriter) captureSlot() {
	if w.done {
		return
	}
	w.done = true
	if sh := strings.TrimSpace(w.Header().Get("X-Magterm-Join-Slot")); len(sh) == 64 {
		w.hub.registerJoinSlot(sh, w.ingressID, 5*time.Minute+5*time.Second)
	}
	w.Header().Del("X-Magterm-Join-Slot")
}

func (w *slotRegisteringWriter) WriteHeader(code int) {
	w.captureSlot()
	w.ResponseWriter.WriteHeader(code)
}

func (w *slotRegisteringWriter) Write(b []byte) (int, error) {
	w.captureSlot()
	return w.ResponseWriter.Write(b)
}

func (h *Hub) mountShortJoinRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /j", func(w http.ResponseWriter, r *http.Request) {
		ServeShortJoinLandingHTML(w)
	})
	mux.HandleFunc("GET /j/{$}", func(w http.ResponseWriter, r *http.Request) {
		ServeShortJoinLandingHTML(w)
	})
	mux.HandleFunc("POST /j/claim", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4096))
		if err != nil {
			writeShortJoinJSONError(w, http.StatusBadRequest, "请求格式无效")
			return
		}
		var req struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(raw, &req) != nil {
			writeShortJoinJSONError(w, http.StatusBadRequest, "请求格式无效")
			return
		}
		_, slot, ok := NormalizeShortJoinCode(req.Code)
		if !ok {
			writeShortJoinJSONError(w, http.StatusBadRequest, "请输入有效的 8 位接入验证码（不含 0/O/1/I/L）")
			return
		}
		ingressID := h.resolveJoinSlotIngress(JoinSlotHash(slot))
		if ingressID == "" {
			writeShortJoinJSONError(w, http.StatusNotFound, "验证码无效、已过期或主控端当前未在线")
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		sw := &slotRegisteringWriter{ResponseWriter: w, hub: h, ingressID: ingressID}
		h.forwardToIngress(sw, r, ingressID, "/j/claim", "")
	})
	mux.HandleFunc("GET /j/{code}", func(w http.ResponseWriter, r *http.Request) {
		rawCode := strings.TrimSpace(r.PathValue("code"))
		if rawCode == "" || rawCode == "claim" {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		full, slot, ok := NormalizeShortJoinCode(rawCode)
		if !ok {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "echo 'Magterm: 接入验证码格式无效（需 8 位有效字符）' >&2; exit 1\n")
			return
		}
		ingressID := h.resolveJoinSlotIngress(JoinSlotHash(slot))
		if ingressID == "" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusGone)
			_, _ = io.WriteString(w, "echo 'Magterm: 验证码无效、已过期或已被使用' >&2; exit 1\n")
			return
		}
		h.forwardToIngress(w, r, ingressID, "/j/"+full, "")
	})
}

func writeShortJoinJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": msg})
}

const shortJoinLandingDocument = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="color-scheme" content="light dark">
<title>Magterm · 凭验证码获取连接命令</title>
<style>
:root{--bg:#f6f5f2;--card:#ffffff;--ink:#16171a;--muted:#666a73;--line:#e2e0da;--accent:#18181b;--accent-fg:#ffffff;--code-bg:#f1f0ec;--ok:#15803d;--err:#dc2626}
@media(prefers-color-scheme:dark){:root{--bg:#111214;--card:#1a1c20;--ink:#f1f3f5;--muted:#9aa0a6;--line:#2c2f36;--accent:#f4f4f5;--accent-fg:#111214;--code-bg:#121316;--ok:#4ade80;--err:#f87171}}
*{box-sizing:border-box}
body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;padding:20px;background:var(--bg);color:var(--ink);font:15px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,"PingFang SC","Microsoft YaHei",sans-serif}
.card{width:100%;max-width:560px;background:var(--card);border:1px solid var(--line);border-radius:18px;padding:28px;box-shadow:0 12px 36px rgba(0,0,0,.06)}
.brand{font-size:13px;font-weight:600;color:var(--muted);letter-spacing:.03em;margin-bottom:6px}
h1{font-size:21px;margin:0 0 6px}
.sub{color:var(--muted);font-size:13.5px;margin:0 0 20px}
.pin-row{display:flex;gap:10px}
#code-input{flex:1;font:700 22px/1.2 ui-monospace,SFMono-Regular,Consolas,monospace;letter-spacing:.12em;text-transform:uppercase;text-align:center;padding:13px 14px;border:1.5px solid var(--line);border-radius:12px;background:var(--code-bg);color:var(--ink);outline:none}
#code-input:focus{border-color:var(--ink)}
button{cursor:pointer;font:600 14px/1 inherit;border-radius:12px;border:1px solid var(--line);padding:12px 18px;background:var(--card);color:var(--ink);transition:opacity .15s}
button.primary{background:var(--accent);color:var(--accent-fg);border-color:var(--accent)}
button:disabled{opacity:.5;cursor:not-allowed}
#err-msg{color:var(--err);font-size:13.5px;margin:10px 0 0;min-height:20px}
.tabs{display:flex;flex-wrap:wrap;gap:6px;margin:14px 0 10px}
.tab{padding:7px 11px;font-size:12.5px;border-radius:9px;background:var(--code-bg);border-color:transparent}
.tab.active{background:var(--accent);color:var(--accent-fg)}
pre{margin:0;padding:14px 16px;border-radius:12px;background:var(--code-bg);border:1px solid var(--line);font:600 14px/1.55 ui-monospace,SFMono-Regular,Consolas,monospace;overflow-x:auto;white-space:pre-wrap;word-break:break-all;max-height:210px}
.act-row{display:flex;align-items:center;justify-content:space-between;gap:10px;margin-top:12px;flex-wrap:wrap}
.ok-note{font-size:13px;color:var(--ok);font-weight:600}
details.offline-fold{margin-top:16px;padding-top:12px;border-top:1px dashed var(--line)}
details.offline-fold summary{cursor:pointer;font-size:12.5px;color:var(--muted);user-select:none}
[hidden]{display:none!important}
</style>
</head>
<body>
<main class="card">
  <div class="brand">MAGTERM · 零信任短码取令</div>
  <h1 id="page-title">输入一次性验证码提取一行连接命令</h1>
  <p class="sub" id="page-sub">在主控端的「添加电脑 → 无账号验证码连入」查看 8 位验证码（5 分钟内一次有效，无需输入横杠）。仅在浏览器确认此网址证书可信时取令；固定公钥中继请优先从可信主控复制直连命令。</p>

  <form id="claim-form">
    <div class="pin-row">
      <input id="code-input" type="text" maxlength="11" autocomplete="off" autocapitalize="characters" spellcheck="false" placeholder="XXXX-YYYY" required autofocus>
      <button type="submit" class="primary" id="claim-btn">提取短命令</button>
    </div>
    <p id="err-msg" role="alert"></p>
  </form>

  <section id="result-box" hidden>
    <div class="ok-note" id="device-note">✓ 已生成一次性短命令（仅约 40 字符，执行 1 次后自动作废）</div>
    <div class="tabs" id="rt-tabs"></div>
    <pre id="cmd-pre"></pre>
    <div class="act-row">
      <button type="button" class="primary" id="copy-btn">一键复制短命令</button>
      <span class="sub" style="margin:0" id="paste-hint">打开 PowerShell 粘贴并按回车即可连上</span>
    </div>
    <details class="offline-fold" id="offline-fold" hidden>
      <summary>目标机器无法直接访问此网址？展开离线备用脚本</summary>
      <div class="tabs" id="offline-tabs"></div>
      <pre id="offline-pre" style="font-weight:400;font-size:12px"></pre>
      <div class="act-row">
        <button type="button" id="copy-offline-btn">复制离线脚本</button>
      </div>
    </details>
  </section>
</main>
<script>
(() => {
  const form = document.getElementById("claim-form");
  const inp = document.getElementById("code-input");
  const btn = document.getElementById("claim-btn");
  const errEl = document.getElementById("err-msg");
  const resBox = document.getElementById("result-box");
  const tabsEl = document.getElementById("rt-tabs");
  const preEl = document.getElementById("cmd-pre");
  const copyBtn = document.getElementById("copy-btn");
  const noteEl = document.getElementById("device-note");
  const hintEl = document.getElementById("paste-hint");
  const offFold = document.getElementById("offline-fold");
  const offTabsEl = document.getElementById("offline-tabs");
  const offPreEl = document.getElementById("offline-pre");
  const copyOffBtn = document.getElementById("copy-offline-btn");

  const ua = navigator.userAgent || "";
  const isWin = /Windows/i.test(ua);

  inp.addEventListener("input", () => {
    const clean = inp.value.toUpperCase().replace(/[^2-9A-HJ-KM-NP-Z]/g, "").slice(0, 8);
    inp.value = clean.length > 4 ? clean.slice(0, 4) + "-" + clean.slice(4) : clean;
    errEl.textContent = "";
  });

  const resolveClaimURL = () => {
    const u = new URL(location.href);
    if (u.searchParams.has("j")) return u.pathname + "?j=claim";
    return u.pathname.replace(/\/+$/, "") + "/claim";
  };

  const buildExecURL = tok => {
    const u = new URL(location.href);
    if (u.searchParams.has("j")) return u.origin + u.pathname + "?j=" + tok;
    return u.origin + u.pathname.replace(/\/+$/, "") + "/" + tok;
  };

  let primaryMap = {}, offlineMap = {};
  const primaryDefs = [
    ["irm_one", "Windows PowerShell（推荐）", "打开 Windows PowerShell，右键粘贴并按回车即可连上"],
    ["curl_one", "macOS / Linux / Termux", "打开终端 (Terminal)，粘贴并按回车即可连上"]
  ];
  const offlineDefs = [
    ["ps1_install_cmd", "Windows 离线安装"],
    ["install_cmd", "macOS / Linux 离线安装"],
    ["python_cmd", "纯 Python 免装"],
    ["node_cmd", "纯 Node 免装"]
  ];

  function selectPrimary(k) {
    for (const b of tabsEl.querySelectorAll("button")) b.classList.toggle("active", b.dataset.k === k);
    preEl.textContent = primaryMap[k] || "";
    const found = primaryDefs.find(d => d[0] === k);
    if (found) hintEl.textContent = found[2];
    copyBtn.textContent = "一键复制短命令";
  }

  function selectOffline(k) {
    for (const b of offTabsEl.querySelectorAll("button")) b.classList.toggle("active", b.dataset.k === k);
    offPreEl.textContent = offlineMap[k] || "";
    copyOffBtn.textContent = "复制离线脚本";
  }

  form.addEventListener("submit", async e => {
    e.preventDefault();
    const raw = inp.value.replace(/[^0-9A-Za-z]/g, "").toUpperCase();
    if (raw.length !== 8) { errEl.textContent = "请输入完整的 8 位验证码"; return; }
    btn.disabled = true; btn.textContent = "验证中…"; errEl.textContent = "";
    try {
      const r = await fetch(resolveClaimURL(), {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ code: raw })
      });
      const data = await r.json().catch(() => ({}));
      if (!r.ok || !data.commands) {
        throw new Error(data.error || ("验证失败 (HTTP " + r.status + ")"));
      }
      offlineMap = data.commands || {};
      if (data.exec_token) {
        const execURL = buildExecURL(data.exec_token);
        primaryMap = {
          irm_one: "irm " + execURL + " | iex",
          curl_one: "(set -eu; f=$(mktemp); trap 'rm -f \"$f\"' EXIT; curl -fsS -o \"$f\" '" + execURL + "' && sh \"$f\")"
        };
      } else {
        primaryMap = {
          irm_one: offlineMap.ps1_install_cmd || offlineMap.ps1_cmd || "",
          curl_one: offlineMap.install_cmd || offlineMap.sh_cmd || ""
        };
      }
      form.hidden = true;
      resBox.hidden = false;
      if (data.label) noteEl.textContent = "✓ 已解锁「" + data.label + "」一次性短命令（执行 1 次后自动作废）";
      tabsEl.replaceChildren();
      for (const [k, label] of primaryDefs) {
        if (!primaryMap[k]) continue;
        const b = document.createElement("button");
        b.type = "button"; b.className = "tab"; b.dataset.k = k; b.textContent = label;
        b.onclick = () => selectPrimary(k);
        tabsEl.append(b);
      }
      selectPrimary(isWin ? "irm_one" : "curl_one");

      const availOff = offlineDefs.filter(([k]) => Boolean(offlineMap[k]) && !(data.role === "gateway" && ["python_cmd", "node_cmd"].includes(k)));
      if (availOff.length) {
        offFold.hidden = false;
        offTabsEl.replaceChildren();
        for (const [k, label] of availOff) {
          const b = document.createElement("button");
          b.type = "button"; b.className = "tab"; b.dataset.k = k; b.textContent = label;
          b.onclick = () => selectOffline(k);
          offTabsEl.append(b);
        }
        selectOffline(isWin ? (offlineMap.ps1_install_cmd ? "ps1_install_cmd" : availOff[0][0]) : (offlineMap.install_cmd ? "install_cmd" : availOff[0][0]));
      }
    } catch (err) {
      errEl.textContent = err.message || String(err);
    } finally {
      btn.disabled = false; btn.textContent = "提取短命令";
    }
  });

  async function copyText(text, btnEl, okText) {
    if (!text) return;
    try {
      await navigator.clipboard.writeText(text);
    } catch {
      const ta = document.createElement("textarea");
      ta.value = text; document.body.append(ta); ta.select();
      document.execCommand("copy"); ta.remove();
    }
    btnEl.textContent = okText;
  }
  copyBtn.addEventListener("click", () => copyText(preEl.textContent || "", copyBtn, "✓ 已复制！去终端粘贴回车"));
  copyOffBtn.addEventListener("click", () => copyText(offPreEl.textContent || "", copyOffBtn, "✓ 已复制离线脚本"));
})();
</script>
</body>
</html>
`
