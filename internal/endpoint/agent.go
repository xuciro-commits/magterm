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
	Text    string `json:"text"`
	Effect  string `json:"effect,omitempty"`
	IsError bool   `json:"is_error,omitempty"`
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

// NewHandler mounts ONLY the minimal execution, telemetry, and lifecycle surface required
// by a Controlled Endpoint over a mutually-authenticated mTLS E2EE stream (zero SQLite,
// zero UI, zero MCP/OAuth, zero fleet routing, zero plugin runtime, zero client management).
func NewHandler(runner *Runner, onSelfUninstall func(allowExit bool) string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"status": "ok", "role": "endpoint", "version": version.Version})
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
			TimeoutS    *int              `json:"timeout_s"`
			WaitMs      *int              `json:"wait_ms"`
			YieldMs     *int              `json:"yield_ms"`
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
		timeoutS := 0
		if in.TimeoutS != nil && *in.TimeoutS > 0 {
			timeoutS = *in.TimeoutS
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
			hdr = fmt.Sprintf("exit=%d job=%s next_cursor=%d more=%t", *v.ExitCode, j.ID, next, more)
		}
		txt := hdr
		if len(data) > 0 {
			txt += "\n" + string(data)
		}
		writeJSON(w, 200, ToolReply{Text: txt, IsError: v.State != "running" && v.State != "succeeded", Effect: v.Effect})

	case "session":
		var in struct {
			Workspace string            `json:"workspace"`
			RequestID string            `json:"request_id"`
			Action    string            `json:"action"`
			ID        string            `json:"id"`
			Command   string            `json:"command"`
			PTY       *bool             `json:"pty"`
			Cwd       string            `json:"cwd"`
			Env       map[string]string `json:"env"`
			Cols      uint16            `json:"cols"`
			Rows      uint16            `json:"rows"`
			WaitMs    *int              `json:"wait_ms"`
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
		case "open":
			usePTY := in.PTY == nil || *in.PTY
			if usePTY && !allowPTY {
				writeJSON(w, 403, map[string]string{"error": "PTY denied", "effect": "none"})
				return
			}
			j, replayed, err := runner.StartWithIdempotency(JobSpec{
				Workspace:      in.Workspace,
				Actor:          actor,
				RequestID:      in.RequestID,
				Persistent:     true,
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
		case "exec":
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
		default:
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
		}

	case "io":
		var in struct {
			ID          string `json:"id"`
			Stdin       string `json:"stdin"`
			StdinBase64 string `json:"stdin_base64"`
			EOF         bool   `json:"eof"`
			Signal      string `json:"signal"`
			Cursor      *int64 `json:"cursor"`
			WaitMs      *int   `json:"wait_ms"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			writeEndpointErr(w, err, "none")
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
		if in.WaitMs != nil {
			waitMs = *in.WaitMs
		}
		j, data, usedCur, next, more, err := runner.WaitOutput(r.Context(), actor, in.ID, cur, waitMs, 128<<10)
		if err != nil {
			writeEndpointErr(w, err, "none")
			return
		}
		v := j.View()
		writeJSON(w, 200, ToolReply{Text: fmt.Sprintf("state=%s cursor=%d next_cursor=%d more=%t id=%s\n%s",
			v.State, usedCur, next, more, j.ID, string(data))})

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

		// Isolate a clean Runner per bound enrollment so unbinding/rebinding never leaks jobs.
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
		}, relay.NearbyOptions{Enabled: func() bool { return true }})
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
	_ = cmd.Process.Release()
	infoPath := filepath.Join(dir, "run", "daemon.info")
	for range 70 {
		if raw, rErr := os.ReadFile(infoPath); rErr == nil {
			fields := strings.Fields(string(raw))
			if len(fields) >= 2 && fields[0] == strconv.Itoa(startedPID) && fields[1] == "agent" && IsDaemonLockHeld(dir) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return errors.New("后台终端代理未在预期时间内就绪，请检查 service.log")
}

func RegisterAutostart(exe, dir string) error {
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return err
		}
	}
	if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil {
		exe = resolved
	}
	absDir, err := filepath.Abs(dir)
	if err == nil {
		dir = absDir
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "windows":
		runCmd := fmt.Sprintf(`"%s" agent`, exe)
		backend := ""
		if exec.CommandContext(ctx, "schtasks.exe", "/Create", "/F", "/TN", "Magterm", "/SC", "ONLOGON", "/TR", runCmd).Run() == nil {
			backend = "task"
			_ = exec.CommandContext(ctx, "reg.exe", "delete", `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`, "/v", "Magterm", "/f").Run()
		} else if exec.CommandContext(ctx, "reg.exe", "add", `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`, "/v", "Magterm", "/t", "REG_SZ", "/d", runCmd, "/f").Run() == nil {
			backend = "registry"
		} else {
			return errors.New("注册 Windows 登录自启动失败")
		}
		marker := filepath.Join(dir, "run", "windows-task.owned")
		_ = os.MkdirAll(filepath.Dir(marker), 0700)
		_ = os.WriteFile(marker, []byte(exe+"\nagent\n"+backend+"\n"), 0600)
		return nil
	case "linux":
		cfgDir, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		unitPath := filepath.Join(cfgDir, "systemd", "user", "magterm.service")
		if err := os.MkdirAll(filepath.Dir(unitPath), 0700); err != nil {
			return err
		}
		unit := fmt.Sprintf("# Managed by Magterm\n[Unit]\nDescription=Magterm Endpoint Agent\nAfter=network-online.target\n\n[Service]\nType=simple\nEnvironment=MAGTERM_HOME=%s\nExecStart=%s agent\nRestart=always\nRestartSec=3\n\n[Install]\nWantedBy=default.target\n", dir, exe)
		if err := os.WriteFile(unitPath, []byte(unit), 0600); err != nil {
			return err
		}
		_ = exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run()
		return exec.CommandContext(ctx, "systemctl", "--user", "enable", "--now", "magterm.service").Run()
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		plistPath := filepath.Join(home, "Library", "LaunchAgents", "dev.magterm.plist")
		if err := os.MkdirAll(filepath.Dir(plistPath), 0700); err != nil {
			return err
		}
		logPath := filepath.Join(dir, "service.log")
		plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>dev.magterm</string>
<key>ProgramArguments</key><array><string>%s</string><string>agent</string></array>
<key>EnvironmentVariables</key><dict><key>MAGTERM_HOME</key><string>%s</string></dict>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>
<key>AbandonProcessGroup</key><true/>
<key>StandardOutPath</key><string>%s</string>
<key>StandardErrorPath</key><string>%s</string>
</dict></plist>`, exe, dir, logPath, logPath)
		if err := os.WriteFile(plistPath, []byte(plist), 0600); err != nil {
			return err
		}
		uid := strconv.Itoa(os.Getuid())
		_ = exec.CommandContext(ctx, "/bin/launchctl", "bootout", "gui/"+uid+"/dev.magterm").Run()
		return exec.CommandContext(ctx, "/bin/launchctl", "bootstrap", "gui/"+uid, plistPath).Run()
	default:
		return nil
	}
}

