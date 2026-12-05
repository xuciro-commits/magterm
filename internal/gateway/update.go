package gateway

import (
	"context"
	"errors"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
	"magterm/internal/update"
)

type UpdateSnapshot struct {
	LastAttempt     *update.AttemptReceipt `json:"last_attempt,omitempty"`
	Current         string                 `json:"current"`
	Latest          string                 `json:"latest,omitempty"`
	Tag             string                 `json:"tag,omitempty"`
	Name            string                 `json:"name,omitempty"`
	Notes           string                 `json:"notes,omitempty"`
	URL             string                 `json:"url,omitempty"`
	AssetName       string                 `json:"asset_name,omitempty"`
	AssetSize       int64                  `json:"asset_size,omitempty"`
	State           string                 `json:"state"`
	Step            string                 `json:"step,omitempty"`
	Done            int64                  `json:"done,omitempty"`
	Total           int64                  `json:"total,omitempty"`
	Speed           int64                  `json:"speed,omitempty"`
	Waiting         bool                   `json:"waiting,omitempty"`
	BusyJobs        int                    `json:"busy_jobs"`
	BusySessions    int                    `json:"busy_sessions"`
	SocketActivated bool                   `json:"socket_activated"`
	CanApply        bool                   `json:"can_apply"`
	CheckedAt       int64                  `json:"checked_at,omitempty"`
	Checking        bool                   `json:"checking"`
	CheckError      string                 `json:"check_error,omitempty"`
	Error           string                 `json:"error,omitempty"`
}

type UpdateManager struct {
	mu              sync.Mutex
	cfg             update.Config
	store           *engine.Store
	targetPath      string
	isAppBundle     bool
	socketActivated bool
	onRestart       func(backupPath, targetVersion string) error
	busyFunc        func() (jobs, sessions int)
	idleSettle      time.Duration
	pollInterval    time.Duration
	checkInterval   time.Duration

	state       string
	etag        string
	release     *update.Release
	stagedPath  string
	stagedVer   string
	progress    update.Progress
	waiting     bool
	waitCancel  context.CancelFunc
	checkedAt   int64
	checkFlight chan struct{}
	checkFresh  bool
	checkErr    string
	errMsg      string
}

func NewUpdateManager(store *engine.Store, cfg update.Config, targetPath string, isAppBundle, socketActivated bool, onRestart func(backupPath, targetVersion string) error) *UpdateManager {
	if cfg.CurrentVersion == "" {
		cfg.CurrentVersion = engine.Version
	}
	if cfg.WorkDir == "" && store != nil {
		cfg.WorkDir = store.Dir
	}
	m := &UpdateManager{
		cfg:             cfg,
		store:           store,
		targetPath:      targetPath,
		isAppBundle:     isAppBundle,
		socketActivated: socketActivated,
		onRestart:       onRestart,
		idleSettle:      5 * time.Second,
		pollInterval:    time.Second,
		checkInterval:   6 * time.Hour,
		state:           "idle",
	}
	m.busyFunc = m.defaultBusyCounts
	if r, e := update.ReadAttempt(cfg.WorkDir); e == nil && r.Target != "" && update.Newer(r.Target, cfg.CurrentVersion) {
		if r.Outcome == "failed" || r.Outcome == "rolled_back" || r.Outcome == "rollback_failed" {
			m.state = "error"
			m.errMsg = r.Reason
		} else if r.Outcome == "pending" {
			m.state = "error"
			m.errMsg = "上次升级结果尚未确认，请检查升级现场记录"
		}
	}
	return m
}

func (m *UpdateManager) defaultBusyCounts() (int, int) {
	if m.store == nil {
		return 0, 0
	}
	jobs, sessions, e := m.store.ActiveTaskCounts(engine.Admin)
	if e != nil {
		return 1, 1
	}
	return jobs, sessions
}

