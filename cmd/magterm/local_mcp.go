package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"magterm/internal/engine"
	"magterm/internal/gateway"
	"magterm/internal/mcp"
)

const (
	localBridgeCallTimeout = 22 * time.Second
	slowBridgeLogThreshold = 2 * time.Second
	asyncObserveQueueCap   = 16
	asyncObserveTimeout    = time.Second
	asyncObserveDrainWait  = 2 * time.Second
)

type asyncObserveItem struct {
	ctx    context.Context
	method string
	failed bool
}

type asyncMCPObserver struct {
	life    context.Context
	errOut  io.Writer
	ch      chan asyncObserveItem
	done    chan struct{}
	mu      sync.Mutex
	closed  bool
	dropped atomic.Uint64
	failed  atomic.Uint64
}

func newAsyncMCPObserver(life context.Context, errOut io.Writer, fn func(context.Context, string, bool) error) *asyncMCPObserver {
	o := &asyncMCPObserver{life: life, errOut: errOut, ch: make(chan asyncObserveItem, asyncObserveQueueCap), done: make(chan struct{})}
	go func() {
		defer close(o.done)
		// Report only outside the tool reply path. If stderr itself is blocked,
		// Wait still has a bounded deadline.
		var lastDrop, lastFailed uint64
		report := func() {
			d, f := o.dropped.Load(), o.failed.Load()
			if o.errOut != nil && (d != lastDrop || f != lastFailed) {
				_, _ = fmt.Fprintf(o.errOut, "[magterm.bridge.observe] dropped=%d failed=%d\n", d, f)
				lastDrop, lastFailed = d, f
			}
		}
		defer func() {
			o.mu.Lock()
			o.closed = true
			o.dropped.Add(uint64(len(o.ch)))
			for len(o.ch) > 0 {
				<-o.ch
			}
			o.mu.Unlock()
			report()
		}()
		for {
			if life.Err() != nil {
				return
			}
			select {
			case <-life.Done():
				return
			case it := <-o.ch:
				if life.Err() != nil {
					o.dropped.Add(1)
					return
				}
				if fn != nil {
					ctx, cancel := context.WithTimeout(it.ctx, asyncObserveTimeout)
					err := fn(ctx, it.method, it.failed)
					cancel()
					if err != nil {
						o.failed.Add(1)
					}
				}
				report()
			}
		}
	}()
	return o
}

// Enqueue does no IO. Retain only the fingerprint on the process lifetime
// context, not the original request. Bound pending items and expose losses.
func (o *asyncMCPObserver) Enqueue(ctx context.Context, method string, failed bool) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || o.life.Err() != nil {
		o.dropped.Add(1)
		return
	}
	select {
	case o.ch <- asyncObserveItem{ctx: gateway.MCPObservationContext(o.life, ctx), method: method, failed: failed}:
	default:
		o.dropped.Add(1)
	}
}

