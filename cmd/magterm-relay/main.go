package main

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"magterm/internal/relay"
	"magterm/internal/version"
)

func usage() {
	fmt.Print(`Magterm Relay — 零信任纯连接与透明转发中继服务（不含主控管理与命令执行能力）

  magterm-relay [--addr 127.0.0.1:18443] [--cert FILE --key FILE | --tls-state DIR] [--dl-dir DIR]
  magterm-relay version | --capabilities
`)
}

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "relay" {
		args = args[1:]
	}
	if len(args) == 1 {
		switch args[0] {
		case "help", "--help", "-h":
			usage()
			return
		case "version", "--version", "-v":
			fmt.Println(version.RelayVersion)
			return
		case "--capabilities":
			fmt.Println("managed-tls-v1")
			return
		}
	}
	if err := runRelay(args); err != nil {
		fmt.Fprintln(os.Stderr, "magterm-relay:", err)
		os.Exit(1)
	}
}

func runRelay(args []string) error {
	f := flag.NewFlagSet("magterm-relay", flag.ContinueOnError)
	addr := f.String("addr", "127.0.0.1:18443", "中继监听地址")
	cert := f.String("cert", "", "TLS 证书")
	key := f.String("key", "", "TLS 私钥")
	tlsState := f.String("tls-state", "", "自动管理 TLS 密钥的目录")
	dlDir := f.String("dl-dir", "", "可选静态引导脚本与分发目录")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() > 0 {
		usage()
		return fmt.Errorf("未知子命令或参数 %q（纯 Relay 二进制不包含执行或主控命令）", f.Arg(0))
	}
	host, _, err := net.SplitHostPort(*addr)
	if err != nil {
		return err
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
	srv := &http.Server{
		Addr:              *addr,
		Handler:           relay.NewHub().HTTPHandlerWithStatic(version.RelayVersion, *dlDir),
		ReadHeaderTimeout: 5 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}
	if *tlsState != "" {
		m, err := relay.OpenManagedTLS(*tlsState)
		if err != nil {
			return err
		}
		srv.TLSConfig = m.Config()
		return srv.ListenAndServeTLS("", "")
	}
	if *cert != "" {
		return srv.ListenAndServeTLS(*cert, *key)
	}
	return srv.ListenAndServe()
}