func (m *UpdateManager) Start(ctx context.Context) {
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(15 * time.Second):
		}
		_, _ = m.Check(ctx)
		ticker := time.NewTicker(m.checkInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = m.Check(ctx)
			}
		}
	}()
}

func (m *UpdateManager) Snapshot() UpdateSnapshot {
	busyJobs, busySessions := 0, 0
	if m.busyFunc != nil {
		busyJobs, busySessions = m.busyFunc()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshotLocked(busyJobs, busySessions)
}

func (m *UpdateManager) snapshotLocked(busyJobs, busySessions int) UpdateSnapshot {
	snap := UpdateSnapshot{
		Current:         update.NormalizeVersion(m.cfg.CurrentVersion),
		State:           m.state,
		Step:            m.progress.Step,
		Done:            m.progress.Done,
		Total:           m.progress.Total,
		Speed:           m.progress.Speed,
		Waiting:         m.waiting,
		BusyJobs:        busyJobs,
		BusySessions:    busySessions,
		SocketActivated: m.socketActivated,
		CanApply:        m.targetPath != "" && m.onRestart != nil,
		CheckedAt:       m.checkedAt,
		Checking:        m.checkFlight != nil,
		CheckError:      m.checkErr,
		Error:           m.errMsg,
	}
	if r, e := update.ReadAttempt(m.cfg.WorkDir); e == nil {
		snap.LastAttempt = &r
		if m.release != nil && r.Target == m.release.Version && r.Outcome != "succeeded" && (snap.State == "found" || snap.State == "idle") && update.Newer(r.Target, snap.Current) {
			snap.State = "error"
			snap.Error = r.Reason
			if snap.Error == "" {
				snap.Error = "上次升级结果未确认"
			}
		}
	}
	if m.release != nil {
		snap.Latest = m.release.Version
		snap.Tag = m.release.Tag
		snap.Name = m.release.Name
		snap.Notes = m.release.Notes
		snap.URL = m.release.URL
		if a, ok := update.SelectAsset(m.release, runtime.GOOS, runtime.GOARCH, m.isAppBundle); ok {
			snap.AssetName = a.Name
			snap.AssetSize = a.Size
		}
	}
	return snap
}

func (m *UpdateManager) Check(ctx context.Context) (UpdateSnapshot, error) {
	return m.check(ctx, false)
}
func (m *UpdateManager) CheckFresh(ctx context.Context) (UpdateSnapshot, error) {
	return m.check(ctx, true)
}
func (m *UpdateManager) check(ctx context.Context, fresh bool) (UpdateSnapshot, error) {
	m.mu.Lock()
	if flight := m.checkFlight; flight != nil {
		alreadyFresh := m.checkFresh
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return m.Snapshot(), ctx.Err()
		case <-flight:
		}
		if fresh && !alreadyFresh {
			return m.check(ctx, true)
		}
		snap := m.Snapshot()
		if snap.CheckError != "" {
			return snap, errors.New(snap.CheckError)
		}
		return snap, nil
	}
	if m.state == "downloading" || m.state == "verifying" || m.state == "waiting" || m.state == "restarting" {
		m.mu.Unlock()
		return m.Snapshot(), nil
	}
	flight := make(chan struct{})
	m.checkFlight = flight
	m.checkFresh = fresh
	etag := m.etag
	m.checkErr = ""
	m.mu.Unlock()

	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var rel *update.Release
	var newETag string
	var notMod bool
	var err error
	if fresh {
		rel, newETag, notMod, err = update.CheckLatestFresh(cctx, m.cfg)
	} else {
		rel, newETag, notMod, err = update.CheckLatest(cctx, m.cfg, etag)
	}
	m.mu.Lock()
	m.checkedAt = time.Now().UnixMilli()
	if err != nil {
		m.checkErr = err.Error()
	} else if m.state != "downloading" && m.state != "verifying" && m.state != "waiting" && m.state != "restarting" {
		m.etag = newETag
		if !notMod && rel != nil {
			previous := m.release
			m.release = rel
			if update.Newer(rel.Version, m.cfg.CurrentVersion) {
				if previous == nil || previous.Version != rel.Version {
					m.stagedPath = ""
					m.stagedVer = ""
					m.errMsg = ""
					m.state = "found"
					if r, e := update.ReadAttempt(m.cfg.WorkDir); e == nil && r.Target == rel.Version && r.Outcome != "succeeded" {
						m.state = "error"
						m.errMsg = r.Reason
						if m.errMsg == "" {
							m.errMsg = "上次升级结果尚未确认"
						}
					}
				} else if m.state == "idle" || m.state == "checking" {
					m.state = "found"
				}
			} else {
				m.state = "idle"
				m.waiting = false
				m.errMsg = ""
			}
		}
	}
	m.checkFlight = nil
	m.checkFresh = false
	close(flight)
	m.mu.Unlock()
	return m.Snapshot(), err
}

