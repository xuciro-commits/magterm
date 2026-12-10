package endpoint

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"magterm/internal/authinit"
	"magterm/internal/ptycore"
	"magterm/internal/relay"
	"magterm/internal/version"
)

const BundlePrefix = "mtjoin1_"

type JoinBundle struct {
	Name       string `json:"n"`
	NodeID     string `json:"id"`
	Role       string `json:"r,omitempty"`
	Ticket     string `json:"t"`
	EPPub      string `json:"ep,omitempty"`
	ProofSig   string `json:"ps,omitempty"`
	Token      string `json:"k,omitempty"`
	CtrlPEM    string `json:"cp"`
	CtrlFP     string `json:"cf"`
	CertPEM    string `json:"ec"`
	KeyPEM     string `json:"ek"`
	NearbyPass bool   `json:"nearby_pass,omitempty"`
}

func EncodeBundle(b JoinBundle) string {
	raw, _ := json.Marshal(b)
	return BundlePrefix + base64.RawURLEncoding.EncodeToString(raw)
}

func DecodeBundle(raw string) (JoinBundle, relay.Identity, relay.JoinTicket, error) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, BundlePrefix) {
		return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("无效接入凭证（须以 mtjoin1_ 开头）")
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, BundlePrefix))
	if err != nil {
		return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("接入凭证编码损坏")
	}
	var jb JoinBundle
	if err := json.Unmarshal(b, &jb); err != nil {
		return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("接入凭证格式无效")
	}
	if strings.TrimSpace(jb.Role) == "gateway" {
		return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("纯执行终端程序 (magterm-agent) 拒绝加载网关角色凭证")
	}
	ticket, err := relay.ParseAndVerifyJoinTicket(jb.Ticket, false)
	if err != nil {
		return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("接入票据校验失败")
	}
	if jb.EPPub != "" {
		epBytes, e1 := hex.DecodeString(jb.EPPub)
		sigBytes, e2 := hex.DecodeString(jb.ProofSig)
		wantID, e3 := relay.NodeIDFromPublicKey(epBytes)
		msg := []byte("mpagent-v1|" + ticket.CtrlPub + "|" + jb.NodeID + "|" + ticket.Sig)
		if e1 != nil || e2 != nil || e3 != nil || jb.NodeID != wantID || len(sigBytes) != ed25519.SignatureSize || !ed25519.Verify(ed25519.PublicKey(epBytes), msg, sigBytes) {
			return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("端点身份签名校验失败")
		}
	} else {
		tokBytes, err := hex.DecodeString(jb.Token)
		if err != nil || len(tokBytes) != 32 {
			return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("端点令牌无效")
		}
		sum := sha256.Sum256(tokBytes)
		wantPub := "sh_" + hex.EncodeToString(sum[:])
		if ticket.EndpointPub != wantPub || jb.NodeID != "nd_"+wantPub[3:19] {
			return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("接入签名校验失败")
		}
	}
	epTLS, err := relay.IdentityFromPEM([]byte(jb.CertPEM), []byte(jb.KeyPEM))
	if err != nil || !strings.HasPrefix(jb.CtrlFP, "fp_") {
		return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("端点证书无效")
	}
	return jb, epTLS, ticket, nil
}

func StatePath(dir string) string { return filepath.Join(dir, "joined_relay.json") }

func SaveBundle(dir, rawBundle string) (JoinBundle, error) {
	jb, _, _, err := DecodeBundle(rawBundle)
	if err != nil {
		return JoinBundle{}, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return JoinBundle{}, err
	}
	data, _ := json.Marshal(jb)
	return jb, os.WriteFile(StatePath(dir), append(data, '\n'), 0600)
}

