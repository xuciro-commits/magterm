package gateway

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"quickrun/internal/engine"
)

type geminiConfigStatus struct {
	State   string `json:"state"`
	Count   int    `json:"count"`
	Message string `json:"message"`
}

// The app owns this Core Data store. Read a narrow command match only, never
// fabricate its internal tool metadata, sandbox consent or migration state.
func inspectGeminiConfig(ctx context.Context, dbPath string, commands []string) geminiConfigStatus {
	unknown := geminiConfigStatus{State: "unknown", Message: "无法读取 Gemini 本地配置；请在 Gemini 内查看。"}
	if _, err := os.Stat(dbPath); err != nil {
		return unknown
	}
	u := &url.URL{Scheme: "file", Path: dbPath, RawQuery: "mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(300)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return unknown
	}
	defer db.Close()
	var count int
	if len(commands) != 2 {
		return unknown
	}
	err = db.QueryRowContext(ctx, "SELECT count(*) FROM ZPERSISTENTCUSTOMLOCALMCPSERVER WHERE ZCOMMAND IN (?, ?)", commands[0], commands[1]).Scan(&count)
	if err != nil {
		return unknown
	}
	if count == 0 {
		return geminiConfigStatus{State: "not_found", Message: "当前数据库未发现匹配的命令；若刚添加，请先刷新 Gemini 列表，避免重复添加。"}
	}
	return geminiConfigStatus{State: "saved", Count: count, Message: "已找到匹配的本地配置。保存不等于当前在线或已获授权。"}
}

func openGeminiDesktopApp(ctx context.Context) error {
	if runtime.GOOS != "darwin" {
		return errors.New("仅 macOS 支持直接唤起 Gemini 桌面端")
	}
	const app = "/Applications/Gemini.app"
	if _, e := os.Stat(app); e != nil {
		return errors.New("未找到 /Applications/Gemini.app，请手动打开 Gemini 并粘贴指令")
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if e := exec.CommandContext(cctx, "/usr/bin/open", "-a", app).Run(); e != nil {
		return errors.New("无法打开 Gemini，请手动切换至 Gemini 窗口粘贴")
	}
	return nil
}

func (s Server) geminiClient(w http.ResponseWriter, r *http.Request, p engine.Principal) (LocalView, bool) {
	if !p.Admin {
		fail(w, engine.ErrDenied)
		return LocalView{}, false
	}
	vs, e := s.Store.LocalClients(p)
	if e != nil {
		fail(w, e)
		return LocalView{}, false
	}
	for _, v := range vs {
		if v.Name == r.PathValue("name") {
			if v.Revoked || v.Provider != "gemini" {
				fail(w, engine.ErrDenied)
				return LocalView{}, false
			}
			return s.localView(r, v), true
		}
	}
	fail(w, engine.ErrNotFound)
	return LocalView{}, false
}

func (s Server) registerGeminiSetup(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/integrations/local/{name}/gemini-config", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		v, ok := s.geminiClient(w, r, p)
		if !ok {
			return
		}
		home, e := os.UserHomeDir()
		if e != nil || runtime.GOOS != "darwin" {
			write(w, 200, geminiConfigStatus{State: "unknown", Message: "仅 macOS 上支持本地配置检查。"})
			return
		}
		short := v.Command
		if s.Store.Dir == engine.DefaultDir() && s.BaseURL == "http://127.0.0.1:18780" {
			short = quoteArg(v.Executable) + " mcp --client " + quoteArg(v.Name)
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		write(w, 200, inspectGeminiConfig(ctx, filepath.Join(home, "Library", "Application Support", "com.google.GeminiMacOS", "Data", "custom-local-mcp-servers.store"), []string{v.Command, short}))
	}))
	mux.HandleFunc("POST /api/v1/integrations/local/{name}/open-gemini", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if _, ok := s.geminiClient(w, r, p); !ok {
			return
		}
		if err := openGeminiDesktopApp(r.Context()); err != nil {
			fail(w, err)
			return
		}
		write(w, 200, map[string]bool{"opened": true})
	}))
	mux.HandleFunc("POST /api/v1/ai/open-gemini", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if err := openGeminiDesktopApp(r.Context()); err != nil {
			fail(w, err)
			return
		}
		write(w, 200, map[string]bool{"opened": true})
	}))
}