func (m *UpdateManager) Apply(when string) (UpdateSnapshot, error) {
	when = strings.ToLower(strings.TrimSpace(when))
	if when == "" {
		when = "idle"
	}
	if when != "idle" && when != "now" {
		return UpdateSnapshot{}, errors.New("when 仅支持 idle 或 now")
	}

	m.mu.Lock()
	if m.targetPath == "" || m.onRestart == nil {
		m.mu.Unlock()
		return UpdateSnapshot{}, errors.New("当前运行形态不支持在线自动替换，请手动下载更新")
	}
	if m.release == nil || !update.Newer(m.release.Version, m.cfg.CurrentVersion) {
		m.mu.Unlock()
		return UpdateSnapshot{}, errors.New("当前已是最新版本，无需升级")
	}
	if m.state == "restarting" {
		m.mu.Unlock()
		return m.Snapshot(), nil
	}
	if m.state == "downloading" || m.state == "verifying" {
		m.mu.Unlock()
		return m.Snapshot(), nil
	}
	if m.state == "waiting" && when == "now" {
		if m.waitCancel != nil {
			m.waitCancel()
			m.waitCancel = nil
		}
		staged := m.stagedPath
		m.waiting = false
		m.mu.Unlock()
		go m.swapAndRestart(staged)
		return m.Snapshot(), nil
	}
	if m.stagedPath != "" && m.stagedVer == m.release.Version {
		if _, err := os.Stat(m.stagedPath); err == nil {
			staged := m.stagedPath
			m.errMsg = ""
			m.mu.Unlock()
			go m.scheduleSwitch(staged, when)
			return m.Snapshot(), nil
		}
	}

	rel := *m.release
	m.state = "downloading"
	m.errMsg = ""
	m.waiting = false
	m.progress = update.Progress{Step: "downloading"}
	m.mu.Unlock()

	go m.downloadThenSwitch(&rel, when)
	return m.Snapshot(), nil
}

func (m *UpdateManager) downloadThenSwitch(rel *update.Release, when string) {
	r := update.AttemptReceipt{From: update.NormalizeVersion(m.cfg.CurrentVersion), Target: rel.Version, Phase: "download", Outcome: "pending"}
	lastPhase := ""
	if e := update.WriteAttempt(m.cfg.WorkDir, r); e != nil {
		m.mu.Lock()
		m.state = "error"
		m.errMsg = "无法保存升级记录，未开始下载"
		m.mu.Unlock()
		return
	}
	staged, err := update.DownloadAndVerify(context.Background(), m.cfg, rel, m.isAppBundle, func(p update.Progress) {
		m.mu.Lock()
		m.progress = p
		if p.Step == "verifying" || p.Step == "unpacking" || p.Step == "preflight" {
			m.state = "verifying"
		} else {
			m.state = "downloading"
		}
		m.mu.Unlock()
		if p.Step != lastPhase {
			lastPhase = p.Step
			r.Phase = p.Step
			_ = update.WriteAttempt(m.cfg.WorkDir, r)
		}
	})
	if err != nil {
		m.mu.Lock()
		m.state = "error"
		m.errMsg = err.Error()
		m.waiting = false
		phase := m.progress.Step
		m.mu.Unlock()
		r.Phase = phase
		r.Outcome = "failed"
		r.Reason = "下载、校验或预检失败，请查服务诊断"
		if strings.Contains(err.Error(), "签名身份不一致") {
			r.Reason = "发布包与当前应用签名身份不一致；需要一次手动安装迁移，可能需要重新授权辅助功能"
		}
		_ = update.WriteAttempt(m.cfg.WorkDir, r)
		return
	}
	m.mu.Lock()
	m.stagedPath = staged
	m.stagedVer = rel.Version
	m.state = "ready"
	m.mu.Unlock()

	m.scheduleSwitch(staged, when)
}