func RemoveBundle(dir string) error {
	err := os.Remove(StatePath(dir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

type singleConnListener struct {
	conn      net.Conn
	once      sync.Once
	closeOnce sync.Once
	done      chan struct{}
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	var c net.Conn
	l.once.Do(func() { c = l.conn })
	if c != nil {
		return &notifyCloseConn{Conn: c, closeFn: l.Close}, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *singleConnListener) Close() error {
	l.closeOnce.Do(func() { _ = l.conn.Close(); close(l.done) })
	return nil
}

func (l *singleConnListener) Addr() net.Addr { return l.conn.LocalAddr() }

type notifyCloseConn struct {
	net.Conn
	closeFn func() error
}

func (c *notifyCloseConn) Close() error { return c.closeFn() }

type ToolReply struct {
	Structured  map[string]any `json:"structured,omitempty"`
	Text        string         `json:"text"`
	Effect      string         `json:"effect,omitempty"`
	IsError     bool           `json:"is_error,omitempty"`
	ProcessExit *int           `json:"process_exit,omitempty"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeEndpointErr(w http.ResponseWriter, err error, effect string) {
	code := http.StatusBadRequest
	switch {
	case errors.Is(err, ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, ErrCapacity):
		code = http.StatusTooManyRequests
	}
	resp := map[string]string{"error": err.Error()}
	if effect != "" {
		resp["effect"] = effect
	}
	writeJSON(w, code, resp)
}

type httpStartSpec struct {
	Workspace      string            `json:"workspace,omitempty"`
	RequestID      string            `json:"request_id,omitempty"`
	Mode           string            `json:"mode,omitempty"`
	Persistent     bool              `json:"persistent,omitempty"`
	Cwd            string            `json:"cwd,omitempty"`
	Command        string            `json:"command,omitempty"`
	InitialCommand string            `json:"initial_command,omitempty"`
	Argv           []string          `json:"argv,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Stdin          string            `json:"stdin,omitempty"`
	StdinBase64    string            `json:"stdin_base64,omitempty"`
	StdinEOF       bool              `json:"stdin_eof,omitempty"`
	TimeoutS       int               `json:"timeout_s,omitempty"`
	Cols           uint16            `json:"cols,omitempty"`
	Rows           uint16            `json:"rows,omitempty"`
	Label          string            `json:"label,omitempty"`
}

func NewHandler(runner *Runner, onSelfUninstall func(allowExit bool) string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		authinit.Wake(runner.Dir)
		writeJSON(w, 200, map[string]any{"status": "ok", "role": "endpoint", "version": version.AgentVersion, "visible_terminal_v1": ptycore.VisibleAvailable(), "visible_interaction_v1": ptycore.VisibleAvailable(), "visible_interaction_round_v1": ptycore.VisibleAvailable()})
	})
	mux.HandleFunc("POST /api/v1/nodes/permissions", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Magterm-Execution-Actor") != "" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) == "" {
			writeJSON(w, 403, map[string]string{"error": "仅已认证主控可申请权限"})
			return
		}
		var req struct {
			Item string `json:"item"`
		}
		if e := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); e != nil || req.Item == "all" || req.Item == "" {
			writeJSON(w, 400, map[string]string{"error": "仅支持单项授权申请"})
			return
		}
		id, e := authinit.Queue(runner.Dir, req.Item)
		if e != nil {
			writeEndpointErr(w, e, "none")
			return
		}
		writeJSON(w, 200, map[string]any{"request_id": id, "authorization": authinit.Snapshot(runner.Dir)})
	})
	mux.HandleFunc("POST /api/v1/human-gate", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Magterm-Execution-Actor") != "" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) == "" {
			writeJSON(w, 403, map[string]string{"error": "仅已认证主控可执行紧急停止"})
			return
		}
		var req struct {
			Op string `json:"op"`
		}
		if e := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); e != nil {
			writeJSON(w, 400, map[string]string{"error": "无效的控制请求"})
			return
		}
		op := strings.ToLower(strings.TrimSpace(req.Op))
		if op != "stop" {
			writeJSON(w, 200, map[string]any{"stopped": false, "op": op})
			return
		}
		jc, sc := runner.CancelAllWithReceipt()
		writeJSON(w, 200, map[string]any{
			"stopped":         true,
			"native_receipt":  true,
			"cancelled_jobs":  jc,
			"closed_sessions": sc,
		})
	})
	mux.HandleFunc("GET /api/v1/runtime", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, runner.RuntimeInfo())
	})
	mux.HandleFunc("GET /api/v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, []map[string]string{{"name": "remote", "root": runner.Home}})
	})
	mux.HandleFunc("GET /api/v1/nodes/telemetry", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]TelemetrySnapshot{"local": SampleLocalTelemetry(r.Context())})
	})
	mux.HandleFunc("GET /api/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		list := runner.List("owner", true)
		out := make([]JobView, 0, len(list))
		for _, j := range list {
			out = append(out, j.View())
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("POST /api/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		handleRESTStartTask(w, r, runner, true)
	})
	mux.HandleFunc("GET /api/v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		list := runner.List("owner", false)
		out := make([]JobView, 0, len(list))
		for _, j := range list {
			out = append(out, j.View())
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("POST /api/v1/jobs", func(w http.ResponseWriter, r *http.Request) {
		handleRESTStartTask(w, r, runner, false)
	})
	mux.HandleFunc("GET /api/v1/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		j, err := runner.Get("owner", r.PathValue("id"))
		if err != nil {
			writeEndpointErr(w, err, "none")
			return
		}
		writeJSON(w, 200, j.View())
	})
	mux.HandleFunc("POST /api/v1/jobs/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := runner.Cancel("owner", id); err != nil {
			writeEndpointErr(w, err, "none")
			return
		}
		j, err := runner.Get("owner", id)
		if err != nil {
			writeEndpointErr(w, err, "none")
			return
		}
		writeJSON(w, 200, j.View())
	})
	mux.HandleFunc("GET /api/v1/jobs/{id}/logs", func(w http.ResponseWriter, r *http.Request) {
		rawOffset := r.URL.Query().Get("offset")
		if rawOffset == "" {
			rawOffset = r.URL.Query().Get("cursor")
		}
		cursor := int64(-1)
		if rawOffset != "" {
			parsed, err := strconv.ParseInt(rawOffset, 10, 64)
			if err != nil {
				writeEndpointErr(w, err, "none")
				return
			}
			cursor = parsed
		}
		waitMs, _ := strconv.Atoi(r.URL.Query().Get("wait_ms"))
		encoding := r.URL.Query().Get("encoding")
		j, data, cur, next, more, err := runner.WaitOutput(r.Context(), "owner", r.PathValue("id"), cursor, waitMs, 65536)
		if err != nil {
			writeEndpointErr(w, err, "none")
			return
		}
		writeJSON(w, 200, BuildStreamChunkView(j, data, cur, next, more, encoding))
	})
	mux.HandleFunc("POST /api/v1/jobs/{id}/io", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
		if err != nil {
			writeEndpointErr(w, err, "none")
			return
		}
		var req struct {
			Stdin       string `json:"stdin,omitempty"`
			StdinBase64 string `json:"stdin_base64,omitempty"`
			EOF         bool   `json:"eof,omitempty"`
			Signal      string `json:"signal,omitempty"`
			Cols        uint16 `json:"cols,omitempty"`
			Rows        uint16 `json:"rows,omitempty"`
			Cursor      *int64 `json:"cursor,omitempty"`
			Encoding    string `json:"encoding,omitempty"`
			WaitMs      int    `json:"wait_ms,omitempty"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			writeEndpointErr(w, err, "none")
			return
		}
		id := r.PathValue("id")
		if req.Cols > 0 && req.Rows > 0 {
			if _, err := runner.Resize("owner", id, req.Cols, req.Rows); err != nil {
				writeEndpointErr(w, err, "none")
				return
			}
		}
		if req.Stdin != "" || req.StdinBase64 != "" || req.EOF {
			var inBytes []byte
			if req.StdinBase64 != "" {
				var dErr error
				inBytes, dErr = base64.StdEncoding.DecodeString(req.StdinBase64)
				if dErr != nil {
					writeEndpointErr(w, errors.New("stdin_base64 无效"), "none")
					return
				}
			} else if req.Stdin != "" {
				inBytes = []byte(req.Stdin)
			}
			if err := runner.WriteInput("owner", id, inBytes, req.EOF); err != nil {
				writeEndpointErr(w, err, "none")
				return
			}
		}
		if req.Signal != "" {
			if err := runner.Signal("owner", id, req.Signal); err != nil {
				writeEndpointErr(w, err, "none")
				return
			}
		}
		cursor := int64(-1)
		if req.Cursor != nil {
			cursor = *req.Cursor
		}
		j, data, cur, next, more, err := runner.WaitOutput(r.Context(), "owner", id, cursor, req.WaitMs, 65536)
		if err != nil {
			writeEndpointErr(w, err, "none")
			return
		}
		writeJSON(w, 200, BuildStreamChunkView(j, data, cur, next, more, req.Encoding))
	})
	mux.HandleFunc("POST /api/v1/agent/self-uninstall", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			NoExit bool `json:"no_exit,omitempty"`
		}
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 512))
		_ = json.Unmarshal(raw, &req)
		mode := "unbind_only"
		if onSelfUninstall != nil {
			mode = onSelfUninstall(!req.NoExit)
		}
		writeJSON(w, 200, map[string]any{"uninstalling": mode == "full_uninstall", "mode": mode})
	})
	mux.HandleFunc("POST /api/v1/tools/{name}", func(w http.ResponseWriter, r *http.Request) {
		dispatchExecTool(w, r, runner, "owner", true, r.PathValue("name"))
	})
	mux.HandleFunc("POST /api/v1/delegated-tools/{name}", func(w http.ResponseWriter, r *http.Request) {
		actor := strings.TrimSpace(r.Header.Get("X-Magterm-Execution-Actor"))
		allowPTY := strings.TrimSpace(r.Header.Get("X-Magterm-Execution-PTY")) == "1"
		if !strings.HasPrefix(actor, "delegate-") || len(actor) != len("delegate-")+64 {
			writeJSON(w, 403, map[string]string{"error": "invalid execution delegation", "effect": "none"})
			return
		}
		dispatchExecTool(w, r, runner, actor, allowPTY, r.PathValue("name"))
	})
	return mux
}

func handleRESTStartTask(w http.ResponseWriter, r *http.Request, runner *Runner, isSession bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		writeEndpointErr(w, err, "none")
		return
	}
	var sp httpStartSpec
	if err := json.Unmarshal(raw, &sp); err != nil {
		writeEndpointErr(w, err, "none")
		return
	}
	var stdinBytes []byte
	if sp.StdinBase64 != "" {
		var dErr error
		stdinBytes, dErr = base64.StdEncoding.DecodeString(sp.StdinBase64)
		if dErr != nil {
			writeEndpointErr(w, errors.New("stdin_base64 无效"), "none")
			return
		}
	} else if sp.Stdin != "" {
		stdinBytes = []byte(sp.Stdin)
	}
	usePTY := strings.EqualFold(sp.Mode, "pty") || (isSession && sp.Mode == "")
	mode := sp.Mode
	if mode == "" {
		if usePTY {
			mode = "pty"
		} else {
			mode = "exec"
		}
	}
	j, replayed, err := runner.StartWithIdempotency(JobSpec{
		Workspace:      sp.Workspace,
		Actor:          "owner",
		RequestID:      sp.RequestID,
		Mode:           mode,
		Persistent:     isSession || sp.Persistent,
		PTY:            usePTY,
		KeepStdin:      !sp.StdinEOF && !isSession,
		Cwd:            sp.Cwd,
		Command:        sp.Command,
		InitialCommand: sp.InitialCommand,
		Argv:           sp.Argv,
		Env:            sp.Env,
		Stdin:          stdinBytes,
		Cols:           sp.Cols,
		Rows:           sp.Rows,
		TimeoutS:       sp.TimeoutS,
		Label:          sp.Label,
	})
	if err != nil {
		writeEndpointErr(w, err, "none")
		return
	}
	if !isSession {
		writeJSON(w, 200, j.View())
		return
	}
	if !replayed && sp.InitialCommand != "" {
		_ = runner.WriteInput("owner", j.ID, []byte(sp.InitialCommand+"\n"), false)
		_, data, cur, next, more, _ := runner.WaitOutput(r.Context(), "owner", j.ID, 0, 600, 65536)
		writeJSON(w, 200, BuildStreamChunkView(j, data, cur, next, more, "utf8"))
		return
	}
	_, data, cur, next, more, _ := runner.WaitOutput(r.Context(), "owner", j.ID, 0, 0, 65536)
	writeJSON(w, 200, BuildStreamChunkView(j, data, cur, next, more, "utf8"))
}

func dispatchExecTool(w http.ResponseWriter, r *http.Request, runner *Runner, actor string, allowPTY bool, tool string) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		writeEndpointErr(w, err, "none")
		return
	}
	switch tool {
	case "exec":
		var in struct {
			Workspace   string            `json:"workspace"`
			RequestID   string            `json:"request_id"`
			Command     string            `json:"command"`
			Argv        []string          `json:"argv"`
			Cwd         string            `json:"cwd"`
			Env         map[string]string `json:"env"`
			Stdin       string            `json:"stdin"`
			StdinBase64 string            `json:"stdin_base64"`
			KeepStdin   bool              `json:"keep_stdin"`
			PTY         bool              `json:"pty"`
			Background  bool              `json:"background"`
			NoTimeout   bool              `json:"no_timeout"`
			TimeoutS    *int              `json:"timeout_s"`
			WaitMs      *int              `json:"wait_ms"`
			YieldMs     *int              `json:"yield_ms"`
			Encoding    string            `json:"encoding"`
			Cols        uint16            `json:"cols"`
			Rows        uint16            `json:"rows"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			writeEndpointErr(w, err, "none")
			return
		}
		if in.PTY && !allowPTY {
			writeJSON(w, 403, map[string]string{"error": "PTY denied", "effect": "none"})
			return
		}
		if in.Workspace != "" && in.Workspace != "remote" {
			writeJSON(w, 400, map[string]string{"error": "workspace not found", "effect": "none"})
			return
		}
		stdinBytes := []byte(in.Stdin)
		if in.StdinBase64 != "" {
			var dErr error
			stdinBytes, dErr = base64.StdEncoding.DecodeString(in.StdinBase64)
			if dErr != nil {
				writeJSON(w, 400, map[string]string{"error": "invalid stdin_base64", "effect": "none"})
				return
			}
		}
		timeoutS, err := ptycore.ResolveExecTimeout(in.TimeoutS, in.NoTimeout, in.Background, in.KeepStdin)
		if err != nil {
			writeEndpointErr(w, err, "none")
			return
		}
		j, err := runner.Start(JobSpec{
			Workspace: in.Workspace,
			Actor:     actor,
			RequestID: in.RequestID,
			PTY:       in.PTY,
			KeepStdin: in.KeepStdin,
			Cwd:       in.Cwd,
			Command:   in.Command,
			Argv:      in.Argv,
			Env:       in.Env,
			Stdin:     stdinBytes,
			Cols:      in.Cols,
			Rows:      in.Rows,
			TimeoutS:  timeoutS,
		})
		if err != nil {
			writeEndpointErr(w, err, "none")
			return
		}
		waitMs := DefaultYieldMs
		if in.YieldMs != nil {
			waitMs = *in.YieldMs
		} else if in.WaitMs != nil {
			waitMs = *in.WaitMs
		}
		if !in.Background && waitMs > 0 && j.Active() {
			runner.WaitCompletion(r.Context(), j, waitMs)
		}
		_, data, _, next, more, _ := runner.WaitOutput(r.Context(), actor, j.ID, 0, 0, 256<<10)
		v := j.View()
		hdr := fmt.Sprintf("state=%s job=%s next_cursor=%d more=%t", v.State, j.ID, next, more)
		if v.State != "running" && v.ExitCode != nil {
			hdr = fmt.Sprintf("exit=%d state=%s job=%s next_cursor=%d more=%t", *v.ExitCode, v.State, j.ID, next, more)
		}
		txt := hdr
		isTyped := false
		switch strings.ToLower(strings.TrimSpace(in.Encoding)) {
		case "image", "audio", "resource", "resource_link", "json", "base64":
			isTyped = true
		}
		if len(data) > 0 && (!isTyped || (v.State != "running" && v.State != "succeeded")) {
			txt += "\n" + string(data)
		}
		writeJSON(w, 200, ToolReply{Text: txt, IsError: v.State != "running" && v.State != "succeeded", Effect: v.Effect, ProcessExit: v.ExitCode})

	case "session":
		var in struct {
			Workspace              string                     `json:"workspace"`
			RequestID              string                     `json:"request_id"`
			Action                 string                     `json:"action"`
			ID                     string                     `json:"id"`
			Command                string                     `json:"command"`
			PTY                    *bool                      `json:"pty"`
			Cwd                    string                     `json:"cwd"`
			Env                    map[string]string          `json:"env"`
			Cols                   uint16                     `json:"cols"`
			Rows                   uint16                     `json:"rows"`
			InteractionPolicy      *ptycore.InteractionPolicy `json:"interaction_policy"`
			InteractionTransportMs int                        `json:"interaction_transport_ms"`
			WaitMs                 *int                       `json:"wait_ms"`
			YieldMs                *int                       `json:"yield_ms"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			writeEndpointErr(w, err, "none")
			return
		}
		act := strings.ToLower(strings.TrimSpace(in.Action))
		if act == "" {
			act = "open"
		}
		switch act {
		case "open", "visible":
			usePTY := in.PTY == nil || *in.PTY
			if usePTY && !allowPTY {
				writeJSON(w, 403, map[string]string{"error": "PTY denied", "effect": "none"})
				return
			}
			if act == "visible" && !ptycore.VisibleAvailable() {
				writeEndpointErr(w, errors.New("本机没有已登录的可用桌面"), "none")
				return
			}
			j, replayed, err := runner.StartWithIdempotency(JobSpec{
				Workspace:      in.Workspace,
				Actor:          actor,
				RequestID:      in.RequestID,
				Persistent:     true,
				Visible:        act == "visible",
				PTY:            usePTY,
				Cwd:            in.Cwd,
				InitialCommand: in.Command,
				Env:            in.Env,
				Cols:           in.Cols,
				Rows:           in.Rows,
			})
			if err != nil {
				writeEndpointErr(w, err, "none")
				return
			}
			if act == "visible" {
				if in.Command != "" && !replayed {
					if e := runner.WriteInput(actor, j.ID, []byte(in.Command+"\r"), false); e != nil {
						writeEndpointErr(w, e, "unknown")
						return
					}
				}
				writeJSON(w, 200, ToolReply{Text: fmt.Sprintf("session=%s state=%s visibility=interactive next_cursor=0", j.ID, j.View().State), Structured: map[string]any{"visible_session_v1": true, "session": j.ID, "next_cursor": 0}})
				return
			}
			if in.Command != "" {
				if !replayed {
					_ = runner.WriteInput(actor, j.ID, []byte(in.Command+"\n"), false)
				}
				waitMs := 1500
				if in.WaitMs != nil {
					waitMs = *in.WaitMs
				}
				_, data, _, next, _, _ := runner.WaitOutput(r.Context(), actor, j.ID, 0, waitMs, 128<<10)
				writeJSON(w, 200, ToolReply{Text: fmt.Sprintf("session=%s next_cursor=%d\n%s", j.ID, next, string(data))})
				return
			}
			writeJSON(w, 200, ToolReply{Text: fmt.Sprintf("session=%s state=%s", j.ID, j.View().State)})
		case "wait-input":
			writeEndpointErr(w, errors.New("持续交互需要新版主控，请升级后重试"), "none")
			return
		case "wait-input-v2", "wait-input-v3":
			writeEndpointErr(w, errors.New("现场交互计时协议已更新，请升级主控"), "none")
			return
		case "wait-input-v4":
			j, e := runner.Get(actor, in.ID)
			if e != nil {
				writeEndpointErr(w, e, "none")
				return
			}
			if !j.Visible || !allowPTY {
				writeEndpointErr(w, errors.New("需要已打开的现场可见 PTY"), "none")
				return
			}
			var policy ptycore.InteractionPolicy
			{
				if in.InteractionPolicy == nil {
					writeEndpointErr(w, errors.New("missing interaction policy"), "none")
					return
				}
				policy, e = ptycore.ResolveInteractionPolicy(in.InteractionPolicy.InitialS, in.InteractionPolicy.MaxS, in.InteractionPolicy.MaxS)
				if e != nil {
					writeEndpointErr(w, e, "none")
					return
				}
			}
			started, e := runner.BeginVisibleWait(actor, in.ID, in.Command, policy)
			if e != nil {
				writeEndpointErr(w, e, "none")
				return
			}
			var initSnap *ptycore.InteractionSnapshot
			if started {
				events, cur, next, more, active, e := runner.WaitInteraction(r.Context(), actor, in.ID, 0, policy.InitialS*1000, in.InteractionTransportMs)
				if e != nil {
					writeEndpointErr(w, e, "unknown")
					return
				}
				snap := ptycore.InteractionSnapshot{Events: events, Cursor: cur, NextCursor: next, More: more, Active: active, Gap: cur != 0}
				initSnap = &snap
			}
			txt, st := ptycore.FormatInteractionWaitReply(in.ID, "", started, policy, initSnap)
			writeJSON(w, 200, ToolReply{Text: txt, Structured: st})
			return
		case "exec":
			if j, e := runner.Get(actor, in.ID); e == nil && j.Visible && j.HasVisibleWait() {
				writeEndpointErr(w, errors.New("现场正在持续交互；执行任务请使用独立 exec"), "none")
				return
			}
			_, _, _, preEnd, _, err := runner.WaitOutput(r.Context(), actor, in.ID, 0, 0, 1)
			if err != nil {
				writeEndpointErr(w, err, "none")
				return
			}
			if err := runner.WriteInput(actor, in.ID, []byte(in.Command+"\n"), false); err != nil {
				writeEndpointErr(w, err, "none")
				return
			}
			waitMs := 1500
			if in.WaitMs != nil {
				waitMs = *in.WaitMs
			}
			_, data, _, next, _, _ := runner.WaitOutput(r.Context(), actor, in.ID, preEnd, waitMs, 128<<10)
			writeJSON(w, 200, ToolReply{Text: fmt.Sprintf("session=%s next_cursor=%d\n%s", in.ID, next, string(data))})
		case "resize":
			j, err := runner.Resize(actor, in.ID, in.Cols, in.Rows)
			if err != nil {
				writeEndpointErr(w, err, "none")
				return
			}
			v := j.View()
			writeJSON(w, 200, ToolReply{Text: fmt.Sprintf("session=%s cols=%d rows=%d", j.ID, v.Cols, v.Rows)})
		case "close":
			if err := runner.Cancel(actor, in.ID); err != nil {
				writeEndpointErr(w, err, "none")
				return
			}
			writeJSON(w, 200, ToolReply{Text: fmt.Sprintf("session=%s closed", in.ID)})
		case "list":
			list := runner.List(actor, true)
			if len(list) == 0 {
				writeJSON(w, 200, ToolReply{Text: "no active sessions"})
				return
			}
			var lines []string
			for _, j := range list {
				v := j.View()
				lines = append(lines, fmt.Sprintf("session=%s state=running pid=%d cwd=%s", j.ID, v.PID, j.Cwd))
			}
			writeJSON(w, 200, ToolReply{Text: strings.Join(lines, "\n")})
		default:
			writeEndpointErr(w, errors.New("unknown session action"), "none")
		}

	case "io":
		var in struct {
			ID                     string `json:"id"`
			Stdin                  string `json:"stdin"`
			StdinBase64            string `json:"stdin_base64"`
			EOF                    bool   `json:"eof"`
			Signal                 string `json:"signal"`
			Cursor                 *int64 `json:"cursor"`
			WaitMs                 *int   `json:"wait_ms"`
			YieldMs                *int   `json:"yield_ms"`
			Stream                 string `json:"stream"`
			Encoding               string `json:"encoding"`
			InteractionTransportMs int    `json:"interaction_transport_ms"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			writeEndpointErr(w, err, "none")
			return
		}
		if in.Stream == "interaction" {
			if in.Stdin != "" || in.StdinBase64 != "" || in.EOF || in.Signal != "" || in.Encoding != "" {
				writeEndpointErr(w, errors.New("interaction output is read-only"), "none")
				return
			}
			cursor := int64(0)
			if in.Cursor != nil {
				cursor = *in.Cursor
			}
			wait := ptycore.InteractionWaitMs(in.YieldMs, in.WaitMs)
			events, cur, next, more, active, e := runner.WaitInteraction(r.Context(), actor, in.ID, cursor, wait, in.InteractionTransportMs)
			if e != nil {
				writeEndpointErr(w, e, "none")
				return
			}
			snap := ptycore.InteractionSnapshot{Events: events, Cursor: cur, NextCursor: next, More: more, Active: active, Gap: cur != cursor}
			txt, st := snap.FormatReply(in.ID, "")
			writeJSON(w, 200, ToolReply{Text: txt, Structured: st})
			return
		}
		if in.Stream == "status" {
			if in.Cursor != nil || in.Encoding != "" || in.Stdin != "" || in.StdinBase64 != "" || in.EOF || in.Signal != "" {
				writeEndpointErr(w, errors.New("io stream=status is read-only; omit cursor, encoding, stdin and signal"), "none")
				return
			}
			j, err := runner.Get(actor, in.ID)
			if err != nil {
				writeEndpointErr(w, err, "none")
				return
			}
			wait := 0
			if in.YieldMs != nil {
				wait = *in.YieldMs
			} else if in.WaitMs != nil {
				wait = *in.WaitMs
			}
			runner.WaitCompletion(r.Context(), j, wait)
			if err := r.Context().Err(); err != nil {
				writeEndpointErr(w, err, "none")
				return
			}
			v := j.View()
			exit := ""
			if v.ExitCode != nil {
				exit = fmt.Sprintf(" exit=%d", *v.ExitCode)
			}
			writeJSON(w, 200, ToolReply{Text: fmt.Sprintf("state=%s%s id=%s output=not_read", v.State, exit, j.ID), Effect: "none", ProcessExit: v.ExitCode})
			return
		}
		if in.Stdin != "" || in.StdinBase64 != "" || in.EOF {
			data := []byte(in.Stdin)
			if in.StdinBase64 != "" {
				var dErr error
				data, dErr = base64.StdEncoding.DecodeString(in.StdinBase64)
				if dErr != nil {
					writeJSON(w, 400, map[string]string{"error": "invalid stdin_base64", "effect": "none"})
					return
				}
			}
			if err := runner.WriteInput(actor, in.ID, data, in.EOF); err != nil {
				writeEndpointErr(w, err, "none")
				return
			}
		}
		if in.Signal != "" {
			if err := runner.Signal(actor, in.ID, in.Signal); err != nil {
				writeEndpointErr(w, err, "none")
				return
			}
		}
		cur := int64(0)
		if in.Cursor != nil {
			cur = *in.Cursor
		}
		waitMs := 2000
		if in.YieldMs != nil {
			waitMs = *in.YieldMs
		} else if in.WaitMs != nil {
			waitMs = *in.WaitMs
		}
		j, data, usedCur, next, more, err := runner.WaitOutput(r.Context(), actor, in.ID, cur, waitMs, 128<<10)
		if err != nil {
			writeEndpointErr(w, err, "none")
			return
		}
		v := j.View()
		exit := ""
		if v.ExitCode != nil {
			exit = fmt.Sprintf(" exit=%d", *v.ExitCode)
		}
		writeJSON(w, 200, ToolReply{Text: fmt.Sprintf("state=%s%s cursor=%d next_cursor=%d more=%t id=%s\n%s",
			v.State, exit, usedCur, next, more, j.ID, string(data)), ProcessExit: v.ExitCode})

	case "jobs":
		var in struct {
			State string `json:"state"`
			Limit int    `json:"limit"`
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &in); err != nil {
				writeEndpointErr(w, err, "none")
				return
			}
		}
		state := strings.ToLower(strings.TrimSpace(in.State))
		switch state {
		case "", "*", "all", "active", "starting", "running", "waiting_for_human", "succeeded", "failed", "cancelled", "timed_out", "lost", "interrupted":
		default:
			writeEndpointErr(w, errors.New("invalid jobs state"), "none")
			return
		}
		if in.Limit <= 0 || in.Limit > 100 {
			in.Limit = 30
		}
		var lines []string
		for _, j := range runner.List(actor, false) {
			st := j.View().State
			if state == "active" && st != "running" && st != "starting" && st != "waiting_for_human" {
				continue
			}
			if state != "" && state != "*" && state != "all" && state != "active" && state != st {
				continue
			}
			lines = append(lines, fmt.Sprintf("id=%s state=%s", j.ID, st))
			if len(lines) >= in.Limit {
				break
			}
		}
		if len(lines) == 0 {
			writeJSON(w, 200, ToolReply{Text: "no matching jobs"})
			return
		}
		writeJSON(w, 200, ToolReply{Text: strings.Join(lines, "\n")})

	default:
		writeJSON(w, 403, map[string]string{"error": "纯执行终端仅支持 exec/session/io/jobs 四项执行原语", "effect": "none"})
	}
}

