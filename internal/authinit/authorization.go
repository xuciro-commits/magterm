// Package authinit implements local, bounded, opt-in authorization requests.
// The daemon, not the installer shell, checks and requests OS permissions.
package authinit

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	ItemWait          = 60 * time.Second
	pollInterval      = 400 * time.Millisecond
	startupWatchLimit = 3 * time.Minute
	snapshotCacheTTL  = 3 * time.Second
)

type Item struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	State      string `json:"state"`
	Required   bool   `json:"required"`
	CanRequest bool   `json:"can_request"`
	Detail     string `json:"detail,omitempty"`
	LastResult string `json:"last_result,omitempty"`
}

type Status struct {
	Platform  string `json:"platform"`
	State     string `json:"state"`
	Items     []Item `json:"items"`
	RequestID string `json:"request_id,omitempty"`
	Current   string `json:"current,omitempty"`
}

type request struct {
	ID      string
	Item    string
	Created int64
}

type receipt struct {
	ID      string
	Current string
	Results map[string]string
	Done    bool
	Items   []Item
}

type actionSignal struct {
	ID     string
	Item   string
	Action string // "skip" or "confirm"
}

var (
	wakeMu    sync.Mutex
	wakeChans = map[string]chan struct{}{}

	snapMu    sync.Mutex
	snapCache = map[string]cachedSnapshot{}
)

type cachedSnapshot struct {
	at     time.Time
	status Status
}

func cleanDirKey(dir string) string { return filepath.Clean(dir) }

func wakeChanFor(dir string) chan struct{} {
	key := cleanDirKey(dir)
	wakeMu.Lock()
	defer wakeMu.Unlock()
	ch := wakeChans[key]
	if ch == nil {
		ch = make(chan struct{}, 1)
		wakeChans[key] = ch
	}
	return ch
}

// Wake notifies an in-process daemon watcher without requiring steady-state disk polling.
func Wake(dir string) {
	if dir == "" {
		return
	}
	invalidateSnapshot(dir)
	ch := wakeChanFor(dir)
	select {
	case ch <- struct{}{}:
	default:
	}
}

func invalidateSnapshot(dir string) {
	if dir == "" {
		return
	}
	snapMu.Lock()
	delete(snapCache, cleanDirKey(dir))
	snapMu.Unlock()
}

func cloneStatus(st Status) *Status {
	cp := st
	if len(st.Items) > 0 {
		cp.Items = append([]Item(nil), st.Items...)
	}
	return &cp
}

func requestPath(dir string) string { return filepath.Join(dir, "run", "authorization.request") }
func receiptPath(dir string) string { return filepath.Join(dir, "run", "authorization.receipt") }
func skipPath(dir string) string    { return filepath.Join(dir, "run", "authorization.skip") }

func atomicJSON(path string, v any) error {
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".authinit-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(b); e != nil {
		_ = f.Close()
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	return os.Rename(f.Name(), path)
}

func readJSON(path string, v any) error {
	st, e := os.Lstat(path)
	if e != nil {
		return e
	}
	if !st.Mode().IsRegular() || st.Size() > 16384 {
		return errors.New("invalid authorization state file")
	}
	b, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	return json.Unmarshal(b, v)
}

func Find(items []Item, id string) (Item, bool) {
	for _, it := range items {
		if it.ID == id {
			return it, true
		}
	}
	return Item{}, false
}

// Queue only allows enumerated permission items; it never takes a command,
// path, URL or credential. O_EXCL prevents concurrent/replayed dialogs.
func Queue(dir, item string) (string, error) {
	if item != "all" {
		it, ok := Find(probe(), item)
		if !ok || !it.CanRequest {
			return "", errors.New("当前平台或桌面会话不支持申请该权限")
		}
	}
	return enqueue(dir, item)
}