func (m *UpdateManager) scheduleSwitch(staged, when string) {
	if when == "now" {
		m.swapAndRestart(staged)
		return
	}
	jobs, sessions := 0, 0
	if m.busyFunc != nil {
		jobs, sessions = m.busyFunc()
	}
	if jobs == 0 && sessions == 0 {
		m.swapAndRestart(staged)
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	if m.waitCancel != nil {
		m.waitCancel()
	}
	m.waitCancel = cancel
	m.state = "waiting"
	m.waiting = true
	m.mu.Unlock()

	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()
	var idleSince time.Time
	deadline := time.Now().Add(time.Hour)

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			j, s := 0, 0
			if m.busyFunc != nil {
				j, s = m.busyFunc()
			}
			if j == 0 && s == 0 {
				if idleSince.IsZero() {
					idleSince = now
				}
				if now.Sub(idleSince) >= m.idleSettle {
					m.mu.Lock()
					m.waiting = false
					m.waitCancel = nil
					m.mu.Unlock()
					m.swapAndRestart(staged)
					return
				}
			} else {
				idleSince = time.Time{}
			}
			if now.After(deadline) {
				m.mu.Lock()
				m.waiting = false
				m.waitCancel = nil
				m.state = "ready"
				m.errMsg = "活跃任务持续超过 1 小时，已暂停自动切换；空闲后可点击立即升级"
				m.mu.Unlock()
				return
			}
		}
	}
}

func (m *UpdateManager) swapAndRestart(staged string) {
	m.mu.Lock()
	if m.state == "restarting" {
		m.mu.Unlock()
		return
	}
	m.state = "restarting"
	m.progress = update.Progress{Step: "swapping"}
	m.waiting = false
	m.errMsg = ""
	m.mu.Unlock()

	m.mu.Lock()
	targetVer := m.stagedVer
	m.mu.Unlock()
	r := update.AttemptReceipt{From: update.NormalizeVersion(m.cfg.CurrentVersion), Target: targetVer, Phase: "swap", Outcome: "pending"}
	if e := update.WriteAttempt(m.cfg.WorkDir, r); e != nil {
		m.mu.Lock()
		m.state = "error"
		m.errMsg = "无法保存升级现场，未替换应用"
		m.mu.Unlock()
		return
	}
	bak, err := update.SwapAtomic(staged, m.targetPath)
	if err != nil {
		r.Outcome = "failed"
		r.Reason = "安装包替换失败"
		_ = update.WriteAttempt(m.cfg.WorkDir, r)
		m.mu.Lock()
		m.state = "error"
		m.errMsg = err.Error()
		m.mu.Unlock()
		return
	}
	r.Phase = "restart"
	if err := update.WriteAttempt(m.cfg.WorkDir, r); err != nil {
		_ = update.Rollback(bak, m.targetPath)
		m.mu.Lock()
		m.state = "error"
		m.errMsg = "无法保存切换记录，已停止升级"
		m.mu.Unlock()
		return
	}
	if err := m.onRestart(bak, targetVer); err != nil {
		r.Outcome = "rolled_back"
		r.Reason = "启动切换助手失败，已回滚"
		if e := update.Rollback(bak, m.targetPath); e != nil {
			r.Outcome = "rollback_failed"
			r.Reason = "启动切换助手失败，且回滚失败"
		}
		_ = update.WriteAttempt(m.cfg.WorkDir, r)
		m.mu.Lock()
		m.state = "error"
		m.errMsg = r.Reason + ": " + err.Error()
		m.mu.Unlock()
		return
	}
}

