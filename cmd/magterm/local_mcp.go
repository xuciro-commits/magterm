package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"magterm/internal/engine"
	"magterm/internal/gateway"
	"magterm/internal/mcp"
)

func namedMCP(args []string) error {
	f := flag.NewFlagSet("mcp", flag.ContinueOnError)
	name := f.String("client", "", "本地客户端名称")
	home := f.String("home", engine.DefaultDir(), "本机数据目录")
	base := f.String("url", defaultURL, "本机服务地址")
	if e := f.Parse(args); e != nil {
		return e
	}
	if *name == "" || f.NArg() != 0 {
		return errors.New("请指定 --client")
	}
	u, e := validateBase(*base)
	if e != nil {
		return e
	}
	token, e := engine.ReadLocalToken(*home, *name)
	if e != nil {
		return e
	}
	remote := gateway.NewRemote(u, token)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	raw, e := remote.Request(ctx, http.MethodGet, "/api/v1/me", nil)
	cancel()
	if e != nil && isLocalUnavailable(u, e) {
		hctx, hcancel := context.WithTimeout(context.Background(), 5*time.Second)
		healErr := ensureLocalDaemon(hctx, u)
		hcancel()
		if healErr == nil {
			rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
			raw, e = remote.Request(rctx, http.MethodGet, "/api/v1/me", nil)
			rcancel()
		}
	}
	if e != nil {
		return e
	}
	var me struct {
		Name          string              `json:"name"`
		Admin         bool                `json:"admin"`
		Grants        engine.ClientGrants `json:"grants"`
		WallSignboard string              `json:"wall_signboard"`
	}
	if e = json.Unmarshal(raw, &me); e != nil || me.Admin || me.Name != *name {
		return errors.New("本地客户端授权不匹配")
	}

	id, e := engine.Random(16)
	if e != nil {
		return e
	}
	remote.WorkerSession = "stdio_" + id[:16]
	body, _ := json.Marshal(map[string]string{"id": id})
	life, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	activated := make(chan struct{})
	done := make(chan struct{})
	var once sync.Once
	activate := func() { once.Do(func() { close(activated) }) }
	send := func(ctx context.Context, action string) {
		c, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, _ = remote.Request(c, http.MethodPost, "/api/v1/integrations/local/sessions/"+action, strings.NewReader(string(body)))
	}
	go func() {
		defer close(done)
		select {
		case <-life.Done():
			return
		case <-activated:
		}
		send(life, "heartbeat")
		ticker := time.NewTicker(engine.LocalHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-life.Done():
				return
			case <-ticker.C:
				send(life, "heartbeat")
			}
		}
	}()
	defer func() {
		stop()
		<-done
		select {
		case <-activated:
			send(context.Background(), "close")
		default:
		}
	}()
	srv := gateway.NewMCPWithWall(func(ctx context.Context, name string, raw json.RawMessage) (gateway.ToolReply, error) {
		v, e := remote.Dispatch(ctx, name, raw)
		if e != nil && isLocalUnavailable(u, e) {
			hctx, hcancel := context.WithTimeout(ctx, 5*time.Second)
			healErr := ensureLocalDaemon(hctx, u)
			hcancel()
			if healErr == nil {
				v, e = remote.Dispatch(ctx, name, raw)
			}
		}
		if e == nil {
			activate()
		}
		return v, e
	}, gateway.ObservedMCPOptions(&mcp.ServerOptions{InitializedHandler: func(_ context.Context, _ *mcp.InitializedRequest) { activate() }}, remote.ObserveMCP), me.WallSignboard)
	return gateway.ObserveMCP(srv, func(ctx context.Context, method string, failed bool) {
		activate()
		remote.ObserveMCP(ctx, method, failed)
	}).Run(life, &mcp.StdioTransport{})
}

func isLocalUnavailable(base string, err error) bool {
	if err == nil {
		return false
	}
	if !strings.Contains(base, "127.0.0.1") && !strings.Contains(base, "localhost") && !strings.Contains(base, "[::1]") {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "服务不可用") ||
		strings.Contains(msg, "eof")
}
