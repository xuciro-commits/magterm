package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"magterm/internal/engine"
	"magterm/internal/gateway"
	"magterm/internal/mcp"
)

const (
	localBridgeHTTPTimeout = 22 * time.Second
	slowBridgeLogThreshold = 2 * time.Second
	asyncObserveQueueCap   = 16
)

type asyncObserveItem struct {
	ctx    context.Context
	method string
	failed bool
}

type asyncMCPObserver struct {
	ch      chan asyncObserveItem
	done    chan struct{}
	dropped atomic.Uint64
}

func newAsyncMCPObserver(life context.Context, fn gateway.MCPObserver) *asyncMCPObserver {
	o := &asyncMCPObserver{
		ch:   make(chan asyncObserveItem, asyncObserveQueueCap),
		done: make(chan struct{}),
	}
	go func() {
		defer close(o.done)
		for {
			select {
			case <-life.Done():
				return
			case it := <-o.ch:
				if fn != nil {
					fn(it.ctx, it.method, it.failed)
				}
			}
		}
	}()
	return o
}

// Enqueue never blocks the MCP tool-call reply hot path.
func (o *asyncMCPObserver) Enqueue(ctx context.Context, method string, failed bool) {
	if o == nil {
		return
	}
	select {
	case o.ch <- asyncObserveItem{ctx: context.WithoutCancel(ctx), method: method, failed: failed}:
	default:
		o.dropped.Add(1)
	}
}

func (o *asyncMCPObserver) Wait() {
	if o != nil {
		<-o.done
	}
}

func sanitizeBridgeErr(err error) string {
	if err == nil {
		return "none"
	}
	msg := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(msg, "deadline exceeded"), strings.Contains(msg, "timeout"):
		return "timeout"
	case errors.Is(err, context.Canceled), strings.Contains(msg, "canceled"):
		return "canceled"
	case strings.Contains(msg, "connection refused"):
		return "conn_refused"
	case strings.Contains(msg, "eof"):
		return "eof"
	case strings.Contains(msg, "http 4"):
		return "http_4xx"
	case strings.Contains(msg, "http 5"):
		return "http_5xx"
	default:
		return "error"
	}
}

func logSlowBridgeCall(w io.Writer, tool string, total, dispatch, heal, retry time.Duration, err error) {
	if w == nil || (total < slowBridgeLogThreshold && err == nil) {
		return
	}
	_, _ = fmt.Fprintf(w, "[magterm.bridge.slow] tool=%s total_ms=%d dispatch_ms=%d heal_ms=%d retry_ms=%d err=%s\n",
		tool, total.Milliseconds(), dispatch.Milliseconds(), heal.Milliseconds(), retry.Milliseconds(), sanitizeBridgeErr(err))
}

func isLoopbackBase(base string) bool {
	return strings.Contains(base, "127.0.0.1") || strings.Contains(base, "localhost") || strings.Contains(base, "[::1]")
}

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
	if isLoopbackBase(u) && remote.HTTP != nil {
		// Keep local loopback HTTP timeout strictly below common 25s host
		// CLIENT_TIMEOUT ceilings (MaxMCPYieldMs is 15s, leaving 7s headroom).
		remote.HTTP.Timeout = localBridgeHTTPTimeout
	}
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
	life, stop := signal.NotifyContext(context.Background(), daemonNotifySignals()...)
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
	obsQueue := newAsyncMCPObserver(life, remote.ObserveMCP)
	defer func() {
		stop()
		obsQueue.Wait()
		<-done
		select {
		case <-activated:
			send(context.Background(), "close")
		default:
		}
	}()
	srv := gateway.NewMCPWithWall(func(ctx context.Context, name string, raw json.RawMessage) (gateway.ToolReply, error) {
		tStart := time.Now()
		v, e := remote.Dispatch(ctx, name, raw)
		dispatchDur := time.Since(tStart)
		var healDur, retryDur time.Duration
		if e != nil && isLocalUnavailable(u, e) {
			tHeal := time.Now()
			hctx, hcancel := context.WithTimeout(ctx, 5*time.Second)
			healErr := ensureLocalDaemon(hctx, u)
			hcancel()
			healDur = time.Since(tHeal)
			if healErr == nil {
				tRetry := time.Now()
				v, e = remote.Dispatch(ctx, name, raw)
				retryDur = time.Since(tRetry)
			}
		}
		logSlowBridgeCall(os.Stderr, name, time.Since(tStart), dispatchDur, healDur, retryDur, e)
		if e == nil {
			activate()
		}
		return v, e
	}, gateway.ObservedMCPOptions(&mcp.ServerOptions{InitializedHandler: func(_ context.Context, _ *mcp.InitializedRequest) { activate() }}, obsQueue.Enqueue), me.WallSignboard)
	return gateway.ObserveMCP(srv, func(ctx context.Context, method string, failed bool) {
		activate()
		obsQueue.Enqueue(ctx, method, failed)
	}).Run(life, &mcp.StdioTransport{})
}

func isLocalUnavailable(base string, err error) bool {
	if err == nil {
		return false
	}
	if !isLoopbackBase(base) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "服务不可用") ||
		strings.Contains(msg, "eof")
}