func (m *UpdateManager) Storage(apply bool) (update.StorageReport, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if apply {
		switch m.state {
		case "downloading", "verifying", "waiting", "restarting":
			return update.StorageReport{}, errors.New("更新进行中，暂不能清理安装包")
		}
		if !update.CanPrune(m.cfg.WorkDir, m.targetPath) {
			return update.StorageReport{}, errors.New("安装目标位于更新缓存内，拒绝清理")
		}
	}
	report, e := update.InspectStorage(m.cfg.WorkDir, m.cfg.CurrentVersion, m.stagedVer, apply, time.Now())
	if apply && m.store != nil {
		action := "storage.prune_updates"
		if e != nil {
			action += ".failed"
		}
		if aErr := m.store.Audit("admin", action, strings.Join(report.Removed, ",")); aErr != nil {
			e = errors.Join(e, aErr)
		}
	}
	return report, e
}

func (s Server) registerUpdateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/storage", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.IsOwner() {
			fail(w, engine.ErrDenied)
			return
		}
		var report update.StorageReport
		var e error
		if s.Updater != nil {
			report, e = s.Updater.Storage(false)
		} else {
			report, e = update.InspectStorage(s.Store.Dir, engine.Version, "", false, time.Now())
		}
		respond(w, report, e)
	}))
	mux.HandleFunc("POST /api/v1/storage/prune-updates", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.IsOwner() {
			fail(w, engine.ErrDenied)
			return
		}
		var req struct {
			Apply bool `json:"apply"`
		}
		if e := decode(w, r, &req); e != nil {
			fail(w, e)
			return
		}
		if s.Updater == nil {
			fail(w, errors.New("当前实例没有更新管理器"))
			return
		}
		report, e := s.Updater.Storage(req.Apply)
		if e != nil {
			write(w, 409, map[string]any{"error": e.Error(), "report": report})
			return
		}
		write(w, 200, report)
	}))

	mux.HandleFunc("GET /api/v1/update/diagnostics", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		rows, e := update.ReadAttemptHistory(s.Store.Dir)
		respond(w, rows, e)
	}))
	mux.HandleFunc("GET /api/v1/update", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		if s.Updater == nil {
			write(w, 200, UpdateSnapshot{Current: update.NormalizeVersion(engine.Version), State: "idle"})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		write(w, 200, s.Updater.Snapshot())
	}))
	mux.HandleFunc("POST /api/v1/update/check", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		if s.Updater == nil {
			write(w, 200, UpdateSnapshot{Current: update.NormalizeVersion(engine.Version), State: "idle"})
			return
		}
		var req struct {
			Fresh *bool `json:"fresh,omitempty"`
		}
		if r.ContentLength != 0 {
			if err := decode(w, r, &req); err != nil {
				fail(w, err)
				return
			}
		}
		var snap UpdateSnapshot
		if req.Fresh == nil || *req.Fresh {
			snap, _ = s.Updater.CheckFresh(r.Context())
		} else {
			snap, _ = s.Updater.Check(r.Context())
		}
		w.Header().Set("Cache-Control", "no-store")
		write(w, 200, snap)
	}))
	mux.HandleFunc("POST /api/v1/update/apply", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		if s.Updater == nil {
			fail(w, errors.New("当前实例未启用在线升级"))
			return
		}
		var req struct {
			When string `json:"when"`
		}
		if r.ContentLength > 0 {
			if err := decode(w, r, &req); err != nil {
				fail(w, err)
				return
			}
		}
		snap, err := s.Updater.Apply(req.When)
		respond(w, snap, err)
	}))
}
