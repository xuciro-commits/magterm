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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"quickrun/internal/engine"
	"quickrun/internal/gateway"
	"quickrun/internal/tunnel"
)

const defaultAddr = "127.0.0.1:18780"
const defaultURL = "http://" + defaultAddr

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "quickrun:", err)
		os.Exit(1)
	}
}
func usage() {
	fmt.Print(`QuickRun — 本地执行网关

  quickrun serve [--addr 127.0.0.1:18780]
  quickrun install | uninstall | status | token | dashboard
  quickrun workspace add NAME /absolute/path [--shell] [--programs git,go,make]
  quickrun workspace list
  quickrun client add NAME WORKSPACE | list | edit NAME LABEL WORKSPACE | revoke NAME | delete NAME
  quickrun exec WORKSPACE -- PROGRAM [ARGS...]
  quickrun start WORKSPACE -- PROGRAM [ARGS...]
  quickrun shell WORKSPACE "COMMAND"
  quickrun jobs | logs JOB [OFFSET] | wait JOB | stop JOB
  quickrun mcp

QUICKRUN_HOME 可覆盖 ~/.quickrun。QUICKRUN_URL 仅允许本机 HTTP 地址。
MCP 接入需要通过 QUICKRUN_TOKEN 提供专用客户端令牌。
Shell 模式与程序允许列表仅用于可信本机执行，并非操作系统沙箱。
`)
}
func printJSON(v any) error {
	e := json.NewEncoder(os.Stdout)
	e.SetIndent("", "  ")
	return e.Encode(v)
}
func parseBase() (string, error) {
	base := os.Getenv("QUICKRUN_URL")
	if base == "" {
		base = defaultURL
	}
	return validateBase(base)
}
func validateBase(base string) (string, error) {
	u, e := url.Parse(base)
	if e != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("QUICKRUN_URL 必须为本机 HTTP 地址")
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return "", errors.New("QUICKRUN_URL 必须使用本机回环 IP")
	}
	return strings.TrimRight(base, "/"), nil
}
func localRemote(mcpMode bool) (gateway.Remote, error) {
	base, e := parseBase()
	if e != nil {
		return gateway.Remote{}, e
	}
	token := os.Getenv("QUICKRUN_TOKEN")
	if mcpMode && os.Getenv("QUICKRUN_TOKEN_FILE") != "" {
		p := os.Getenv("QUICKRUN_TOKEN_FILE")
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
		return gateway.Remote{}, errors.New("请通过 QUICKRUN_TOKEN 设置专用客户端令牌，不允许隐式使用管理员权限")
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
		f := flag.NewFlagSet("worker", flag.ContinueOnError)
		home := f.String("home", "", "")
		if e := f.Parse(args[1:]); e != nil {
			return e
		}
		if *home == "" || f.NArg() != 1 {
			return errors.New("任务监督进程参数无效")
		}
		s, e := engine.Open(*home)
		if e != nil {
			return e
		}
		defer s.Close()
		return s.Worker(f.Arg(0))
	case "serve":
		f := flag.NewFlagSet("serve", flag.ContinueOnError)
		addr := f.String("addr", defaultAddr, "本机监听地址")
		if e := f.Parse(args[1:]); e != nil {
			return e
		}
		return serve(*addr)
	case "install":
		return install()
	case "uninstall":
		return uninstall()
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
	case "dashboard":
		u, e := parseBase()
		if e != nil {
			return e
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
		if len(args) > 1 {
			return namedMCP(args[1:])
		}
		remote, e := localRemote(true)
		if e != nil {
			return e
		}
		return gateway.NewMCP(remote.Dispatch).Run(context.Background(), &mcp.StdioTransport{})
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
		if e = printJSON(value); e != nil {
			return e
		}
		if path == "/api/v1/tools/run" {
			var result gateway.RunResult
			if e = json.Unmarshal(raw, &result); e != nil {
				return e
			}
			if !result.Job.Active() && result.Job.State != "succeeded" {
				return fmt.Errorf("job %s: %s", result.Job.ID, result.Job.State)
			}
		}
		return nil
	}
	call := func(name string, v any) error { return request("POST", "/api/v1/tools/"+name, v) }
	switch args[0] {
	case "workspace":
		if len(args) == 2 && args[1] == "list" {
			return request("GET", "/api/v1/workspaces", nil)
		}
		if len(args) < 4 || args[1] != "add" {
			return errors.New("workspace add NAME /path [--shell] [--programs list]")
		}
		f := flag.NewFlagSet("workspace", flag.ContinueOnError)
		shell := f.Bool("shell", false, "允许可信本机 Shell 执行")
		progs := f.String("programs", "", "允许执行的程序名称")
		if e = f.Parse(args[4:]); e != nil {
			return e
		}
		var programs []string
		if *progs != "" {
			programs = strings.Split(*progs, ",")
		}
		return request("POST", "/api/v1/workspaces", engine.Workspace{Name: args[2], Root: args[3], Shell: *shell, Programs: programs})
	case "client":
		if len(args) == 2 && args[1] == "list" {
			return request("GET", "/api/v1/clients", nil)
		}
		if len(args) == 4 && args[1] == "add" {
			return request("POST", "/api/v1/clients", map[string]string{"name": args[2], "workspace": args[3]})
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
		return errors.New("client add NAME WORKSPACE | list | edit NAME LABEL WORKSPACE | revoke NAME | delete NAME")
	case "exec", "start":
		if len(args) < 4 || args[2] != "--" {
			return errors.New("exec/start WORKSPACE -- PROGRAM [ARGS...]")
		}
		name := "start"
		if args[0] == "exec" {
			name = "run"
		}
		return call(name, engine.Spec{Workspace: args[1], Argv: args[3:]})
	case "shell":
		if len(args) != 3 {
			return errors.New("shell WORKSPACE COMMAND")
		}
		return call("run", engine.Spec{Workspace: args[1], Command: args[2]})
	case "jobs":
		return call("jobs", gateway.Empty{})
	case "logs":
		if len(args) < 2 || len(args) > 3 {
			return errors.New("logs JOB [OFFSET]")
		}
		v := gateway.LogsArgs{Job: args[1]}
		if len(args) == 3 {
			n, e := strconv.ParseInt(args[2], 10, 64)
			if e != nil {
				return e
			}
			v.Offset = &n
		}
		return call("logs", v)
	case "wait":
		if len(args) != 2 {
			return errors.New("wait JOB")
		}
		return call("wait", gateway.WaitArgs{Job: args[1], WaitS: 25})
	case "stop":
		if len(args) != 2 {
			return errors.New("stop JOB")
		}
		return call("stop", gateway.JobArgs{Job: args[1]})
	default:
		usage()
		return errors.New("未知命令")
	}
}

func serve(addr string) error {
	host, _, e := net.SplitHostPort(addr)
	if e != nil {
		return e
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("服务仅允许监听本机回环 IP")
	}
	listener, e := net.Listen("tcp", addr)
	if e != nil {
		return e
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
	token, e := store.AdminToken()
	if e != nil {
		return e
	}
	integrations := tunnel.New(store, "http://"+listener.Addr().String())
	srv := &http.Server{Handler: gateway.Server{Store: store, AdminToken: token, Tunnels: integrations, BaseURL: "http://" + listener.Addr().String()}.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 40 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	go integrations.Reconcile()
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
		_ = srv.Shutdown(c)
	}()
	fmt.Fprintln(os.Stderr, "QuickRun", engine.Version, "正在监听 http://"+listener.Addr().String())
	e = srv.Serve(listener)
	if errors.Is(e, http.ErrServerClosed) {
		return nil
	}
	return e
}
