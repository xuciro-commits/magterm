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
	"runtime/debug"
	"strings"
	"syscall"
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
func startJoinedDaemon(ctx context.Context) error {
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
	cmd := exec.Command(exe, "serve")
	cmd.Stdout = f
	cmd.Stderr = f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if e = cmd.Start(); e != nil {
		return e
	}
	defer cmd.Process.Release()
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

  magterm serve [--addr 127.0.0.1:18780] [--allow-remote] [--mcp-addr 127.0.0.1:18781] [--web-addr 127.0.0.1:18782] [--web]
  magterm server-service-config --user USER --binary /absolute/path/magterm [--state /absolute/path]
  magterm install | reload | uninstall [--disconnect] | status | permissions [--request] | token | dashboard | desktop [--tray]
  magterm workspace add|edit NAME /absolute/path [--shell] [--programs git,go,make] | delete NAME | list
  magterm nodes | node add NAME SSH_TARGET [--mode reliable_ssh|ssh] [--cwd ~] | node delete NAME
  magterm relay [--addr 127.0.0.1:18443] [--cert FILE --key FILE | --tls-state DIR]
  magterm join --invite TOKEN [--background] [--autostart]
  magterm join --invite-stdin [--background] [--autostart]
  magterm join --hub HTTPS_URL_OR_INVITE --name NAME --role terminal|gateway --code CODE [--background] [--autostart]
  magterm bootstrap-probe --runtime shell|python|node
  magterm bootstrap-plan (JSON via stdin)
  magterm bootstrap-prepare (JSON via stdin; returns authorized host payload)
  magterm leave NAME
  magterm tailscale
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
		if e != nil || st.Mode().Perm()&0077 != 0 {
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
		if e := f.Parse(args[1:]); e != nil {
			return e
		}
		return serve(*addr, *allowRemote, *mcpAddr, *webAddr, *webEnabled)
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
		srv := &http.Server{Addr: *addr, Handler: relay.NewHub().HTTPHandler(engine.Version), ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 32 << 10}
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
	case "bootstrap-probe":
		f := flag.NewFlagSet("bootstrap-probe", flag.ContinueOnError)
		runtime := f.String("runtime", "", "宿主已授权的探测入口")
		if e := f.Parse(args[1:]); e != nil {
			return e
		}
		source, e := gateway.BootstrapProbeSource(*runtime)
		if e != nil {
			return e
		}
		_, e = fmt.Print(source)
		return e
	case "bootstrap-plan":
		if len(args) != 1 {
			return errors.New("bootstrap-plan 接收标准输入 JSON")
		}
		var request struct {
			Capabilities gateway.BootstrapCapabilities `json:"capabilities"`
			Policy       gateway.BootstrapPolicy       `json:"policy"`
			Lifetime     engine.AssistancePolicy       `json:"lifetime"`
		}
		raw, e := io.ReadAll(io.LimitReader(os.Stdin, 16385))
		if e != nil || len(raw) > 16384 {
			return errors.New("能力报告无效或超长")
		}
		if e = json.Unmarshal(raw, &request); e != nil {
			return errors.New("能力报告无效")
		}
		life, e := request.Lifetime.Normalize("terminal")
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(gateway.PlanInvitationBootstrap(request.Capabilities, request.Policy, life))
	case "bootstrap-prepare":
		if len(args) != 1 {
			return errors.New("bootstrap-prepare 接收标准输入 JSON")
		}
		var request gateway.BootstrapPrepareRequest
		raw, e := io.ReadAll(io.LimitReader(os.Stdin, 16385))
		if e != nil || len(raw) > 16384 {
			return errors.New("接入报告无效或超长")
		}
		if e = json.Unmarshal(raw, &request); e != nil {
			return errors.New("接入报告无效")
		}
		ctx, stop := context.WithTimeout(context.Background(), 2*time.Minute)
		defer stop()
		payload, e := gateway.PrepareBootstrap(ctx, engine.DefaultDir(), request)
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(payload)
	case "join":
		f := flag.NewFlagSet("join", flag.ContinueOnError)
		invitation := f.String("invite", "", "统一邀请令牌")
		inviteStdin := f.Bool("invite-stdin", false, "从标准输入读取统一邀请令牌")
		hub := f.String("hub", "", "邀请方 HTTPS 入口")
		name := f.String("name", "", "设备标识")
		role := f.String("role", "terminal", "设备类型")
		code := f.String("code", "", "一次性邀请码")
		background := f.Bool("background", false, "登记后启动后台服务")
		autostart := f.Bool("autostart", false, "显式登记为当前用户的系统服务，支持登录后自动恢复")
		if e := f.Parse(args[1:]); e != nil {
			return e
		}
		if *invitation != "" || *inviteStdin {
			if (*invitation != "" && *inviteStdin) || *hub != "" || *name != "" || *code != "" || *role != "terminal" {
				return errors.New("统一邀请不能与旧式连接参数混用")
			}
			if *inviteStdin {
				raw, e := io.ReadAll(io.LimitReader(os.Stdin, 8193))
				if e != nil || len(raw) > 8192 {
					return errors.New("邀请输入无效或超长")
				}
				*invitation = string(raw)
			}
			v, e := gateway.DecodeInvitation(*invitation, time.Now())
			if e != nil {
				return e
			}
			if v.Temporary() {
				if *background || *autostart {
					return errors.New("临时协助只允许前台运行，不安装后台或自启动服务")
				}
				ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
				defer stop()
				return gateway.RunAssistance(ctx, v)
			}
			*hub, *name, *role, *code = v.Hub, v.Name, v.Role, v.Code
		}
		if *name == "" || *code == "" {
			return errors.New("缺少设备标识或邀请码")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		// Running this command explicitly grants the inviting hub access under this OS account.
		fmt.Fprintln(os.Stderr, "正在连接已授权网关；执行权限为当前系统账户，停止连接使用 magterm leave "+*name)
		base, e := parseBase()
		if e != nil {
			return e
		}
		local := &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		u, _ := url.Parse(base)
		if u.Hostname() != "localhost" && (net.ParseIP(u.Hostname()) == nil || !net.ParseIP(u.Hostname()).IsLoopback()) {
			return errors.New("本机服务地址必须是回环地址")
		}
		active := false
		if resp, er := local.Get(base + "/healthz"); er == nil {
			if resp.StatusCode == 200 {
				var status map[string]string
				e = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&status)
				if e != nil || status["device_link"] != "1" {
					resp.Body.Close()
					return errors.New("本机 Magterm 不支持邀请接入，请先升级")
				}
				// Verify the local state directory really belongs to this daemon.
				localToken, err := os.ReadFile(filepath.Join(engine.DefaultDir(), "admin.token"))
				if err != nil {
					resp.Body.Close()
					return errors.New("本机服务与数据目录不匹配")
				}
				rr := gateway.NewRemote(base, strings.TrimSpace(string(localToken)))
				raw, err := rr.Request(ctx, "GET", "/api/v1/me", nil)
				var who struct{ Admin bool }
				if err != nil || json.Unmarshal(raw, &who) != nil || !who.Admin {
					resp.Body.Close()
					return errors.New("本机服务与数据目录不匹配")
				}
				active = true
			}
			resp.Body.Close()
		}
		if !active && base != defaultURL {
			return errors.New("自定义本机服务地址尚未启动，请先运行 magterm serve")
		}
		if e = gateway.EnrollDeviceLink(ctx, engine.DefaultDir(), *hub, *name, *role, *code); e != nil {
			return e
		}
		if active {
			fmt.Println("接入配置已保存；本机 Magterm 服务将自动连接")
			return nil
		}
		if *autostart {
			if e = installJoinedService(); e == nil {
				fmt.Println("已登记为当前用户的系统服务；重新登录后自动恢复")
				return nil
			}
			return fmt.Errorf("设备登记已保存，但系统服务安装失败；请检查服务管理器并显式运行 magterm install: %w", e)
		}
		if *background {
			return startJoinedDaemon(ctx)
		}
		fmt.Println("已注册；正在前台启动本机服务，保持运行以继续连接")
		return serve(defaultAddr, false, "", "", false)
	case "leave":
		if len(args) != 2 {
			return errors.New("用法：magterm leave NAME")
		}
		return gateway.RemoveDeviceLink(engine.DefaultDir(), args[1])
	case "permissions":
		return runPermissions(args[1:])
	case "server-service-config":
		return runServerServiceConfig(args[1:], os.Stdout)
	case "install":
		if len(args) != 1 {
			return errors.New("桌面安装：magterm install；无头服务器：magterm server-service-config --help")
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
		return exec.Command("open", u).Run()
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
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		raw, e := remote.Request(ctx, http.MethodGet, "/api/v1/me", nil)
		cancel()
		if e != nil {
			return e
		}
		var me struct {
			Grants engine.ClientGrants `json:"grants"`
		}
		if e = json.Unmarshal(raw, &me); e != nil {
			return e
		}
		return gateway.ObserveMCP(gateway.NewMCPForClient(remote.Dispatch, gateway.ObservedMCPOptions(nil, remote.ObserveMCP), me.Grants.ConfirmBeforeExec), remote.ObserveMCP).Run(context.Background(), &mcp.StdioTransport{})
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
	case "workspace":
		if len(args) == 2 && args[1] == "list" {
			return request("GET", "/api/v1/workspaces", nil)
		}
		if len(args) == 3 && args[1] == "delete" {
			return request("DELETE", "/api/v1/workspaces/"+url.PathEscape(args[2]), nil)
		}
		if len(args) < 4 || (args[1] != "add" && args[1] != "edit") {
			return errors.New("workspace add|edit NAME /path [--shell] [--programs list] | delete NAME | list")
		}
		f := flag.NewFlagSet("workspace", flag.ContinueOnError)
		shell := f.Bool("shell", false, "允许原生完整 Shell 与 PTY 执行")
		progs := f.String("programs", "", "允许执行的程序名称")
		if e = f.Parse(args[4:]); e != nil {
			return e
		}
		var programs []string
		if *progs != "" {
			programs = strings.Split(*progs, ",")
		}
		ws := engine.Workspace{Name: args[2], Root: args[3], Shell: *shell, Programs: programs}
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
	case "tailscale":
		return request("GET", "/api/v1/tailscale", nil)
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

func serve(addr string, allowRemote bool, mcpAddr, webAddr string, webEnabled bool) error {
	host, _, e := net.SplitHostPort(addr)
	if e != nil {
		return e
	}
	ip := net.ParseIP(host)
	isLoop := ip != nil && ip.IsLoopback()
	if !isLoop {
		if ip != nil && engine.IsTailscaleIP(ip) {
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
	if e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		return errors.New("另一个服务实例已占用此数据目录")
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if e = store.RecoverMCPJobs(); e != nil {
		return e
	}
	token, e := store.AdminToken()
	if e != nil {
		return e
	}

	go func() { _ = engine.LoginEnv() }()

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

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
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
			spawnUpgradeWatchdog(baseURL, targetPath, backupPath, targetVersion)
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
	handler := gateway.Server{
		Store:         store,
		AdminToken:    token,
		Tunnels:       integrations,
		BaseURL:       baseURL,
		AllowRemote:   allowRemote,
		ScopedMCPPort: scopedPort,
		Browser:       browser,
		Updater:       updater,
	}.Handler()
	browser.Bind(handler)
	go gateway.RunDeviceLinks(ctx, store, baseURL, token)
	go gateway.RunTopologyRefresh(ctx, store, baseURL)
	go gateway.RunRelayEnrollment(ctx, store)
	go gateway.RunRelayRevocations(ctx, store)
	go gateway.RunAssistanceHeartbeat(ctx, store)
	go store.RunReverseSSHLinks(ctx)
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
	return runUpgradeWatchdogWithTimeout(args, 8*time.Second)
}

func runUpgradeWatchdogWithTimeout(args []string, timeout time.Duration) error {
	f := flag.NewFlagSet("_upgrade-watchdog", flag.ContinueOnError)
	base := f.String("url", defaultURL, "")
	target := f.String("target", "", "")
	backup := f.String("backup", "", "")
	expect := f.String("expect", "", "")
	if err := f.Parse(args); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		if healthzOK(ctx, *base, *expect) {
			if *backup != "" {
				_ = os.RemoveAll(*backup)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			if *backup != "" && *target != "" {
				_ = update.Rollback(*backup, *target)
			}
			hctx, hcancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = ensureLocalDaemon(hctx, *base)
			hcancel()
			return errors.New("新版本未在超时内就绪，已自动回滚")
		case <-ticker.C:
		}
	}
}