func enqueue(dir, item string) (string, error) {
	if e := os.MkdirAll(filepath.Join(dir, "run"), 0700); e != nil {
		return "", e
	}
	var id [16]byte
	if _, e := rand.Read(id[:]); e != nil {
		return "", e
	}
	req := request{hex.EncodeToString(id[:]), item, time.Now().Unix()}
	f, e := os.OpenFile(requestPath(dir), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if os.IsExist(e) {
		return "", errors.New("已有授权申请正在处理，请勿重复申请")
	}
	if e != nil {
		return "", e
	}
	e = json.NewEncoder(f).Encode(req)
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		_ = os.Remove(requestPath(dir))
		return "", e
	}
	Wake(dir)
	return req.ID, nil
}

// Runtime snapshots are read-only and never display a permission prompt.
func Snapshot(dir string) *Status {
	return snapshotWithProbe(dir, probe, true)
}

func snapshotWithProbe(dir string, probeFn checker, allowCache bool) *Status {
	key := cleanDirKey(dir)
	if allowCache && dir != "" {
		snapMu.Lock()
		if hit, ok := snapCache[key]; ok && time.Since(hit.at) < snapshotCacheTTL && hit.status.State != "requesting" {
			cp := cloneStatus(hit.status)
			snapMu.Unlock()
			return cp
		}
		snapMu.Unlock()
	}

	items := probeFn()
	st := Status{Platform: runtime.GOOS, State: "unknown", Items: items}
	var rec receipt
	_ = readJSON(receiptPath(dir), &rec)
	var req request
	age := time.Since(time.Unix(req.Created, 0))
	pending := false
	if readJSON(requestPath(dir), &req) == nil {
		age = time.Since(time.Unix(req.Created, 0))
		pending = age < 4*time.Minute && age >= -time.Minute
	}
	if pending {
		st.RequestID = req.ID
		if rec.ID == req.ID {
			st.Current = rec.Current
		}
	}
	required, ready, pendingRestart := 0, 0, 0
	for i := range st.Items {
		it := &st.Items[i]
		it.LastResult = rec.Results[it.ID]
		if it.State == "granted" && it.LastResult == "selfcheck_failed" {
			it.State = "not_verified"
		} else if it.State != "granted" && it.LastResult == "pending_restart" {
			it.State = "pending_restart"
		}
		if pending && rec.ID == req.ID && rec.Current == it.ID {
			it.LastResult = "requesting"
		}
		if it.Required {
			required++
			switch it.State {
			case "granted":
				ready++
			case "pending_restart":
				pendingRestart++
			}
		}
	}
	switch {
	case required == 0:
		st.State = "not_applicable"
	case required == ready:
		st.State = "ready"
	case pendingRestart > 0 && ready+pendingRestart == required:
		st.State = "pending_restart"
	default:
		st.State = "partial"
	}
	if pending {
		st.State = "requesting"
	}
	if allowCache && dir != "" && !pending {
		snapMu.Lock()
		snapCache[key] = cachedSnapshot{at: time.Now(), status: *cloneStatus(st)}
		snapMu.Unlock()
	}
	return cloneStatus(st)
}

type checker func() []Item
type policy struct{ wait, poll time.Duration }

