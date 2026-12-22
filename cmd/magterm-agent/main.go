package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"magterm/internal/authinit"
	"magterm/internal/endpoint"
	"magterm/internal/ptycore"
	"magterm/internal/version"
)

func usage() {
	fmt.Print(`Magterm Agent — 零信任纯受控执行终端（零数据库 · 不含网关管理、中继转发、Web 控制台与 MCP 服务）

  magterm-agent join [--autostart | --background] mtjoin1_...
  magterm-agent agent
  magterm-agent leave
  magterm-agent uninstall
  magterm-agent version
`)
}

func main() {
	args := os.Args[1:]
	if err := run(args); err != nil {
		fmt.Fprintln(os.Stderr, "magterm-agent:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		usage()
		return nil
	}
	dir := ptycore.DefaultDir()
	switch args[0] {
	case "_initialize-authorization":
		return authinit.Initialize(dir)
	case "_terminal-view":
		return ptycore.RunVisibleTerminalView(args[1:]...)
	case "_terminal-wait":
		err := ptycore.RunTerminalWait(args[1:])
		if err != nil && len(args) == 4 {
			fmt.Println(ptycore.TerminalWaitResult(args[3], "failed", ""))
		}
		return err
	case "version", "--version", "-v":
		fmt.Println(version.AgentVersion)
		return nil
	case "join":
		f := flag.NewFlagSet("join", flag.ContinueOnError)
		background := f.Bool("background", false, "登记后后台运行")
		autostart := f.Bool("autostart", false, "注册为开机自启动")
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
		if err := f.Parse(append(flagPart, posPart...)); err != nil {
			return err
		}
		raw := strings.TrimSpace(*invite)
		if raw == "" && f.NArg() == 1 {
			raw = strings.TrimSpace(f.Arg(0))
		}
		if raw == "" {
			return errors.New("用法：magterm-agent join [--autostart] [--background] mtjoin1_...")
		}
		if *autostart && (runtime.GOOS == "darwin" || runtime.GOOS == "linux") {
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			jb, err := endpoint.JoinUnixAutostart(exe, dir, raw)
			if err != nil {
				return err
			}
			fmt.Println("已绑定并启动受控终端节点 " + jb.Name)
			return nil
		}
		if !endpoint.CanCleanEndpointHome(dir) {
			return errors.New("不是独立受控端目录；拒绝修改主控端或其他目录")
		}
		jb, err := endpoint.SaveBundle(dir, raw)
		if err != nil {
			return err
		}
		if *autostart {
			exe, _ := os.Executable()
			if err := endpoint.RegisterAutostart(exe, dir); err != nil {
				return fmt.Errorf("自启动注册失败（尚未完成安装）: %w", err)
			}
			if runtime.GOOS == "windows" || !endpoint.IsDaemonLockHeld(dir) {
				endpoint.StopRunningAgent(dir)
				ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
				defer cancel()
				if err := endpoint.StartBackgroundAgent(ctx, exe, dir); err != nil {
					return err
				}
			}
			fmt.Println("已绑定并启动受控终端节点 " + jb.Name)
			return nil
		}
		if *background {
			exe, _ := os.Executable()
			endpoint.StopRunningAgent(dir)
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			if err := endpoint.StartBackgroundAgent(ctx, exe, dir); err != nil {
				return err
			}
			fmt.Println("已在后台启动受控终端节点 " + jb.Name)
			return nil
		}
		fmt.Println("已绑定受控终端节点 " + jb.Name)
		return runAgentDaemon(dir)
	case "agent":
		if !endpoint.CanCleanEndpointHome(dir) {
			return errors.New("不是独立受控端目录；拒绝启动")
		}
		debug.SetGCPercent(35)
		debug.SetMemoryLimit(14 << 20)
		return runAgentDaemon(dir)
	case "leave":
		if !endpoint.CanCleanEndpointHome(dir) {
			return errors.New("不是独立受控端目录；拒绝修改")
		}
		err := endpoint.RemoveBundle(dir)
		endpoint.StopRunningAgent(dir)
		return err
	case "uninstall":
		if !endpoint.CanCleanEndpointHome(dir) {
			return errors.New("不是独立受控端目录；拒绝清理主控端或其他目录")
		}
		if err := endpoint.UnregisterAutostart(dir); err != nil {
			return err
		}
		err := endpoint.RemoveBundle(dir)
		endpoint.StopRunningAgent(dir)
		endpoint.CleanRuntimeResidue(dir)
		return err
	default:
		usage()
		return fmt.Errorf("未知子命令 %q（纯受控端不包含 serve/relay/desktop/mcp 等网关或中继能力）", args[0])
	}
}

func runAgentDaemon(dir string) error {
	if err := os.MkdirAll(filepath.Join(dir, "run"), 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "run", "daemon.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := ptycore.TryLockFile(lock); err != nil {
		return errors.New("另一个终端代理实例已占用此数据目录")
	}
	defer ptycore.UnlockFile(lock)
	stopAwake := ptycore.HoldSystemAwake("Magterm background execution endpoint")
	defer stopAwake()

	infoPath := filepath.Join(dir, "run", "daemon.info")
	if err := os.WriteFile(infoPath, []byte(fmt.Sprintf("%d agent\n", os.Getpid())), 0600); err != nil {
		return fmt.Errorf("写入启动就绪记录失败: %w", err)
	}
	defer os.Remove(infoPath)
	readyPath := filepath.Join(dir, "run", "relay.ready")
	_ = os.Remove(readyPath)
	defer os.Remove(readyPath)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	go authinit.Run(ctx, dir)
	runner := endpoint.NewRunner(dir)
	endpoint.RunDaemonLoop(ctx, runner, func(allowExit bool) string {
		if !endpoint.CanCleanEndpointHome(dir) {
			return "controller_preserved"
		}
		if err := endpoint.RemoveBundle(dir); err != nil {
			return "unbind_only"
		}
		if !allowExit || !endpoint.SpawnDetachedAgentSelfCleaner(dir) {
			return "unbind_only"
		}
		go func() {
			time.Sleep(200 * time.Millisecond)
			os.Exit(0)
		}()
		return "full_uninstall"
	})
	return nil
}