func UnregisterAutostart() {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	switch runtime.GOOS {
	case "windows":
		dir := ptycore.DefaultDir()
		_ = os.Remove(filepath.Join(dir, "run", "windows-task.owned"))
		_ = exec.CommandContext(ctx, "schtasks.exe", "/Delete", "/F", "/TN", "Magterm").Run()
		_ = exec.CommandContext(ctx, "reg.exe", "delete", `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`, "/v", "Magterm", "/f").Run()
	case "linux":
		home, _ := os.UserHomeDir()
		_ = exec.CommandContext(ctx, "systemctl", "--user", "disable", "--now", "magterm.service").Run()
		if home != "" {
			_ = os.Remove(filepath.Join(home, ".config", "systemd", "user", "magterm.service"))
		}
		_ = exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run()
	case "darwin":
		home, _ := os.UserHomeDir()
		uid := strconv.Itoa(os.Getuid())
		_ = exec.CommandContext(ctx, "launchctl", "bootout", "gui/"+uid+"/dev.magterm").Run()
		if home != "" {
			_ = os.Remove(filepath.Join(home, "Library", "LaunchAgents", "dev.magterm.plist"))
		}
	}
}

// CleanRuntimeResidue removes endpoint runtime artifacts (service.log, run/daemon.lock,
// run/daemon.info, run/windows-task.owned, empty run/) and removes dir itself ONLY
// when no controller database (magterm.db) exists and dir is empty.
func CleanRuntimeResidue(dir string) {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "." || clean == string(filepath.Separator) {
		return
	}
	if vol := filepath.VolumeName(clean); vol != "" && strings.EqualFold(clean, vol+string(filepath.Separator)) {
		return
	}
	for _, rel := range []string{
		filepath.Join("run", "daemon.info"),
		filepath.Join("run", "daemon.lock"),
		filepath.Join("run", "windows-task.owned"),
	} {
		_ = os.Remove(filepath.Join(clean, rel))
	}
	_ = os.Remove(filepath.Join(clean, "run"))

	// Only remove service.log and the home directory if no gateway/controller SQLite DB lives here.
	if _, err := os.Stat(filepath.Join(clean, "magterm.db")); errors.Is(err, os.ErrNotExist) {
		_ = os.Remove(filepath.Join(clean, "service.log"))
		_ = os.Remove(clean)
	}
}

