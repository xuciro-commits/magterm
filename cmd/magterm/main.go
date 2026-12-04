package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"magterm/internal/engine"
	"magterm/internal/gateway"
	"magterm/internal/mcp"
	"magterm/internal/relay"
	"magterm/internal/tunnel"
	"magterm/internal/update"
	_ "magterm/plugins/all"
)

const defaultAddr = "127.0.0.1:18780"
const defaultURL = "http://" + defaultAddr

// An explicitly requested background join starts the existing service binary
// in a separate session. No invitation secret appears in its process arguments.
func startJoinedDaemonMode(ctx context.Context, mode string) error {
	if mode != "agent" {
		mode = "serve"
	}
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	dir := engine.DefaultDir()
	if e = os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	f, e := os.OpenFile(filepath.Join(dir, "service.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	defer f.Close()
	cmd := exec.Command(exe, mode)
	cmd.Stdout = f
	cmd.Stderr = f
	setDetachedDaemonCmd(cmd)
	if e = cmd.Start(); e != nil {
		return e
	}
	startedPID := cmd.Process.Pid
	defer cmd.Process.Release()
	if mode == "agent" {
		infoPath := filepath.Join(dir, "run", "daemon.info")
		for i := 0; i < 60; i++ {
			if raw, err := os.ReadFile(infoPath); err == nil {
				fields := strings.Fields(string(raw))
				if len(fields) >= 2 && fields[0] == fmt.Sprint(startedPID) && fields[1] == "agent" {
					fmt.Println("已启动零端口超轻执行终端代理（不监听本地端口、不开启主控台）")
					return nil
				}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(120 * time.Millisecond):
			}
		}
		return errors.New("设备已登记，但后台终端代理未就绪，请检查 service.log")
	}
	c := &http.Client{Timeout: time.Second}
	for i := 0; i < 40; i++ {
		req, _ := http.NewRequestWithContext(ctx, "GET", defaultURL+"/healthz", nil)
		if resp, e := c.Do(req); e == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				fmt.Println("已注册并启动后台服务；重启系统后请使用系统服务管理器恢复")
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return errors.New("设备已登记，但后台服务未就绪，请检查 service.log")
}

func main() {
	args := os.Args[1:]
	if len(args) == 0 && strings.Contains(os.Args[0], ".app/Contents/MacOS/") {
		args = []string{"desktop"}
	}
	if err := run(args); err != nil {
		fmt.Fprintln(os.Stderr, "magterm:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Print(`Magterm — 透明的本地与跨网络原生执行基础设施

  magterm serve [--addr 127.0.0.1:18780] [--allow-remote] [--mcp-addr 127.0.0.1:18781] [--web-addr 127.0.0.1:18782] [--web] [--relay-addr :18444]
  magterm install | reload | uninstall [--disconnect] | status | permissions [--request] | token | dashboard | desktop [--tray]
  magterm storage [--offline | --prune-updates]
  magterm update-diagnostics
  magterm workspace add|edit NAME /absolute/path | delete NAME | list
  magterm nodes | node add NAME SSH_TARGET [--mode reliable_ssh|ssh] [--cwd ~] | node delete NAME
  magterm agent
  magterm relay [--addr 127.0.0.1:18443] [--cert FILE --key FILE | --tls-state DIR] [--dl-dir DIR]
  magterm join BUNDLE [--background] [--autostart]
  magterm leave
  magterm client add NAME WORKSPACE [--pty=true] [--nodes local] [--remote-ingress=false] | list | edit NAME LABEL WORKSPACE | revoke NAME | delete NAME
  magterm exec WORKSPACE -- PROGRAM [ARGS...]
  magterm shell WORKSPACE "COMMAND"
  magterm start WORKSPACE -- PROGRAM [ARGS...]
  magterm session [open|exec|list|close] [WORKSPACE_OR_ID] [COMMAND]
  magterm jobs | io ID [--stdin TEXT] [--signal SIGINT] [--cursor 0] | stop ID
  magterm mcp
`)
}

func printJSON(v any) error {
	e := json.NewEncoder(os.Stdout)
	e.SetIndent("", "  ")
	return e.Encode(v)
}

func parseBase() (string, error) {
	base := os.Getenv("MAGTERM_URL")
	if base == "" {
		base = defaultURL
	}
	return validateBase(base)
}

func validateBase(base string) (string, error) {
	u, e := url.Parse(base)
	if e != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("MAGTERM_URL 必须为有效的 HTTP/HTTPS 地址")
	}
	return strings.TrimRight(base, "/"), nil
}

func localRemote(mcpMode bool) (gateway.Remote, error) {
	base, e := parseBase()
	if e != nil {
		return gateway.Remote{}, e
	}
	token := os.Getenv("MAGTERM_TOKEN")
	if mcpMode && os.Getenv("MAGTERM_TOKEN_FILE") != "" {
		p := os.Getenv("MAGTERM_TOKEN_FILE")
		st, e := os.Stat(p)
		if e != nil || (runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0) {
			return gateway.Remote{}, errors.New("客户端令牌文件缺失或权限不安全")
		}
		b, e := os.ReadFile(p)
		if e != nil {
			return gateway.Remote{}, e
		}
		token = strings.TrimSpace(string(b))
	}
	if token == "" && mcpMode {
		return gateway.Remote{}, errors.New("请通过 MAGTERM_TOKEN 设置专用客户端令牌")
	}
	if token == "" {
		b, e := os.ReadFile(filepath.Join(engine.DefaultDir(), "admin.token"))
		if e != nil {
			return gateway.Remote{}, e
		}
		token = strings.TrimSpace(string(b))
	}
	return gateway.NewRemote(base, token), nil
}

func run(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		usage()
		return nil
	}
	switch args[0] {
	case "version", "--version":
		fmt.Println(engine.Version)
		return nil
	case "update-diagnostics":
		if len(args) != 1 {
			return errors.New("update-diagnostics 不接受额外参数")
		}
		rows, e := update.ReadAttemptHistory(engine.DefaultDir())
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(rows)
	case "worker":
		debug.SetGCPercent(40)
		debug.SetMemoryLimit(12 << 20)
		f := flag.NewFlagSet("worker", flag.ContinueOnError)
		home := f.String("home", "", "")
		if e := f.Parse(args[1:]); e != nil {
			return e
		}
		if *home == "" || f.NArg() != 1 {
			return errors.New("任务监督进程参数无效")
		}
		s, e := engine.OpenWorker(*home)
		if e != nil {
			return e
		}
		defer s.Close()
		return s.Worker(f.Arg(0))
	case "serve":
		debug.SetGCPercent(50)
		debug.SetMemoryLimit(20 << 20)
		f := flag.NewFlagSet("serve", flag.ContinueOnError)
		addr := f.String("addr", defaultAddr, "监听地址")
		allowRemote := f.Bool("allow-remote", false, "允许局域网或 Tailscale 节点访问")
		webAddr := f.String("web-addr", gateway.DefaultBrowserConsoleAddr, "独立本机 Web 控制台地址")
		webEnabled := f.Bool("web", false, "启动时开启浏览器控制台")
		mcpAddr := f.String("mcp-addr", "", "独立受限 MCP 入口监听地址（供 Tailscale Funnel / Serve / Aperture 使用）")
		relayAddr := f.String("relay-addr", "", "开启内置公网回连监听地址（如 :18444，自动生成 #pk_ 钉扎）")
		if e := f.Parse(args[1:]); e != nil {
			return e
		}
		return serve(*addr, *allowRemote, *mcpAddr, *webAddr, *webEnabled, *relayAddr)
	case "agent":
		debug.SetGCPercent(35)
		debug.SetMemoryLimit(14 << 20)
		return runAgent()
	case "relay":
		if len(args) == 2 && args[1] == "--capabilities" {
			fmt.Println("managed-tls-v1")
			return nil
		}
		f := flag.NewFlagSet("relay", flag.ContinueOnError)
		addr := f.String("addr", "127.0.0.1:18443", "中继监听地址")
		cert := f.String("cert", "", "TLS 证书")
		key := f.String("key", "", "TLS 私钥")
		tlsState := f.String("tls-state", "", "自动管理 TLS 密钥的目录")
		dlDir := f.String("dl-dir", "", "可选静态引导脚本与分发目录")
		if e := f.Parse(args[1:]); e != nil {
			return e
		}
		host, _, e := net.SplitHostPort(*addr)
		if e != nil {
			return e
		}
		if *tlsState != "" && (*cert != "" || *key != "") {
			return errors.New("自动 TLS 和手动证书不能同时使用")
		}
		if (*cert == "") != (*key == "") {
			return errors.New("必须同时提供证书和私钥")
		}
		if *tlsState == "" && *cert == "" && host != "localhost" && (net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback()) {
			return errors.New("公网中继必须使用 TLS；反向代理请监听回环")
		}
		srv := &http.Server{Addr: *addr, Handler: relay.NewHub().HTTPHandlerWithStatic(engine.Version, *dlDir), ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 32 << 10}
		if *tlsState != "" {
			m, e := relay.OpenManagedTLS(*tlsState)
			if e != nil {
				return e
			}
			srv.TLSConfig = m.Config()
			return srv.ListenAndServeTLS("", "")
		}
		if *cert != "" {
			return srv.ListenAndServeTLS(*cert, *key)
		}
		return srv.ListenAndServe()
	case "join":
		f := flag.NewFlagSet("join", flag.ContinueOnError)
		background := f.Bool("background", false, "登记后启动后台服务")
		autostart := f.Bool("autostart", false, "注册为用户级自启动服务")
		invite := f.String("invite", "", "跨网接入凭证")
		var flagPart, posPart []string
		for i := 0; i < len(args[1:]); i++ {
			a := args[1+i]
			if a == "--" {
				posPart = append(posPart, args[1+i+1:]...)
				break
			}
			if strings.HasPrefix(a, "-") {
				flagPart = append(flagPart, a)
				if (a == "-invite" || a == "--invite") && 1+i+1 < len(args) {
					i++
					flagPart = append(flagPart, args[1+i])
				}
				continue
			}
			posPart = append(posPart, a)
		}
		if e := f.Parse(append(flagPart, posPart...)); e != nil {
			return e
		}
		raw := strings.TrimSpace(*invite)
		if raw == "" && f.NArg() == 1 {
			raw = strings.TrimSpace(f.Arg(0))
		}
		if raw == "" {
			return errors.New("用法：magterm join [--background] [--autostart] mtjoin1_...")
		}
		jb, e := gateway.SaveJoinedBundle(engine.DefaultDir(), raw)
		if e != nil {
			return e
		}
		mode := "agent"
		if jb.IsGatewayRole() {
			mode = "serve"
		}
		if healthzOK(context.Background(), defaultURL, "") {
			fmt.Println("已绑定节点 " + jb.Name + "，本机运行中的 Magterm 已自动接管连接")
			return nil
		}
		if *autostart {
			if e = installJoinedServiceMode(mode); e != nil {
				return e
			}
			fmt.Println("已绑定节点 " + jb.Name + " 并注册自启动服务（模式：" + mode + "）")
			return nil
		}
		if *background {
			return startJoinedDaemonMode(context.Background(), mode)
		}
		if mode == "serve" {
			return serve(defaultAddr, false, "", "", false, "")
		}
		return runAgent()
	case "leave":
		return gateway.LeaveJoinedBundle(engine.DefaultDir())
	case "permissions":
		return runPermissions(args[1:])
	case "install":
		if len(args) != 1 {
			return errors.New("用法：magterm install")
		}
		return install()
	case "reload":
		return reload()
	case "_upgrade-watchdog":
		return runUpgradeWatchdog(os.Args[2:])
	case "uninstall":
		return runUninstall(args[1:])
	case "token":
		s, e := engine.Open(engine.DefaultDir())
		if e != nil {
			return e
		}
		defer s.Close()
		t, e := s.AdminToken()
		if e == nil {
			fmt.Println(t)
		}
		return e
	case "desktop":
		return desktopLaunch(args[1:])
	case "dashboard":
		remote, e := localRemote(false)
		if e != nil {
			return e
		}
		raw, e := remote.Request(context.Background(), "PUT", "/api/v1/web-console", strings.NewReader(`{"enabled":true}`))
		if e != nil {
			return e
		}
		var status gateway.BrowserConsoleStatus
		if e = json.Unmarshal(raw, &status); e != nil {
			return e
		}
		if !status.Enabled || status.URL == "" {
			return errors.New("Web 控制台未开启")
		}
		u := status.URL + "/"
		if b, err := os.ReadFile(filepath.Join(engine.DefaultDir(), "admin.token")); err == nil {
			if tok := strings.TrimSpace(string(b)); tok != "" {
				u += "#token=" + url.PathEscape(tok)
			}
		}
		return openBrowserURL(u)
	case "status":
		u, e := parseBase()
		if e != nil {
			return e
		}
		client := &http.Client{Timeout: 3 * time.Second}
		resp, e := client.Get(u + "/healthz")
		if e != nil {
			return e
		}
		defer resp.Body.Close()
		_, e = io.Copy(os.Stdout, resp.Body)
		if resp.StatusCode != 200 {
			return fmt.Errorf("status %d", resp.StatusCode)
		}
		return e
	case "storage":
		if len(args) == 2 && args[1] == "--offline" {
			report, e := update.InspectStorage(engine.DefaultDir(), engine.Version, "", false, time.Now())
			if e != nil {
				return e
			}
			return printJSON(report)
		}

	case "mcp":
		debug.SetGCPercent(30)
		debug.SetMemoryLimit(8 << 20)
		if len(args) > 1 {
			return namedMCP(args[1:])
		}
		remote, e := localRemote(true)
		if e != nil {
			return e
		}
		if sid, rErr := engine.Random(8); rErr == nil {
			remote.WorkerSession = "mux_" + sid
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		rawMe, e := remote.Request(ctx, http.MethodGet, "/api/v1/me", nil)
		cancel()
		if e != nil {
			return e
		}
		var me struct {
			WallSignboard string `json:"wall_signboard"`
		}
		_ = json.Unmarshal(rawMe, &me)

		life, stop := signal.NotifyContext(context.Background(), daemonNotifySignals()...)
		defer stop()
		connBody := fmt.Sprintf(`{"conn_id":%q}`, remote.WorkerSession)
		sendConn := func(c context.Context, action string) {
			if remote.WorkerSession == "" {
				return
			}
			cctx, ccancel := context.WithTimeout(c, 2*time.Second)
			defer ccancel()
			_, _ = remote.Request(cctx, http.MethodPost, "/api/v1/collab/conn/"+action, strings.NewReader(connBody))
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			sendConn(life, "heartbeat")
			ticker := time.NewTicker(engine.LocalHeartbeatInterval)
			defer ticker.Stop()
			for {
				select {
				case <-life.Done():
					return
				case <-ticker.C:
					sendConn(life, "heartbeat")
				}
			}
		}()
		defer func() {
			stop()
			<-done
			sendConn(context.Background(), "close")
		}()
		return gateway.ObserveMCP(gateway.NewMCPWithWall(remote.Dispatch, gateway.ObservedMCPOptions(nil, remote.ObserveMCP), me.WallSignboard), remote.ObserveMCP).Run(life, &mcp.StdioTransport{})
	}

	remote, e := localRemote(false)
	if e != nil {
		return e
	}
	ctx := context.Background()
	request := func(method, path string, v any) error {
		var body io.Reader
		if v != nil {
			b, e := json.Marshal(v)
			if e != nil {
				return e
			}
			body = strings.NewReader(string(b))
		}
		raw, e := remote.Request(ctx, method, path, body)
		if e != nil {
			return e
		}
		var value any
		if e = json.Unmarshal(raw, &value); e != nil {
			return e
		}
		return printJSON(value)
	}
	callTool := func(name string, v any) error {
		b, e := json.Marshal(v)
		if e != nil {
			return e
		}
		rep, e := remote.Dispatch(ctx, name, b)
		if e != nil {
			return e
		}
		fmt.Println(rep.Text)
		if rep.IsError {
			return errors.New("command exited with non-zero status")
		}
		return nil
	}

	switch args[0] {
	case "storage":
		if len(args) == 1 {
			return request("GET", "/api/v1/storage", nil)
		}
		if len(args) == 2 && args[1] == "--prune-updates" {
			return request("POST", "/api/v1/storage/prune-updates", map[string]bool{"apply": true})
		}
		return errors.New("storage [--offline | --prune-updates]")

	case "workspace":
		if len(args) == 2 && args[1] == "list" {
			return request("GET", "/api/v1/workspaces", nil)
		}
		if len(args) == 3 && args[1] == "delete" {
			return request("DELETE", "/api/v1/workspaces/"+url.PathEscape(args[2]), nil)
		}
		if len(args) != 4 || (args[1] != "add" && args[1] != "edit") {
			return errors.New("workspace add|edit NAME /path | delete NAME | list")
		}
		ws := engine.Workspace{Name: args[2], Root: args[3]}
		if args[1] == "edit" {
			return request("PATCH", "/api/v1/workspaces/"+url.PathEscape(args[2]), ws)
		}
		return request("POST", "/api/v1/workspaces", ws)
	case "nodes":
		return callTool("nodes", gateway.Empty{})
	case "node":
		if len(args) == 1 || (len(args) == 2 && args[1] == "list") {
			return request("GET", "/api/v1/nodes", nil)
		}
		if len(args) == 3 && args[1] == "delete" {
			return request("DELETE", "/api/v1/nodes/"+url.PathEscape(args[2]), nil)
		}
		if len(args) >= 4 && args[1] == "add" {
			f := flag.NewFlagSet("node-add", flag.ContinueOnError)
			mode := f.String("mode", "reliable_ssh", "连接模式: reliable_ssh | ssh | tailscale | direct")
			cwd := f.String("cwd", "~", "远端默认工作目录")
			label := f.String("label", "", "节点显示名称")
			port := f.Int("port", 0, "SSH 端口（0 表示遵循 ~/.ssh/config 或默认 22）")
			if e = f.Parse(args[4:]); e != nil {
				return e
			}
			return request("POST", "/api/v1/nodes", engine.NodeCreate{
				Name:       args[2],
				Label:      *label,
				Mode:       *mode,
				SSHTarget:  args[3],
				SSHPort:    *port,
				DefaultCwd: *cwd,
			})
		}
		return errors.New("node add NAME SSH_TARGET [--mode reliable_ssh|ssh] [--cwd ~] | node delete NAME | node list")
	case "client":
		if len(args) == 2 && args[1] == "list" {
			return request("GET", "/api/v1/clients", nil)
		}
		if len(args) >= 4 && args[1] == "add" {
			f := flag.NewFlagSet("client-add", flag.ContinueOnError)
			pty := f.Bool("pty", true, "允许 PTY 交互会话")
			nodes := f.String("nodes", "local", "允许路由节点（逗号分隔）")
			ingress := f.Bool("remote-ingress", false, "允许通过远程受限入口(:18781)接入")
			if e = f.Parse(args[4:]); e != nil {
				return e
			}
			return request("POST", "/api/v1/clients", map[string]any{
				"name":      args[2],
				"workspace": args[3],
				"grants": engine.ClientGrants{
					AllowPTY:           *pty,
					AllowedNodes:       strings.Split(*nodes, ","),
					AllowRemoteIngress: *ingress,
				},
			})
		}
		if len(args) == 3 && args[1] == "delete" {
			return request("DELETE", "/api/v1/clients/"+url.PathEscape(args[2]), nil)
		}
		if len(args) == 5 && args[1] == "edit" {
			return request("PATCH", "/api/v1/clients/"+url.PathEscape(args[2]), map[string]string{"label": args[3], "workspace": args[4]})
		}
		if len(args) == 3 && args[1] == "revoke" {
			return request("POST", "/api/v1/clients/"+url.PathEscape(args[2])+"/revoke", nil)
		}
		return errors.New("client add NAME WORKSPACE [--pty] [--nodes list] [--remote-ingress] | list | edit NAME LABEL WORKSPACE | revoke NAME | delete NAME")
	case "exec", "start":
		if len(args) < 4 || args[2] != "--" {
			return errors.New("exec/start WORKSPACE -- PROGRAM [ARGS...]")
		}
		bg := args[0] == "start"
		return callTool("exec", gateway.ExecArgs{Workspace: args[1], Argv: args[3:], Background: bg})
	case "shell":
		if len(args) != 3 {
			return errors.New("shell WORKSPACE COMMAND")
		}
		return callTool("exec", gateway.ExecArgs{Workspace: args[1], Command: args[2]})
	case "session":
		act := "list"
		if len(args) > 1 {
			act = args[1]
		}
		switch act {
		case "list":
			return callTool("session", gateway.SessionArgs{Action: "list"})
		case "open":
			ws := ""
			if len(args) > 2 {
				ws = args[2]
			}
			return callTool("session", gateway.SessionArgs{Action: "open", Workspace: ws})
		case "exec":
			if len(args) < 4 {
				return errors.New("session exec SESSION_ID COMMAND")
			}
			return callTool("session", gateway.SessionArgs{Action: "exec", ID: args[2], Command: args[3]})
		case "close":
			if len(args) < 3 {
				return errors.New("session close SESSION_ID")
			}
			return callTool("session", gateway.SessionArgs{Action: "close", ID: args[2]})
		default:
			return errors.New("session open [WORKSPACE] | exec ID COMMAND | list | close ID")
		}
	case "jobs":
		return callTool("jobs", gateway.JobsArgs{})
	case "io", "logs":
		if len(args) < 2 {
			return errors.New("io ID [--stdin TEXT] [--signal SIG] [--cursor N]")
		}
		id := args[1]
		f := flag.NewFlagSet("io", flag.ContinueOnError)
		in := f.String("stdin", "", "写入标准输入")
		sig := f.String("signal", "", "发送信号")
		cur := f.Int64("cursor", -1, "流字节偏移")
		eof := f.Bool("eof", false, "关闭 stdin")
		if e = f.Parse(args[2:]); e != nil {
			return e
		}
		var curPtr *int64
		if *cur >= 0 {
			curPtr = cur
		}
		return callTool("io", gateway.IOArgs{ID: id, Stdin: *in, Signal: *sig, Cursor: curPtr, EOF: *eof})
	case "stop":
		if len(args) != 2 {
			return errors.New("stop ID")
		}
		return request("POST", "/api/v1/jobs/"+url.PathEscape(args[1])+"/stop", nil)
	default:
		usage()
		return errors.New("未知命令")
	}
}

func runAgent() error {
	store, e := engine.Open(engine.DefaultDir())
	if e != nil {
		return e
	}
	defer store.Close()
	lock, e := os.OpenFile(filepath.Join(store.Dir, "run", "daemon.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return e
	}
	defer lock.Close()
	if e = engine.TryLockFile(lock); e != nil {
		return errors.New("另一个终端代理或服务实例已占用此数据目录")
	}
	defer engine.UnlockFile(lock)
	_ = lock.Truncate(0)
	_, _ = lock.Seek(0, 0)
	_, _ = fmt.Fprintf(lock, "%d agent\n", os.Getpid())
	infoPath := filepath.Join(store.Dir, "run", "daemon.info")
	_ = os.WriteFile(infoPath, []byte(fmt.Sprintf("%d agent\n", os.Getpid())), 0600)
	defer os.Remove(infoPath)
	if e = store.RecoverTasks(); e != nil {
		return e
	}
	go func() { _ = engine.LoginEnv() }()
	ctx, cancel := signal.NotifyContext(context.Background(), daemonNotifySignals()...)
	defer cancel()
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = store.Sweep()
			}
		}
	}()
	gateway.EnableProductionSelfUninstall()
	fmt.Fprintln(os.Stderr, "Magterm", engine.Version, "零端口执行终端代理已启动（纯外连 E2EE 模式）")
	gateway.RunJoinedRelayAgentWithMode(ctx, store, true)
	return nil
}

func serve(addr string, allowRemote bool, mcpAddr, webAddr string, webEnabled bool, relayAddr string) error {
	host, _, e := net.SplitHostPort(addr)
	if e != nil {
		return e
	}
	ip := net.ParseIP(host)
	isLoop := ip != nil && ip.IsLoopback()
	if !isLoop {
		if ip != nil && ip.IsPrivate() {
			allowRemote = true
		} else if !allowRemote {
			return errors.New("非回环或非 Tailscale IP 监听需要显式指定 --allow-remote")
		}
	}
	var listener net.Listener
	var socketActivated bool
	if addr == defaultAddr {
		listener, socketActivated, _ = launchdListener("Listeners")
	}
	if listener == nil {
		listener, e = net.Listen("tcp", addr)
		if e != nil {
			return e
		}
	}
	defer listener.Close()

	store, e := engine.Open(engine.DefaultDir())
	if e != nil {
		return e
	}
	defer store.Close()
	lock, e := os.OpenFile(filepath.Join(store.Dir, "run", "daemon.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return e
	}
	defer lock.Close()
	if e = engine.TryLockFile(lock); e != nil {
		return errors.New("另一个服务实例已占用此数据目录")
	}
	defer engine.UnlockFile(lock)
	_ = lock.Truncate(0)
	_, _ = lock.Seek(0, 0)
	_, _ = fmt.Fprint(lock, os.Getpid())
	infoPath := filepath.Join(store.Dir, "run", "daemon.info")
	_ = os.WriteFile(infoPath, []byte(fmt.Sprintf("%d serve\n", os.Getpid())), 0600)
	defer os.Remove(infoPath)
	if e = store.RecoverTasks(); e != nil {
		return e
	}
	gateway.EnableProductionSelfUninstall()
	token, e := store.AdminToken()
	if e != nil {
		return e
	}

	go func() {
		_ = engine.LoginEnv()
		gateway.SyncHostWall(store, "")
	}()

	baseListenHost := listener.Addr().String()
	if strings.HasPrefix(baseListenHost, "0.0.0.0:") || strings.HasPrefix(baseListenHost, "[::]:") {
		_, p, _ := net.SplitHostPort(baseListenHost)
		baseListenHost = "127.0.0.1:" + p
	}
	baseURL := "http://" + baseListenHost

	scopedPort := engine.DefaultScopedMCPPort
	var scopedSrv *http.Server
	var scopedLn net.Listener
	targetMCPAddr := mcpAddr
	if targetMCPAddr == "" && addr == defaultAddr {
		targetMCPAddr = fmt.Sprintf("127.0.0.1:%d", engine.DefaultScopedMCPPort)
	}
	if targetMCPAddr != "" {
		if ln, err := net.Listen("tcp", targetMCPAddr); err == nil {
			scopedLn = ln
			scopedPort = ln.Addr().(*net.TCPAddr).Port
			scopedSrv = &http.Server{
				Handler:           gateway.NewScopedMCPHandler(store, baseURL),
				ReadHeaderTimeout: 5 * time.Second,
				ReadTimeout:       30 * time.Second,
				WriteTimeout:      45 * time.Second,
				IdleTimeout:       60 * time.Second,
			}
			defer scopedLn.Close()
		}
	}

	ctx, cancel := signal.NotifyContext(context.Background(), daemonNotifySignals()...)
	defer cancel()

	targetPath, isAppBundle := detectUpgradeTarget()
	appPath := ""
	if isAppBundle {
		appPath = targetPath
	}
	updater := gateway.NewUpdateManager(store, update.Config{
		AppPath:        appPath,
		CurrentVersion: engine.Version,
		WorkDir:        store.Dir,
	}, targetPath, isAppBundle, socketActivated, func(backupPath, targetVersion string) error {
		// Spawn an independent watchdog before draining so if the new binary
		// fails to come up healthy, the backup is rolled back automatically.
		if backupPath != "" {
			if e := spawnUpgradeWatchdog(baseURL, targetPath, backupPath, targetVersion); e != nil {
				return e
			}
		}
		go func() {
			time.Sleep(150 * time.Millisecond)
			cancel()
		}()
		return nil
	})
	updater.Start(ctx)

	integrations := tunnel.New(store, baseURL)
	browser := gateway.NewBrowserConsole(webAddr)
	embeddedRelay := gateway.NewEmbeddedRelay(store.Dir)
	if relayAddr != "" {
		st, err := embeddedRelay.StartFromFlag(relayAddr)
		if err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "Magterm 内置公网回连已开启:", st.URL)
	} else {
		_ = embeddedRelay.RestoreIfEnabled()
	}
	defer embeddedRelay.Close()
	mcpIngress := gateway.NewMCPIngressManager(store, baseURL, scopedPort, embeddedRelay)
	mcpIngress.Start(ctx)
	defer mcpIngress.Close()
	pairing := gateway.NewNearbyPairing(ctx, store)
	defer pairing.Close()
	previews := gateway.NewPortPreviews(store)
	defer previews.Close()
	handler := gateway.Server{
		Previews:      previews,
		Pairing:       pairing,
		Store:         store,
		AdminToken:    token,
		Tunnels:       integrations,
		BaseURL:       baseURL,
		AllowRemote:   allowRemote,
		ScopedMCPPort: scopedPort,
		Browser:       browser,
		EmbeddedRelay: embeddedRelay,
		MCPIngress:    mcpIngress,
		Updater:       updater,
	}.Handler()
	browser.Bind(handler)
	go gateway.RunJoinedRelayAgent(ctx, store)
	if webEnabled {
		if _, err := browser.SetEnabled(true); err != nil {
			return err
		}
	}
	defer browser.SetEnabled(false)
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
	go integrations.Reconcile()
	if scopedSrv != nil && scopedLn != nil {
		go func() {
			fmt.Fprintln(os.Stderr, "Magterm Scoped MCP (Funnel/Aperture) 正在监听 http://"+scopedLn.Addr().String()+"/mcp")
			_ = scopedSrv.Serve(scopedLn)
		}()
	}
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = store.Sweep()
			}
		}
	}()
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if scopedSrv != nil {
			_ = scopedSrv.Shutdown(c)
		}
		_ = srv.Shutdown(c)
	}()
	fmt.Fprintln(os.Stderr, "Magterm", engine.Version, "正在监听 http://"+listener.Addr().String())
	e = srv.Serve(listener)
	if errors.Is(e, http.ErrServerClosed) {
		return nil
	}
	return e
}

func detectUpgradeTarget() (string, bool) {
	exe, err := os.Executable()
	if err != nil {
		return "", false
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	marker := string(os.PathSeparator) + "Contents" + string(os.PathSeparator) + "MacOS" + string(os.PathSeparator)
	if idx := strings.Index(exe, marker); idx > 0 {
		bundle := exe[:idx]
		if strings.HasSuffix(bundle, ".app") {
			return bundle, true
		}
	}
	return exe, false
}

func runUpgradeWatchdog(args []string) error {
	return runUpgradeWatchdogWithTimeout(args, 25*time.Second)
}

func runUpgradeWatchdogWithTimeout(args []string, timeout time.Duration) error {
	f := flag.NewFlagSet("_upgrade-watchdog", flag.ContinueOnError)
	base := f.String("url", defaultURL, "")
	target := f.String("target", "", "")
	backup := f.String("backup", "", "")
	expect := f.String("expect", "", "")
	receiptDir := f.String("receipt-dir", "", "")
	parentPID := f.Int("parent-pid", 0, "")
	if err := f.Parse(args); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// The helper is also invoked by an older installed daemon. The canonical
	// launch agent is recognized only from the exact local installation.
	rebind := upgradeServiceRebindNeeded(*base, *target)
	if rebind && *receiptDir == "" {
		*receiptDir = engine.DefaultDir()
		if *parentPID == 0 {
			*parentPID = os.Getppid()
		}
	}
	r, _ := update.ReadAttempt(*receiptDir)
	if r.Target != *expect {
		r = update.AttemptReceipt{Target: *expect}
	}
	record := func(phase, outcome, reason string) {
		r.Phase, r.Outcome, r.Reason = phase, outcome, reason
		if e := update.WriteAttempt(*receiptDir, r); e != nil {
			fmt.Fprintln(os.Stderr, "upgrade receipt write failed:", e)
		}
	}
	rebindErr := error(nil)
	if rebind {
		// Capture the prior launch constraint before replacing its registration.
		r.Evidence = upgradeServiceEvidence(ctx)
		if r.From == "" && *backup != "" {
			old := filepath.Join(*backup, "Contents", "MacOS", "magterm")
			c, cancel := context.WithTimeout(ctx, 2*time.Second)
			if b, e := exec.CommandContext(c, old, "--version").Output(); e == nil {
				r.From = update.NormalizeVersion(string(b))
			}
			cancel()
		}
		record("service_registration", "pending", "")
		// Wait for the previous daemon to drain when its PID is known. The
		// helper is detached and never changes the installed plist.
		rebindErr = waitUpgradeParent(ctx, *parentPID)
		if rebindErr == nil && !healthzOK(ctx, *base, *expect) {
			rebindErr = rebindUpgradeService(ctx)
		}
		if rebindErr != nil {
			fmt.Fprintln(os.Stderr, "upgrade service registration:", rebindErr)
		}
	}
	if runtime.GOOS == "windows" && *target != "" {
		time.Sleep(350 * time.Millisecond)
		sctx, scancel := context.WithTimeout(ctx, 4*time.Second)
		_ = ensureLocalDaemon(sctx, *base)
		scancel()
	}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		if healthzOK(ctx, *base, *expect) {
			record("health_check", "succeeded", "")
			// Keep the previous installed version for manual rollback. The next
			// swap replaces this single sibling; the cache pruner never touches it.
			return nil
		}
		select {
		case <-ctx.Done():
			reason := "新版健康检查超时"
			if rebindErr != nil {
				reason = "新版服务重新登记失败"
			}
			if rebind {
				eCtx, eCancel := context.WithTimeout(context.Background(), time.Second)
				if evidence := upgradeServiceEvidence(eCtx); evidence != "" {
					r.Evidence = evidence
				}
				eCancel()
			}
			record("rollback", "pending", reason)
			if *backup == "" || *target == "" {
				record("rollback", "rollback_failed", "缺少回滚备份")
				return errors.New("新版本未就绪，缺少回滚备份")
			}
			if e := update.Rollback(*backup, *target); e != nil {
				record("rollback", "rollback_failed", "新版未就绪且文件回滚失败")
				return fmt.Errorf("新版本未就绪且回滚失败: %w", e)
			}
			hctx, hcancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer hcancel()
			if rebind {
				if e := rebindUpgradeService(hctx); e != nil {
					record("rollback", "rollback_failed", "旧版文件已恢复，服务重新登记失败")
					return e
				}
			}
			// Never call the production service manager for arbitrary test URLs.
			if *base == defaultURL {
				_ = ensureLocalDaemon(hctx, *base)
			}
			if rebind {
				for !healthzOK(hctx, *base, r.From) && hctx.Err() == nil {
					time.Sleep(200 * time.Millisecond)
				}
				if hctx.Err() != nil {
					record("rollback", "rollback_failed", "旧版文件已恢复，但服务健康检查未通过")
					return hctx.Err()
				}
			}
			record("rollback", "rolled_back", reason+"，已恢复旧版")
			return errors.New("新版本未就绪，已自动回滚")
		case <-ticker.C:
		}
	}
}