// process never trusts clicking Allow blindly: it rechecks actual permission.
// If the user explicitly confirms toggling an OS switch whose preflight
// requires daemon restart to take effect, it records pending_restart rather
// than stalling 60s into a misleading timeout.
func process(ctx context.Context, dir string, req request, check checker, verify func(Item) bool, p policy, launch func(string, chan<- error) bool) {
	invalidateSnapshot(dir)
	rec := receipt{ID: req.ID, Results: map[string]string{}}
	var previous receipt
	if readJSON(receiptPath(dir), &previous) == nil {
		for k, v := range previous.Results {
			if v != "requesting" {
				rec.Results[k] = v
			}
		}
	}

	if e := atomicJSON(receiptPath(dir), rec); e != nil {
		_ = os.Remove(requestPath(dir))
		return
	}
	defer func() {
		rec.Current = ""
		rec.Done = true
		rec.Items = check()
		for i := range rec.Items {
			id := rec.Items[i].ID
			if rec.Results[id] == "selfcheck_failed" && rec.Items[i].State == "granted" {
				rec.Items[i].State = "not_verified"
			} else if rec.Results[id] == "pending_restart" && rec.Items[i].State != "granted" {
				rec.Items[i].State = "pending_restart"
			} else if rec.Items[i].State == "granted" && rec.Results[id] == "pending_restart" {
				rec.Results[id] = "verified"
			}
		}
		_ = os.Remove(skipPath(dir))
		_ = os.Remove(requestPath(dir))
		_ = atomicJSON(receiptPath(dir), rec)
		invalidateSnapshot(dir)
	}()
	for _, it := range check() {
		if req.Item != "all" && req.Item != it.ID {
			continue
		}
		if req.Item == "all" && !it.Required {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if it.State == "granted" {
			if verify(it) {
				rec.Results[it.ID] = "verified"
			} else {
				rec.Results[it.ID] = "selfcheck_failed"
			}
			continue
		}
		if !it.CanRequest {
			rec.Results[it.ID] = "unsupported"
			continue
		}
		rec.Current = it.ID
		rec.Results[it.ID] = "requesting"
		if e := atomicJSON(receiptPath(dir), rec); e != nil {
			return
		}
		invalidateSnapshot(dir)
		done := make(chan error, 1)
		if !launch(it.ID, done) {
			rec.Results[it.ID] = "previous_prompt_pending"
			rec.Current = ""
			_ = atomicJSON(receiptPath(dir), rec)
			continue
		}
		deadline := time.NewTimer(p.wait)
		tick := time.NewTicker(p.poll)
		result := "timeout"
	loop:
		for {
			select {
			case <-ctx.Done():
				result = "interrupted"
				break loop
			case <-deadline.C:
				break loop
			case e := <-done:
				if e != nil {
					result = "request_failed"
					break loop
				}
				// A successful request means the system UI was opened, not granted.
				done = nil
			case <-tick.C:
				var sig actionSignal
				if readJSON(skipPath(dir), &sig) == nil && sig.ID == req.ID && sig.Item == it.ID {
					_ = os.Remove(skipPath(dir))
					if sig.Action == "confirm" {
						if cur, ok := Find(check(), it.ID); ok && cur.State == "granted" {
							result = "verified"
						} else {
							result = "pending_restart"
						}
					} else {
						result = "skipped"
					}
					break loop
				}
				cur, ok := Find(check(), it.ID)
				if ok && cur.State == "granted" {
					result = "verified"
					break loop
				}
			}
		}
		tick.Stop()
		deadline.Stop()
		if cur, ok := Find(check(), it.ID); ok && cur.State == "granted" {
			if verify(cur) {
				result = "verified"
			} else {
				result = "selfcheck_failed"
			}
		}
		rec.Results[it.ID] = result
		rec.Current = ""
		_ = atomicJSON(receiptPath(dir), rec)
		invalidateSnapshot(dir)
	}
}

var daemonGuards sync.Map

// Run belongs to the actual installed daemon. It watches disk requests only
// during the brief post-boot installation window, then retires its ticker to
// zero idle wakeups and responds purely to explicit in-process Wake notifications.
func Run(ctx context.Context, dir string) {
	runWithDeps(ctx, dir, startupWatchLimit, time.Second, policy{ItemWait, pollInterval}, probe, verifyItem, requestPermission)
}

func runWithDeps(
	ctx context.Context,
	dir string,
	bootWindow, bootPoll time.Duration,
	p policy,
	check checker,
	verify func(Item) bool,
	reqPerm func(string) error,
) {
	if dir == "" {
		return
	}
	key := cleanDirKey(dir)
	if _, loaded := daemonGuards.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	defer daemonGuards.Delete(key)

	wakeCh := wakeChanFor(dir)
	bootDeadline := time.Now().Add(bootWindow)
	startupTick := time.NewTicker(bootPoll)
	defer func() {
		if startupTick != nil {
			startupTick.Stop()
		}
	}()
	startupC := startupTick.C

	var mu sync.Mutex
	active := map[string]bool{}
	launch := func(item string, out chan<- error) bool {
		mu.Lock()
		if active[item] {
			mu.Unlock()
			return false
		}
		active[item] = true
		mu.Unlock()
		go func() {
			e := reqPerm(item)
			mu.Lock()
			delete(active, item)
			mu.Unlock()
			out <- e
		}()
		return true
	}

	step := func() {
		var req request
		if readJSON(requestPath(dir), &req) == nil {
			age := time.Since(time.Unix(req.Created, 0))
			if age > 4*time.Minute || age < -time.Minute || len(req.ID) != 32 || req.Item == "" {
				_ = os.Remove(requestPath(dir))
			} else {
				var previous receipt
				if readJSON(receiptPath(dir), &previous) == nil && previous.ID == req.ID {
					// Do not replay a consumed request after restart, even if the user never answered.
					_ = os.Remove(skipPath(dir))
					_ = os.Remove(requestPath(dir))
					if !previous.Done {
						if previous.Current != "" {
							previous.Results[previous.Current] = "interrupted"
						}
						previous.Current = ""
						previous.Done = true
						previous.Items = check()
						_ = atomicJSON(receiptPath(dir), previous)
					}
					invalidateSnapshot(dir)
				} else {
					process(ctx, dir, req, check, verify, p, launch)
				}
			}
		} else if st, e := os.Lstat(requestPath(dir)); e == nil && time.Since(st.ModTime()) > 5*time.Second {
			_ = os.Remove(requestPath(dir))
		}
	}

	for {
		if ctx.Err() != nil {
			return
		}
		step()
		if startupC != nil && time.Now().After(bootDeadline) {
			startupTick.Stop()
			startupTick = nil
			startupC = nil
		}
		select {
		case <-ctx.Done():
			return
		case <-wakeCh:
		case <-startupC:
		}
	}
}

func openInteractiveInput() (io.Reader, func(), bool) {
	if st, e := os.Stdin.Stat(); e == nil && st.Mode()&os.ModeCharDevice != 0 {
		return os.Stdin, func() {}, true
	}
	return openControllingTTY()
}

// Initialize is invoked by the installer path. Even under curl|sh or irm|iex
// where stdin is a pipe, it falls back to /dev/tty or CONIN$ when a local
// controlling terminal is attached.
func Initialize(dir string) error {
	if os.Getenv("SSH_CONNECTION") != "" {
		fmt.Println("初始化授权：未检测到本地交互桌面（SSH 会话），保留命令执行能力；稍后可在「我的电脑」设备卡片申请。")
		return nil
	}
	in, cleanup, ok := openInteractiveInput()
	defer cleanup()
	return initializeWithIO(dir, in, os.Stdout, ok, probe, 10*time.Second, ItemWait)
}

func initializeWithIO(
	dir string,
	in io.Reader,
	out io.Writer,
	isInteractive bool,
	probeFn checker,
	daemonReadyWait, itemWait time.Duration,
) error {
	if !isInteractive || in == nil {
		fmt.Fprintln(out, "初始化授权：非交互安装，跳过系统弹窗；稍后可在「我的电脑」设备卡片申请。")
		return nil
	}
	items := probeFn()
	needRequired := false
	hasOptionalFDA := false
	for _, it := range items {
		if it.Required && it.CanRequest && it.State != "granted" {
			needRequired = true
		}
		if it.ID == "full_disk_access" && !it.Required && it.CanRequest && it.State != "granted" {
			hasOptionalFDA = true
		}
	}
	if !needRequired && !hasOptionalFDA {
		return nil
	}

	lines := make(chan string, 4)
	go func() {
		sc := bufio.NewScanner(in)
		for sc.Scan() {
			select {
			case lines <- strings.TrimSpace(sc.Text()):
			default:
			}
		}
	}()

	runBatch := func(target string, maxTotal time.Duration) (*receipt, bool, error) {
		id, e := enqueue(dir, target)
		if e != nil {
			return nil, false, e
		}
		fmt.Fprintln(out, "初始化授权：正在连接常驻服务（开启后按回车立即复检；输入 s 回车跳过当前项）…")
		tick := time.NewTicker(200 * time.Millisecond)
		defer tick.Stop()
		readyTimer := time.NewTimer(daemonReadyWait)
		defer readyTimer.Stop()
		readyCh := readyTimer.C
		limit := time.NewTimer(maxTotal)
		defer limit.Stop()
		seenDaemon := false
		current := ""
		for {
			select {
			case <-readyCh:
				if !seenDaemon {
					fmt.Fprintln(out, "初始化授权：常驻服务正在后台完成启动，安装已成功保留；稍后可在「我的电脑」设备卡片查看或申请授权。")
					return nil, false, nil
				}
				readyCh = nil
			case <-limit.C:
				fmt.Fprintln(out, "初始化授权等待结束；安装已保留，稍后可在「我的电脑」设备卡片查看实际状态。")
				return nil, seenDaemon, nil
			case s := <-lines:
				if current == "" {
					continue
				}
				low := strings.ToLower(s)
				if low == "s" || s == "跳过" {
					_ = atomicJSON(skipPath(dir), actionSignal{ID: id, Item: current, Action: "skip"})
				} else if low == "" || low == "y" || low == "ok" || s == "好" || s == "已完成" {
					_ = atomicJSON(skipPath(dir), actionSignal{ID: id, Item: current, Action: "confirm"})
				}
			case <-tick.C:
				var rec receipt
				if readJSON(receiptPath(dir), &rec) != nil || rec.ID != id {
					continue
				}
				if !seenDaemon {
					seenDaemon = true
					readyCh = nil
				}
				if rec.Current != current {
					current = rec.Current
					if current != "" {
						fmt.Fprintln(out, "正在申请："+permissionTitle(current)+"（点允许/开启后按回车继续，或输入 s 回车跳过）")
					}
				}
				if rec.Done {
					return &rec, true, nil
				}
			}
		}
	}

	var finalRec *receipt
	if needRequired {
		rec, daemonOK, err := runBatch("all", 2*itemWait+20*time.Second)
		if err != nil || !daemonOK {
			return err
		}
		finalRec = rec
	}

	if hasOptionalFDA {
		fmt.Fprintln(out, "可选推荐：是否顺便开启「完全磁盘访问」（方便后续远程排障与跨目录维护）？[回车打开设置 / 输入 s 回车跳过]")
		askTimer := time.NewTimer(20 * time.Second)
		wantFDA := false
		select {
		case ans := <-lines:
			low := strings.ToLower(ans)
			wantFDA = low == "" || low == "y" || low == "yes" || sIsAffirmative(ans)
		case <-askTimer.C:
		}
		askTimer.Stop()
		if wantFDA {
			if rec, _, err := runBatch("full_disk_access", itemWait+10*time.Second); err == nil && rec != nil {
				finalRec = rec
			}
		}
	}

	if finalRec != nil {
		fmt.Fprintln(out, "初始化授权结束（实际权限以常驻端自检为准）：")
		for _, it := range finalRec.Items {
			res := finalRec.Results[it.ID]
			fmt.Fprintf(out, "  %s: %s（%s）\n", it.Title, stateLabel(it.State), resultLabel(res))
		}
	}
	return nil
}

func sIsAffirmative(s string) bool {
	return s == "好" || s == "开启" || s == "是"
}

func permissionTitle(id string) string {
	switch id {
	case "accessibility":
		return "辅助功能（键鼠控制）"
	case "screen_capture":
		return "屏幕录制"
	case "full_disk_access":
		return "完全磁盘访问（可选）"
	default:
		return id
	}
}

func stateLabel(s string) string {
	switch s {
	case "granted":
		return "已授权"
	case "pending_restart":
		return "待重启生效"
	case "not_applicable":
		return "不适用"
	case "not_verified":
		return "未就绪"
	default:
		return "未验证"
	}
}

func resultLabel(s string) string {
	switch s {
	case "verified":
		return "自检通过"
	case "pending_restart":
		return "已在设置开启，常驻端重启后生效"
	case "timeout":
		return "等待超时"
	case "skipped":
		return "已跳过"
	case "selfcheck_failed":
		return "自检失败"
	case "unsupported":
		return "暂不支持申请"
	case "request_failed":
		return "申请失败"
	case "interrupted":
		return "申请中断"
	case "previous_prompt_pending":
		return "系统弹窗尚未结束"
	default:
		return "未执行自检"
	}
}