func SpawnDetachedAgentSelfCleaner(selfPID int, dir string) {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "." || clean == string(filepath.Separator) {
		return
	}
	if vol := filepath.VolumeName(clean); vol != "" && strings.EqualFold(clean, vol+string(filepath.Separator)) {
		return
	}
	hasControllerDB := false
	if _, err := os.Stat(filepath.Join(clean, "magterm.db")); err == nil {
		hasControllerDB = true
	}

	exe, _ := os.Executable()
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		exe = resolved
	}

	if runtime.GOOS == "windows" {
		var exeInstallRoot, singleExe string
		if !hasControllerDB {
			if la := os.Getenv("LOCALAPPDATA"); la != "" {
				cand := filepath.Clean(filepath.Join(la, "Magterm"))
				if strings.HasPrefix(strings.ToLower(filepath.Clean(exe)), strings.ToLower(cand)+string(filepath.Separator)) {
					exeInstallRoot = cand
				}
			}
			if exeInstallRoot == "" && strings.EqualFold(filepath.Base(exe), "magterm-agent.exe") {
				singleExe = exe
			}
		}
		batch := "ping 127.0.0.1 -n 2 >nul"
		if selfPID > 0 {
			batch += fmt.Sprintf(" & taskkill /F /PID %d >nul 2>&1 & ping 127.0.0.1 -n 2 >nul", selfPID)
		}
		batch += ` & if defined MT_PURGE_ROOT rmdir /s /q "%MT_PURGE_ROOT%" >nul 2>&1`
		batch += ` & if defined MT_PURGE_EXE del /f /q "%MT_PURGE_EXE%" >nul 2>&1`
		if !hasControllerDB {
			batch += ` & if defined MT_PURGE_DIR rmdir /s /q "%MT_PURGE_DIR%" >nul 2>&1`
		}
		cmd := exec.Command("cmd.exe", "/d", "/c", batch)
		cmd.Dir = os.TempDir()
		cmd.Env = append(os.Environ(),
			"MT_PURGE_ROOT="+exeInstallRoot,
			"MT_PURGE_EXE="+singleExe,
			"MT_PURGE_DIR="+clean,
		)
		ptycore.SetPgidAttr(cmd)
		if cmd.Start() == nil {
			_ = cmd.Process.Release()
		}
		return
	}

	managedExe := ""
	if !hasControllerDB && !strings.Contains(exe, ".app/Contents/MacOS/") {
		if home, _ := os.UserHomeDir(); home != "" {
			cand := filepath.Clean(filepath.Join(home, ".local", "bin", "magterm-agent"))
			if filepath.Clean(exe) == cand {
				managedExe = cand
			}
		}
	}

	var script strings.Builder
	script.WriteString("sleep 0.35; ")
	if selfPID > 0 {
		fmt.Fprintf(&script, "kill -TERM %d 2>/dev/null || true; sleep 0.35; ", selfPID)
	}
	if managedExe != "" {
		fmt.Fprintf(&script, "rm -f %s 2>/dev/null || true; ", strconv.Quote(managedExe))
	}
	for _, rel := range []string{"run/daemon.info", "run/daemon.lock", "run/windows-task.owned"} {
		fmt.Fprintf(&script, "rm -f %s 2>/dev/null || true; ", strconv.Quote(filepath.Join(clean, rel)))
	}
	fmt.Fprintf(&script, "rmdir %s 2>/dev/null || true; ", strconv.Quote(filepath.Join(clean, "run")))
	if !hasControllerDB {
		fmt.Fprintf(&script, "rm -f %s 2>/dev/null || true; ", strconv.Quote(filepath.Join(clean, "service.log")))
		fmt.Fprintf(&script, "rmdir %s 2>/dev/null || true; ", strconv.Quote(clean))
	}
	cmd := exec.Command("/bin/sh", "-c", script.String())
	cmd.Dir = os.TempDir()
	ptycore.SetPgidAttr(cmd)
	if cmd.Start() == nil {
		_ = cmd.Process.Release()
	}
}
