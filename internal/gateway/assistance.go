package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"magterm/internal/engine"
)

type assistanceHooks struct {
	stop     context.CancelFunc
	deadline time.Time
	client   *http.Client
	last     atomic.Int64
	wg       sync.WaitGroup
}

func (h *assistanceHooks) touch() { h.last.Store(time.Now().UnixMilli()) }

// Calls stay in-process; the temporary endpoint has no listening port.
type assistanceLocalTransport struct {
	handler http.Handler
	mu      sync.Mutex
	closed  bool
	wg      sync.WaitGroup
}

func (t *assistanceLocalTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, errors.New("协助已结束")
	}
	t.wg.Add(1)
	t.mu.Unlock()
	defer t.wg.Done()
	if e := r.Context().Err(); e != nil {
		return nil, e
	}
	req := r.Clone(r.Context())
	req.RemoteAddr = "127.0.0.1:1"
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, req)
	return recorder.Result(), nil
}
func (t *assistanceLocalTransport) Close() {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	t.wg.Wait()
}

// A temporary terminal uses the existing execution contract with private,
// disposable state and an in-process execution endpoint. It never touches the
// normal daemon, launch agents, system services, or installed state.
func RunAssistance(parent context.Context, v Invitation) error {
	policy, e := v.AssistancePolicy.Normalize(v.Role)
	if e != nil || !policy.Temporary() {
		return errors.New("临时协助邀请无效")
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(policy.DurationSec)*time.Second)
	defer cancel()
	dir, e := os.MkdirTemp("", "magterm-assist-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(dir)
	store, e := engine.Open(dir)
	if e != nil {
		return e
	}
	defer store.Close()
	admin, e := store.AdminToken()
	if e != nil {
		return e
	}
	cwd, e := os.Getwd()
	if e != nil {
		return e
	}
	if _, e = store.AddWorkspace(engine.Admin, engine.Workspace{Name: "remote", Root: cwd, Shell: true}); e != nil {
		return e
	}
	base := "http://127.0.0.1"
	transport := &assistanceLocalTransport{handler: Server{Store: store, AdminToken: admin, BaseURL: base}.Handler()}
	defer transport.Close()
	local := &http.Client{Transport: transport, Timeout: 35 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	enrollCtx, stopEnroll := context.WithTimeout(ctx, 30*time.Second)
	e = enrollDeviceLinkPolicy(enrollCtx, dir, v.Hub, v.Name, v.Role, v.Code, policy)
	stopEnroll()
	if e != nil {
		return e
	}
	file, e := linkPath(dir, v.Name)
	if e != nil {
		return e
	}
	deadline, _ := ctx.Deadline()
	hooks := &assistanceHooks{stop: cancel, deadline: deadline, client: local}
	hooks.touch()
	fmt.Fprintln(os.Stderr, "临时协助已启动；等待网关确认连接，Ctrl+C 停止。")
	var current DeviceLink
	var stopLink context.CancelFunc
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	defer func() {
		cancel()
		if stopLink != nil {
			stopLink()
		}
		hooks.wg.Wait()
		transport.Close()
		// Never claim arbitrary detached or host-owned processes were terminated.
		// Stop the tasks owned by this isolated assistance engine.
		jobs, _ := store.Jobs(engine.Admin)
		for _, j := range jobs {
			if j.Active() {
				_, _ = store.Cancel(engine.Admin, j.ID)
			}
		}
		until := time.Now().Add(6 * time.Second)
		for time.Now().Before(until) {
			jobs, _ = store.Jobs(engine.Admin)
			active := false
			for _, j := range jobs {
				if j.Active() {
					active = true
					break
				}
			}
			if !active {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		for _, j := range jobs {
			if j.Active() {
				fmt.Fprintln(os.Stderr, "任务停止结果未确认；任务可能仍在宿主中运行。")
				break
			}
		}
		// Only direct callbacks have an authenticated outbound leave endpoint.
		if current.Enrolled && !strings.HasPrefix(current.Hub, relayBundlePrefix) {
			leave, done := context.WithTimeout(context.Background(), 3*time.Second)
			_, _ = linkPOST(leave, linkClient(3*time.Second), current.Hub+deviceLinkPrefix+current.Name+"/leave", current.Secret, nil, nil)
			done()
		}
		_ = os.Remove(filepath.Join(dir, "device-links", v.Name+".json"))
		fmt.Fprintln(os.Stderr, "临时协助已结束；本地临时连接状态已清理。")
	}()
	for {
		link, e := readDeviceLink(file)
		if e != nil {
			return e
		}
		if link != current {
			if stopLink != nil {
				stopLink()
				hooks.wg.Wait()
			}
			current = link
			c, stop := context.WithCancel(ctx)
			stopLink = stop
			runDeviceLinkHooks(c, link, dir, base, admin, hooks)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if time.Now().UnixMilli()-hooks.last.Load() > engine.AssistanceSilence.Milliseconds() {
				return errors.New("协助通道长时间失联，已停止")
			}
		}
	}
}

// Only the authenticated controller can send a lease heartbeat to its own
// temporary relay endpoint. Expiry and silence are enforced on both ends.
func RunAssistanceHeartbeat(ctx context.Context, store *engine.Store) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		peers, e := store.RelayAssistancePeers()
		if e != nil {
			continue
		}
		var wg sync.WaitGroup
		limit := make(chan struct{}, 8)
		for _, p := range peers {
			select {
			case <-ctx.Done():
				wg.Wait()
				return
			case limit <- struct{}{}:
			}
			wg.Add(1)
			go func(p engine.AssistancePeer) {
				defer wg.Done()
				defer func() { <-limit }()
				v, e := store.RelayDevice(p.Name)
				if e != nil || v.Binding != p.Binding {
					return
				}
				c, stop := context.WithTimeout(ctx, 3*time.Second)
				defer stop()
				res, e := v.Exchange(c, engine.CallbackRequest{ID: "assist-alive", Method: "ASSIST", Path: "/alive"})
				if e == nil && res.Status == 200 {
					store.TouchAssistance(p.Name, p.Binding)
				}
			}(p)
		}
		wg.Wait()
	}
}