func (o *asyncMCPObserver) Wait(timeout time.Duration) {
	if o == nil {
		return
	}
	if timeout <= 0 {
		timeout = asyncObserveDrainWait
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-o.done:
	case <-timer.C:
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

func logSlowBridgeCall(w io.Writer, tool string, total, dispatch, heal, retry time.Duration, err error, stages ...gateway.HTTPCallTiming) {
	if w == nil || (total < slowBridgeLogThreshold && err == nil) {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[magterm.bridge.slow] tool=%s total_ms=%d dispatch_ms=%d heal_ms=%d retry_ms=%d err=%s", tool, total.Milliseconds(), dispatch.Milliseconds(), heal.Milliseconds(), retry.Milliseconds(), sanitizeBridgeErr(err))
	for i, t := range stages {
		// Milestones are elapsed from each attempt's start, not additive stages.
		fmt.Fprintf(&b, " attempt%d_conn_us=%d attempt%d_write_us=%d attempt%d_first_byte_us=%d attempt%d_headers_us=%d attempt%d_body_us=%d attempt%d_gateway_us=%d", i+1, t.ConnUs, i+1, t.WriteUs, i+1, t.FirstByteUs, i+1, t.HeadersUs, i+1, t.BodyUs, i+1, t.GatewayUs)
	}
	b.WriteString(" host_delivery_us=unknown model_tokens=unknown model_turns=unknown\n")
	_, _ = io.WriteString(w, b.String())
}

func isLoopbackBase(base string) bool {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || u == nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// shouldAutoHealRetry returns true ONLY when the target is loopback AND the
// failed call is provably side-effect-free (EffectNone, e.g. connection refused
// before TCP connect). Never auto-replay EOF/EffectUnknown after connection.
func shouldAutoHealRetry(base string, err error) bool {
	if err == nil || !isLoopbackBase(base) {
		return false
	}
	if engine.ErrorEffect(err) != engine.EffectNone {
		return false
	}
	return isLocalUnavailable(base, err)
}

// Only the installed default listener may be recovered through the fixed
// OS service name. A custom test listener/home is not a service identity.
func installedBridgeTarget(base, home string) bool {
	u, err := url.Parse(base)
	if err != nil || !isLoopbackBase(base) || u.Scheme != "http" || u.Port() != "18780" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return false
	}
	got, err := filepath.Abs(home)
	if err != nil {
		return false
	}
	want, err := filepath.Abs(engine.DefaultDir())
	if err != nil {
		return false
	}
	return got == want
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
	heal := func(ctx context.Context, base string) error {
		if !installedBridgeTarget(base, *home) {
			return errors.New("自定义实例没有已验证的系统服务归属")
		}
		return ensureLocalDaemon(ctx, base)
	}
	loopback := isLoopbackBase(u)
	if loopback && remote.HTTP != nil {
		remote.HTTP.Timeout = localBridgeCallTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	raw, e := remote.Request(ctx, http.MethodGet, "/api/v1/me", nil)
	cancel()
	if shouldAutoHealRetry(u, e) {
		hctx, hcancel := context.WithTimeout(context.Background(), 5*time.Second)
		healErr := heal(hctx, u)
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
	obsQueue := newAsyncMCPObserver(life, os.Stderr, remote.ReportMCPObservation)
	defer func() {
		stop()
		obsQueue.Wait(asyncObserveDrainWait)
		<-done
		select {
		case <-activated:
			send(context.Background(), "close")
		default:
		}
	}()
	srv := gateway.NewMCPWithWall(func(ctx context.Context, name string, raw json.RawMessage) (gateway.ToolReply, error) {
		v, e := dispatchLocalBridge(ctx, remote, name, raw, heal, os.Stderr)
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
	if err == nil || !isLoopbackBase(base) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "服务不可用") ||
		strings.Contains(msg, "eof")
}

func dispatchLocalBridge(ctx context.Context, remote gateway.Remote, name string, raw json.RawMessage, heal func(context.Context, string) error, errOut io.Writer) (gateway.ToolReply, error) {
	u := remote.Base
	loopback := isLoopbackBase(u)
	callCtx := ctx
	var callCancel context.CancelFunc
	raw = gateway.LimitInteractionTransport(name, raw, 18000)
	if loopback {
		// Enforce one whole-call deadline covering dispatch + heal + retry
		// so total bridge wall-time stays strictly under 25s host CLIENT_TIMEOUT.
		callCtx, callCancel = context.WithTimeout(ctx, localBridgeCallTimeout)
		defer callCancel()
	}
	tStart := time.Now()
	firstCtx, firstClock := gateway.WithHTTPCallClock(callCtx)
	v, e := remote.Dispatch(firstCtx, name, raw)
	dispatchDur := time.Since(tStart)
	var healDur, retryDur time.Duration
	var retryClock *gateway.HTTPCallClock
	if shouldAutoHealRetry(u, e) && callCtx.Err() == nil {
		tHeal := time.Now()
		hctx, hcancel := context.WithTimeout(callCtx, 5*time.Second)
		healErr := heal(hctx, u)
		hcancel()
		healDur = time.Since(tHeal)
		if healErr != nil {
			e = engine.WithEffect(fmt.Errorf("网关连接失败；自动恢复未完成 (%s): %w", sanitizeBridgeErr(healErr), e), engine.EffectNone)
		}
		if healErr == nil && callCtx.Err() == nil {
			tRetry := time.Now()
			var retryCtx context.Context
			retryCtx, retryClock = gateway.WithHTTPCallClock(callCtx)
			v, e = remote.Dispatch(retryCtx, name, raw)
			retryDur = time.Since(tRetry)
		}
	}
	if total := time.Since(tStart); total >= slowBridgeLogThreshold || e != nil {
		stages := []gateway.HTTPCallTiming{firstClock.Snapshot()}
		if retryClock != nil {
			stages = append(stages, retryClock.Snapshot())
		}
		logSlowBridgeCall(errOut, name, total, dispatchDur, healDur, retryDur, e, stages...)
	}
	return v, e
}