func RunDaemonLoop(ctx context.Context, runner *Runner, onSelfUninstall func(allowExit bool) string) {
	dir := ""
	if runner != nil {
		dir = runner.Dir
	} else {
		dir = ptycore.DefaultDir()
	}
	for {
		if ctx.Err() != nil {
			if runner != nil {
				runner.CloseAll()
			}
			return
		}
		raw, err := os.ReadFile(StatePath(dir))
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
				continue
			}
		}
		jb, epTLS, _, err := DecodeBundle(EncodeBundleFromJSON(raw))
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
				continue
			}
		}

		sessionRunner := NewRunner(dir)
		sessionCtx, stop := context.WithCancel(ctx)
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			tk := time.NewTicker(time.Second)
			defer tk.Stop()
			for {
				select {
				case <-sessionCtx.Done():
					return
				case <-tk.C:
					cur, e := os.ReadFile(StatePath(dir))
					if e != nil || !bytes.Equal(cur, raw) {
						stop()
						return
					}
				}
			}
		}()

		var wasRevoked atomic.Bool
		host, _ := os.Hostname()
		handler := NewHandler(sessionRunner, onSelfUninstall)
		proofOrTok := jb.ProofSig
		if proofOrTok == "" {
			proofOrTok = jb.Token
		}
		_ = relay.RunUniversalAgent(sessionCtx, jb.NodeID, jb.EPPub, proofOrTok, epTLS, jb.CtrlFP, jb.Ticket, jb.Name, host, runtime.GOOS, runtime.GOARCH, func(sctx context.Context, conn net.Conn) error {
			ln := &singleConnListener{conn: conn, done: make(chan struct{})}
			srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
			go func() {
				select {
				case <-sctx.Done():
					_ = ln.Close()
				case <-ln.done:
				}
			}()
			_ = srv.Serve(ln)
			return nil
		}, func() {
			wasRevoked.Store(true)
			if cur, e := os.ReadFile(StatePath(dir)); e == nil && bytes.Equal(cur, raw) && onSelfUninstall != nil {
				_ = onSelfUninstall(true)
			}
		}, relay.NearbyOptions{Enabled: func() bool { return true }, Registration: func(online bool) {
			path := filepath.Join(dir, "run", "relay.ready")
			if online {
				if e := os.MkdirAll(filepath.Dir(path), 0700); e == nil {
					_ = os.WriteFile(path, []byte(fmt.Sprintf("%d %s\n", os.Getpid(), jb.NodeID)), 0600)
				}
				fmt.Fprintln(os.Stderr, "Magterm relay registration acknowledged")
			} else {
				_ = os.Remove(path)
			}
		}})
		stop()
		<-watchDone
		sessionRunner.CloseAll()
		if wasRevoked.Load() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func EncodeBundleFromJSON(raw []byte) string {
	var jb JoinBundle
	if json.Unmarshal(raw, &jb) != nil {
		return ""
	}
	return EncodeBundle(jb)
}

func IsDaemonLockHeld(dir string) bool {
	lf, err := os.OpenFile(filepath.Join(dir, "run", "daemon.lock"), os.O_RDWR, 0600)
	if err != nil {
		return false
	}
	defer lf.Close()
	if ptycore.TryLockFile(lf) == nil {
		ptycore.UnlockFile(lf)
		return false
	}
	return true
}

func StopRunningAgent(dir string) {
	if !IsDaemonLockHeld(dir) {
		return
	}
	raw, err := os.ReadFile(filepath.Join(dir, "run", "daemon.info"))
	if err != nil {
		return
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 2 || fields[1] != "agent" {
		return
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 || pid == os.Getpid() {
		return
	}
	if p, fErr := os.FindProcess(pid); fErr == nil {
		_ = p.Kill()
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !IsDaemonLockHeld(dir) {
			break
		}
		time.Sleep(60 * time.Millisecond)
	}
}

func StartBackgroundAgent(ctx context.Context, exe, dir string) error {
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "run"), 0700); err != nil {
		return err
	}
	if !IsDaemonLockHeld(dir) {
		_ = os.Remove(filepath.Join(dir, "run", "daemon.info"))
	}
	logF, err := os.OpenFile(filepath.Join(dir, "service.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer logF.Close()
	cmd := exec.Command(exe, "agent")
	cmd.Env = append(os.Environ(), "MAGTERM_HOME="+dir)
	cmd.Stdout = logF
	cmd.Stderr = logF
	ptycore.SetPgidAttr(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	startedPID := cmd.Process.Pid
	// Reap the child and distinguish an actual exit from a slow startup.
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	infoPath := filepath.Join(dir, "run", "daemon.info")
	localReady := false
	expectedNode := ""
	if runtime.GOOS == "windows" {
		if raw, e := os.ReadFile(StatePath(dir)); e == nil {
			if jb, _, _, e := DecodeBundle(EncodeBundleFromJSON(raw)); e == nil {
				expectedNode = jb.NodeID
			}
		}
	}
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if raw, rErr := os.ReadFile(infoPath); rErr == nil {
			fields := strings.Fields(string(raw))
			if len(fields) >= 2 && fields[0] == strconv.Itoa(startedPID) && fields[1] == "agent" && IsDaemonLockHeld(dir) {
				localReady = true
				if expectedNode != "" {
					ready, _ := os.ReadFile(filepath.Join(dir, "run", "relay.ready"))
					if strings.TrimSpace(string(ready)) != fmt.Sprintf("%d %s", startedPID, expectedNode) {
						goto waitMore
					}
				}
				select {
				case err := <-exited:
					return fmt.Errorf("后台终端代理启动后退出: %v；请检查 service.log", err)
				default:
					return nil
				}
			}
		}
	waitMore:
		select {
		case err := <-exited:
			return fmt.Errorf("后台终端代理提前退出: %v；请检查 service.log", err)
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			if localReady {
				return errors.New("后台终端代理已启动，但未在20秒内收到中继注册回执，请检查 service.log")
			}
			return errors.New("后台终端代理未在20秒内写入有效就绪记录，请检查 service.log")
		case <-tick.C:
		}
	}
}

func CanCleanEndpointHome(dir string) bool {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if !filepath.IsAbs(clean) || clean == string(filepath.Separator) {
		return false
	}
	if vol := filepath.VolumeName(clean); vol != "" && strings.EqualFold(clean, vol+string(filepath.Separator)) {
		return false
	}
	if st, e := os.Lstat(clean); e == nil && !st.IsDir() {
		return false
	} else if e != nil && !os.IsNotExist(e) {
		return false
	}
	if _, e := os.Lstat(filepath.Join(clean, "magterm.db")); !os.IsNotExist(e) {
		return false
	}
	if st, e := os.Lstat(filepath.Join(clean, "run")); e == nil && !st.IsDir() {
		return false
	} else if e != nil && !os.IsNotExist(e) {
		return false
	}
	return true
}

func CleanRuntimeResidue(dir string) {
	if !CanCleanEndpointHome(dir) || IsDaemonLockHeld(dir) {
		return
	}
	clean := filepath.Clean(dir)
	for _, rel := range []string{"service.log", filepath.Join("run", "daemon.info"), filepath.Join("run", "daemon.lock"), filepath.Join("run", "relay.ready"), filepath.Join("run", "windows-task.owned"), filepath.Join("run", "authorization.request"), filepath.Join("run", "authorization.receipt"), filepath.Join("run", "authorization.skip")} {
		_ = os.Remove(filepath.Join(clean, rel))
	}
	_ = os.Remove(filepath.Join(clean, "run"))
	_ = os.Remove(clean)
}

func SpawnDetachedAgentSelfCleaner(dir string) bool {
	if !CanCleanEndpointHome(dir) {
		return false
	}
	clean := filepath.Clean(dir)
	exe, _ := os.Executable()
	if resolved, e := filepath.EvalSymlinks(exe); e == nil {
		exe = resolved
	}
	if runtime.GOOS == "windows" {
		managedExe := ""
		if la := os.Getenv("LOCALAPPDATA"); la != "" {
			cand := filepath.Join(la, "Magterm", "bin", "magterm-agent.exe")
			if strings.EqualFold(filepath.Clean(exe), filepath.Clean(cand)) {
				managedExe = cand
			}
		}
		script := `ping 127.0.0.1 -n 3 >nul & if exist "%MAGTERM_HOME%\magterm.db" exit /b 1 & "%MT_AGENT_SELF%" uninstall & if errorlevel 1 exit /b 1 & if defined MT_AGENT_EXE del /f /q "%MT_AGENT_EXE%" >nul 2>&1`
		cmd := exec.Command("cmd.exe", "/d", "/v:off", "/c", script)
		cmd.Env = append(os.Environ(), "MAGTERM_HOME="+clean, "MT_AGENT_SELF="+exe, "MT_AGENT_EXE="+managedExe)
		cmd.Dir = os.TempDir()
		ptycore.SetPgidAttr(cmd)
		if cmd.Start() != nil {
			return false
		}
		_ = cmd.Process.Release()
		return true
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		// The detached uninstall uses this same service ownership check.
		path, expected, err := endpointServiceConfig(runtime.GOOS, exe, clean)
		if err != nil {
			return false
		}
		if _, _, err := ownedEndpointConfig(runtime.GOOS, path, expected, exe, clean); err != nil {
			return false
		}
	}
	managedExe := ""
	if home, e := os.UserHomeDir(); e == nil {
		cand := filepath.Join(home, ".local", "bin", "magterm-agent")
		if filepath.Clean(exe) == filepath.Clean(cand) {
			managedExe = cand
		}
	}
	script := `sleep 1; d="$1"; b="$2"; [ -d "$d" ] && [ ! -L "$d" ] && [ ! -e "$d/magterm.db" ] && [ ! -L "$d/magterm.db" ] && [ ! -L "$d/run" ] || exit 1; MAGTERM_HOME="$d" "$3" uninstall || exit 1; if [ -n "$b" ]; then rm -f -- "$b"; fi`
	cmd := exec.Command("/bin/sh", "-c", script, "magterm-agent-cleaner", clean, managedExe, exe)
	cmd.Dir = os.TempDir()
	ptycore.SetPgidAttr(cmd)
	if cmd.Start() != nil {
		return false
	}
	_ = cmd.Process.Release()
	return true
}
