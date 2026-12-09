package engine

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	MemoMaxTitleRunes       = 200
	MemoMaxBodyRunes        = 4000
	MemoMaxWhenHintRunes    = 120
	MemoMaxCwdRunes         = 512
	MemoMaxResolutionRunes  = 500
	MemoActorPerMinuteLimit = 20
	MemoHardCap             = 5000
)

var ErrMemoRateLimited = errors.New("备忘提交过于频繁，请稍后再试")

type Memo struct {
	Seq            int64     `json:"seq"`
	ID             string    `json:"id"`
	Kind           string    `json:"kind"`
	Status         string    `json:"status"`
	Title          string    `json:"title"`
	Body           string    `json:"body,omitempty"`
	WhenHint       string    `json:"when_hint,omitempty"`
	Workspace      string    `json:"workspace,omitempty"`
	Node           string    `json:"node,omitempty"`
	Cwd            string    `json:"cwd,omitempty"`
	AuthorKind     string    `json:"author_kind"`
	AuthorActor    string    `json:"author_actor"`
	SourceWorker   string    `json:"source_worker,omitempty"`
	UpdatedByActor string    `json:"updated_by_actor,omitempty"`
	Resolution     string    `json:"resolution,omitempty"`
	Redacted       bool      `json:"redacted,omitempty"`
	BodyOmitted    bool      `json:"body_omitted,omitempty"`
	BodyBytes      int       `json:"body_bytes,omitempty"`
	CreatedAt      int64     `json:"created_at"`
	UpdatedAt      int64     `json:"updated_at"`
	ClosedAt       int64     `json:"closed_at,omitempty"`
	Issue          IssueMeta `json:"issue"`
}

type MemoAddInput struct {
	RequestID            string
	Identity             CollabReadOnlyIdentityInput
	AuthorSource         string
	Labels               []string
	ReviewState          string
	CandidateFingerprint string
	Kind                 string
	Title                string
	Body                 string
	WhenHint             string
	Workspace            string
	Node                 string
	Cwd                  string
}

type MemoUpdateInput struct {
	Status     *string `json:"status,omitempty"`
	Kind       *string `json:"kind,omitempty"`
	Title      *string `json:"title,omitempty"`
	Body       *string `json:"body,omitempty"`
	WhenHint   *string `json:"when_hint,omitempty"`
	Workspace  *string `json:"workspace,omitempty"`
	Node       *string `json:"node,omitempty"`
	Cwd        *string `json:"cwd,omitempty"`
	Resolution *string `json:"resolution,omitempty"`
}

type MemoListFilter struct {
	Status      string
	Kind        string
	Workspace   string
	Node        string
	Query       string
	Limit       int
	BeforeSeq   int64
	Label       string
	Assignee    string
	ReviewState string
	IssueBrief  bool
}

type MemoListResult struct {
	Items         []Memo         `json:"items"`
	Counts        map[string]int `json:"counts"`
	HasMore       bool           `json:"has_more,omitempty"`
	NextBeforeSeq int64          `json:"next_before_seq,omitempty"`
}

func (s *Store) ensureMemoTable() error {
	_, err := s.DB.Exec(`CREATE TABLE IF NOT EXISTS memos (
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		id TEXT NOT NULL UNIQUE,
		send_key TEXT NOT NULL DEFAULT '',
		send_fingerprint TEXT NOT NULL DEFAULT '',
		kind TEXT NOT NULL DEFAULT 'followup',
		status TEXT NOT NULL DEFAULT 'open',
		title TEXT NOT NULL,
		body TEXT NOT NULL DEFAULT '',
		when_hint TEXT NOT NULL DEFAULT '',
		workspace TEXT NOT NULL DEFAULT '',
		node TEXT NOT NULL DEFAULT '',
		cwd TEXT NOT NULL DEFAULT '',
		author_kind TEXT NOT NULL,
		author_actor TEXT NOT NULL,
		source_worker TEXT NOT NULL DEFAULT '',
		updated_by_actor TEXT NOT NULL DEFAULT '',
		resolution TEXT NOT NULL DEFAULT '',
		redacted INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		closed_at INTEGER NOT NULL DEFAULT 0,
 issue_meta TEXT NOT NULL DEFAULT '{}'
	);
	CREATE UNIQUE INDEX IF NOT EXISTS memos_send_key ON memos(send_key) WHERE send_key <> '';
	CREATE INDEX IF NOT EXISTS memos_status_seq ON memos(status, seq DESC);
	CREATE INDEX IF NOT EXISTS memos_ws_node_seq ON memos(workspace, node, seq DESC);
 CREATE TABLE IF NOT EXISTS issue_events (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  issue_id TEXT NOT NULL REFERENCES memos(id) ON DELETE CASCADE,
  actor TEXT NOT NULL,
  action TEXT NOT NULL,
  body TEXT NOT NULL DEFAULT '',
  at INTEGER NOT NULL
 );
 CREATE INDEX IF NOT EXISTS issue_events_issue_seq ON issue_events(issue_id,seq DESC);`)
	if err != nil {
		return err
	}
	// Additive migration: existing IDs, descriptions, status and AX links stay intact.
	rows, err := s.DB.Query("PRAGMA table_info(memos)")
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var cid, nn, pk int
		var name, typ string
		var def any
		if err = rows.Scan(&cid, &name, &typ, &nn, &def, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == "issue_meta" {
			found = true
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if !found {
		_, err = s.DB.Exec("ALTER TABLE memos ADD COLUMN issue_meta TEXT NOT NULL DEFAULT '{}'")
	}
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(`CREATE INDEX IF NOT EXISTS memos_assigned_open_seq ON memos(json_extract(issue_meta,'$.assignee'),seq) WHERE status IN ('open','triaged') AND COALESCE(json_extract(issue_meta,'$.fix_commit'),'')=''`)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS memos_cand_fp_ws ON memos(workspace, json_extract(issue_meta,'$.candidate_fingerprint')) WHERE COALESCE(json_extract(issue_meta,'$.candidate_fingerprint'),'') <> ''`)
	if err != nil {
		return err
	}
	return s.ensurePrecipitatedAssetsTable()
}

func normalizeMemoKind(raw string) (string, error) {
	k := strings.ToLower(strings.TrimSpace(raw))
	switch k {
	case "":
		return "followup", nil
	case "idea", "ops", "followup", "bug", "research":
		return k, nil
	default:
		return "", WithEffect(fmt.Errorf("未知的备忘分类 %q（支持 idea|ops|followup|bug|research）", raw), EffectNone)
	}
}

func normalizeMemoStatus(raw string) (string, error) {
	st := strings.ToLower(strings.TrimSpace(raw))
	switch st {
	case "open", "triaged", "done", "archived":
		return st, nil
	default:
		return "", WithEffect(fmt.Errorf("未知的备忘状态 %q（支持 open|triaged|done|archived）", raw), EffectNone)
	}
}

func memoCanAccess(p Principal, m Memo) bool {
	if p.IsOwner() {
		return true
	}
	if m.Node != "" && !p.AllowsNode(m.Node) {
		return false
	}
	if p.Workspace != "" {
		return m.Workspace == p.Workspace || (m.Workspace == "" && m.AuthorActor == p.Name)
	}
	return m.Workspace == ""
}

func memoDenyError(p Principal, m Memo) error {
	if p.Delegated {
		return fmt.Errorf("%w: 委托会话无权访问备忘/事项", ErrDenied)
	}
	if m.Node != "" && !p.AllowsNode(m.Node) {
		return fmt.Errorf("%w: 缺少目标节点访问权限（当前令牌授权节点：%v）", ErrDenied, p.Grants.AllowedNodes)
	}
	if p.Workspace != "" {
		if m.Workspace != "" && m.Workspace != p.Workspace {
			return fmt.Errorf("%w: 缺少目标工作区访问权限（当前令牌仅授权工作区 %q）", ErrDenied, p.Workspace)
		}
		if m.Workspace == "" && m.AuthorActor != p.Name {
			return fmt.Errorf("%w: 缺少全局事项访问权限（当前令牌仅授权工作区 %q）", ErrDenied, p.Workspace)
		}
	} else if m.Workspace != "" {
		return fmt.Errorf("%w: 缺少目标工作区访问权限（当前令牌未绑定工作区）", ErrDenied)
	}
	return ErrDenied
}

func memoFingerprint(kind, title, body, whenHint, ws, node, cwd string) string {
	b, _ := json.Marshal([]string{kind, title, body, whenHint, ws, node, cwd})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (s *Store) AddMemo(p Principal, in MemoAddInput) (Memo, bool, error) {
	return s.AddMemoContext(context.Background(), p, in)
}

func (s *Store) AddMemoContext(ctx context.Context, p Principal, in MemoAddInput) (Memo, bool, error) {
	if s == nil || s.DB == nil {
		return Memo{}, false, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if p.Delegated {
		return Memo{}, false, WithEffect(ErrDenied, EffectNone)
	}

	reqID, err := normalizeRequestID(in.RequestID)
	if err != nil {
		return Memo{}, false, WithEffect(err, EffectNone)
	}
	labels, err := normalizeIssueLabels(in.Labels)
	if err != nil {
		return Memo{}, false, err
	}
	revState, err := normalizeIssueCreateReviewState(in.ReviewState, p.IsOwner())
	if err != nil {
		return Memo{}, false, err
	}
	candFP, err := normalizeCandidateFingerprint(in.CandidateFingerprint)
	if err != nil {
		return Memo{}, false, err
	}
	if !p.IsOwner() && candFP != "" && revState == "" {
		revState = "pending"
	}
	meta := IssueMeta{Labels: labels, ReviewState: revState, CandidateFingerprint: candFP}
	metaRaw, _ := json.Marshal(meta)
	kind, err := normalizeMemoKind(in.Kind)
	if err != nil {
		return Memo{}, false, err
	}
	title, redTitle, err := scrubAXUserText(in.Title, MemoMaxTitleRunes)
	if err != nil {
		return Memo{}, false, err
	}
	if title == "" {
		return Memo{}, false, WithEffect(errors.New("备忘标题 title 不能为空"), EffectNone)
	}
	body, redBody, err := scrubAXUserText(in.Body, MemoMaxBodyRunes)
	if err != nil {
		return Memo{}, false, err
	}
	whenHint, redWhen, err := scrubAXUserText(in.WhenHint, MemoMaxWhenHintRunes)
	if err != nil {
		return Memo{}, false, err
	}
	cwdClean, redCwd, err := scrubAXUserText(in.Cwd, MemoMaxCwdRunes)
	if err != nil {
		return Memo{}, false, err
	}
	redacted := redTitle || redBody || redWhen || redCwd

	ws := strings.TrimSpace(in.Workspace)
	node := strings.TrimSpace(in.Node)

	var authorKind, authorActor, sourceWorker, sendKeyActor string
	effective := p
	if p.IsOwner() {
		authorKind = "owner"
		authorActor = "owner"
		if src := strings.TrimSpace(in.AuthorSource); src != "" {
			authorActor = truncateCollabLine(src, 48)
		}
		sendKeyActor = "owner"
	} else {
		fresh, err := s.CurrentPrincipalContext(ctx, p)
		if err != nil {
			return Memo{}, false, WithEffect(err, EffectNone)
		}
		effective = fresh
		if fresh.Workspace != "" {
			if ws != "" && ws != fresh.Workspace {
				return Memo{}, false, WithEffect(fmt.Errorf("%w: 缺少工作区 %q 写入权限（当前令牌仅授权工作区 %q）", ErrDenied, ws, fresh.Workspace), EffectNone)
			}
			ws = fresh.Workspace
		} else if ws != "" {
			return Memo{}, false, WithEffect(fmt.Errorf("%w: 缺少工作区 %q 写入权限（当前令牌未绑定该工作区）", ErrDenied, ws), EffectNone)
		}
		if node != "" && !fresh.AllowsNode(node) {
			return Memo{}, false, WithEffect(fmt.Errorf("%w: 缺少节点 %q 访问权限", ErrDenied, node), EffectNone)
		}
		if res, rErr := s.ResolveCollabIdentityReadOnlyContext(ctx, fresh, in.Identity); rErr == nil && res.State == "resolved" {
			sourceWorker = res.Worker.ID
			if cwdClean == "" && res.Worker.ExplicitCwd {
				cwdClean = res.Worker.Cwd
			}
			if node == "" && res.Worker.Node != "" && fresh.AllowsNode(res.Worker.Node) {
				node = res.Worker.Node
			}
		}
		authorKind = "agent"
		authorActor = fresh.Name
		sendKeyActor = "agent:" + fresh.Name
	}

	if candFP != "" {
		if existing, ok, cErr := s.memoByCandidateFingerprint(ctx, ws, candFP); cErr != nil {
			return Memo{}, false, cErr
		} else if ok {
			if !memoCanAccess(effective, existing) {
				return Memo{}, false, WithEffect(ErrDenied, EffectNone)
			}
			return existing, true, nil
		}
	}

	sendKey := ""
	fp := memoFingerprint(kind, title, body, whenHint, ws, node, cwdClean)
	if len(labels) > 0 || revState != "" || candFP != "" {
		fp = memoFingerprint(kind, title, body, whenHint, ws, node, cwdClean+string(metaRaw))
	}
	if reqID != "" {
		sendKey = sendKeyActor + "|" + reqID
		existing, prevFP, ok, err := s.memoBySendKey(ctx, sendKey)
		if err != nil {
			return Memo{}, false, err
		}
		if ok {
			if !memoCanAccess(effective, existing) {
				return Memo{}, false, WithEffect(ErrDenied, EffectNone)
			}
			if prevFP != fp {
				return Memo{}, false, WithEffect(errors.New("同一 request_id 不能用于不同内容的备忘提交"), EffectNone)
			}
			return existing, true, nil
		}
	}

	now := time.Now().UnixMilli()
	rawHex, _ := Random(6)
	id := "mm_" + rawHex
	redInt := 0
	if redacted {
		redInt = 1
	}

	res, err := s.DB.ExecContext(ctx, `INSERT INTO memos(
		id, send_key, send_fingerprint, kind, status, title, body, when_hint,
		workspace, node, cwd, author_kind, author_actor, source_worker, updated_by_actor,
		resolution, redacted, created_at, updated_at, closed_at, issue_meta
	) SELECT ?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,0,?
 WHERE (SELECT COUNT(*) FROM memos WHERE status IN ('open','triaged')) < ?
 AND (? = 'owner' OR (SELECT COUNT(*) FROM memos WHERE author_kind='agent' AND author_actor=? AND created_at>?) < ?)`,
		id, sendKey, fp, kind, "open", title, body, whenHint,
		ws, node, cwdClean, authorKind, authorActor, sourceWorker, authorActor,
		"", redInt, now, now, string(metaRaw), MemoHardCap, authorKind, authorActor, now-60_000, MemoActorPerMinuteLimit,
	)
	if err != nil {
		if candFP != "" {
			if existing, ok, cErr := s.memoByCandidateFingerprint(ctx, ws, candFP); cErr == nil && ok {
				if !memoCanAccess(effective, existing) {
					return Memo{}, false, WithEffect(ErrDenied, EffectNone)
				}
				return existing, true, nil
			}
		}
		if sendKey != "" {
			if existing, prevFP, ok, qErr := s.memoBySendKey(ctx, sendKey); qErr == nil && ok {
				if !memoCanAccess(effective, existing) {
					return Memo{}, false, WithEffect(ErrDenied, EffectNone)
				}
				if prevFP != fp {
					return Memo{}, false, WithEffect(errors.New("同一 request_id 不能用于不同内容的备忘提交"), EffectNone)
				}
				return existing, true, nil
			}
		}
		return Memo{}, false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return Memo{}, false, err
	}
	if affected == 0 {
		if sendKey != "" {
			existing, prevFP, ok, e := s.memoBySendKey(ctx, sendKey)
			if e != nil {
				return Memo{}, false, e
			}
			if ok {
				if !memoCanAccess(effective, existing) {
					return Memo{}, false, WithEffect(ErrDenied, EffectNone)
				}
				if prevFP != fp {
					return Memo{}, false, WithEffect(errors.New("同一 request_id 不能用于不同内容的备忘提交"), EffectNone)
				}
				return existing, true, nil
			}
		}
		if authorKind != "owner" {
			var recent int
			if e := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM memos WHERE author_kind='agent' AND author_actor=? AND created_at>?", authorActor, now-60_000).Scan(&recent); e != nil {
				return Memo{}, false, e
			}
			if recent >= MemoActorPerMinuteLimit {
				return Memo{}, false, WithEffect(ErrMemoRateLimited, EffectNone)
			}
		}
		return Memo{}, false, WithEffect(errors.New("未归档备忘数量已达上限，请先整理归档后再添加"), EffectNone)
	}
	seq, _ := res.LastInsertId()
	_ = s.Audit(p.Name, "memo.add", id)
	return Memo{
		Seq:            seq,
		ID:             id,
		Kind:           kind,
		Status:         "open",
		Title:          title,
		Body:           body,
		WhenHint:       whenHint,
		Workspace:      ws,
		Node:           node,
		Cwd:            cwdClean,
		AuthorKind:     authorKind,
		AuthorActor:    authorActor,
		SourceWorker:   sourceWorker,
		UpdatedByActor: authorActor,
		Redacted:       redacted,
		CreatedAt:      now,
		UpdatedAt:      now,
		Issue:          meta,
	}, false, nil
}

const memoSelectCols = `seq, id, kind, status, title, body, when_hint, workspace, node, cwd,
	author_kind, author_actor, source_worker, updated_by_actor, resolution, redacted, created_at, updated_at, closed_at, issue_meta`

func scanMemoRow(scanner interface{ Scan(...any) error }) (Memo, error) {
	var m Memo
	var red int
	var meta string
	err := scanner.Scan(
		&m.Seq, &m.ID, &m.Kind, &m.Status, &m.Title, &m.Body, &m.WhenHint, &m.Workspace, &m.Node, &m.Cwd,
		&m.AuthorKind, &m.AuthorActor, &m.SourceWorker, &m.UpdatedByActor, &m.Resolution, &red, &m.CreatedAt, &m.UpdatedAt, &m.ClosedAt, &meta,
	)
	if err == nil {
		err = json.Unmarshal([]byte(meta), &m.Issue)
	}
	m.Redacted = red != 0
	return m, err
}

func (s *Store) memoByCandidateFingerprint(ctx context.Context, workspace, candFP string) (Memo, bool, error) {
	m, err := scanMemoRow(s.DB.QueryRowContext(ctx,
		`SELECT `+memoSelectCols+` FROM memos WHERE workspace=? AND json_extract(issue_meta,'$.candidate_fingerprint')=? ORDER BY seq DESC LIMIT 1`,
		workspace, candFP,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return Memo{}, false, nil
	}
	if err != nil {
		return Memo{}, false, err
	}
	return m, true, nil
}

func (s *Store) memoBySendKey(ctx context.Context, sendKey string) (Memo, string, bool, error) {
	var m Memo
	var red int
	var fp, meta string
	err := s.DB.QueryRowContext(ctx, `SELECT `+memoSelectCols+`, send_fingerprint FROM memos WHERE send_key = ?`, sendKey).Scan(
		&m.Seq, &m.ID, &m.Kind, &m.Status, &m.Title, &m.Body, &m.WhenHint, &m.Workspace, &m.Node, &m.Cwd,
		&m.AuthorKind, &m.AuthorActor, &m.SourceWorker, &m.UpdatedByActor, &m.Resolution, &red, &m.CreatedAt, &m.UpdatedAt, &m.ClosedAt, &meta, &fp,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Memo{}, "", false, nil
	}
	if err != nil {
		return Memo{}, "", false, err
	}
	m.Redacted = red != 0
	if err = json.Unmarshal([]byte(meta), &m.Issue); err != nil {
		return Memo{}, "", false, err
	}
	return m, fp, true, nil
}

func (s *Store) resolveMemoCaller(ctx context.Context, p Principal) (Principal, error) {
	if p.Delegated {
		return Principal{}, WithEffect(ErrDenied, EffectNone)
	}
	if p.IsOwner() {
		return p, nil
	}
	fresh, err := s.CurrentPrincipalContext(ctx, p)
	if err != nil {
		return Principal{}, WithEffect(err, EffectNone)
	}
	return fresh, nil
}

func (s *Store) GetMemo(p Principal, id string) (Memo, error) {
	return s.GetMemoContext(context.Background(), p, id)
}

func (s *Store) GetMemoContext(ctx context.Context, p Principal, id string) (Memo, error) {
	if s == nil || s.DB == nil {
		return Memo{}, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	eff, err := s.resolveMemoCaller(ctx, p)
	if err != nil {
		return Memo{}, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return Memo{}, WithEffect(ErrNotFound, EffectNone)
	}
	m, err := scanMemoRow(s.DB.QueryRowContext(ctx, `SELECT `+memoSelectCols+` FROM memos WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Memo{}, WithEffect(ErrNotFound, EffectNone)
	}
	if err != nil {
		return Memo{}, err
	}
	if !memoCanAccess(eff, m) {
		return Memo{}, WithEffect(memoDenyError(eff, m), EffectNone)
	}
	return m, nil
}

func (s *Store) ListMemos(p Principal, f MemoListFilter) (MemoListResult, error) {
	return s.ListMemosContext(context.Background(), p, f)
}

func (s *Store) ListMemosContext(ctx context.Context, p Principal, f MemoListFilter) (MemoListResult, error) {
	if s == nil || s.DB == nil {
		return MemoListResult{}, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	eff, err := s.resolveMemoCaller(ctx, p)
	if err != nil {
		return MemoListResult{}, err
	}

	stFilter := strings.ToLower(strings.TrimSpace(f.Status))
	switch stFilter {
	case "", "all", "*", "active", "open", "triaged", "done", "archived", "closed":
	default:
		return MemoListResult{}, WithEffect(fmt.Errorf("未知的备忘状态筛选 %q（支持 active|open|triaged|done|archived|all）", f.Status), EffectNone)
	}
	if f.ReviewState != "" {
		if _, err := normalizeIssueReviewStateFilter(f.ReviewState); err != nil {
			return MemoListResult{}, err
		}
	}
	kindFilter := ""
	if strings.TrimSpace(f.Kind) != "" {
		kf, err := normalizeMemoKind(f.Kind)
		if err != nil {
			return MemoListResult{}, err
		}
		kindFilter = kf
	}
	wsFilter := strings.TrimSpace(f.Workspace)
	nodeFilter := strings.TrimSpace(f.Node)
	qSub := strings.ToLower(strings.TrimSpace(f.Query))
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	} else if limit > 200 {
		limit = 200
	}

	var conds []string
	var args []any
	if f.BeforeSeq > 0 {
		conds = append(conds, "seq < ?")
		args = append(args, f.BeforeSeq)
	}
	if kindFilter != "" {
		conds = append(conds, "kind = ?")
		args = append(args, kindFilter)
	}
	if wsFilter != "" {
		conds = append(conds, "workspace = ?")
		args = append(args, wsFilter)
	}
	if nodeFilter != "" {
		conds = append(conds, "node = ?")
		args = append(args, nodeFilter)
	}
	if f.IssueBrief && eff.IsOwner() && qSub == "" {
		return s.listOwnerIssues(ctx, f, stFilter, limit, conds, args)
	}
	whereClause := ""
	if len(conds) > 0 {
		whereClause = " WHERE " + strings.Join(conds, " AND ")
	}

	rows, err := s.DB.QueryContext(ctx, `SELECT `+memoSelectCols+` FROM memos`+whereClause+` ORDER BY seq DESC`, args...)
	if err != nil {
		return MemoListResult{}, err
	}
	defer rows.Close()

	counts := map[string]int{"open": 0, "triaged": 0, "done": 0, "archived": 0}
	items := make([]Memo, 0, min(limit, 32))
	hasMore := false

	for rows.Next() {
		m, err := scanMemoRow(rows)
		if err != nil {
			return MemoListResult{}, err
		}
		if !memoCanAccess(eff, m) {
			continue
		}
		if f.Label != "" && !issueHasLabel(m, f.Label) {
			continue
		}
		if f.Assignee != "" && m.Issue.Assignee != f.Assignee {
			continue
		}
		if f.ReviewState != "" && !issueMatchesReviewState(m.Issue.ReviewState, f.ReviewState) {
			continue
		}
		if qSub != "" {
			hay := strings.ToLower(strings.Join([]string{m.Title, m.Body, m.WhenHint, m.Cwd, m.Resolution, fmt.Sprintf("#%d", m.Seq), m.ID, strings.Join(m.Issue.Labels, " "), m.Issue.Assignee, m.Issue.CandidateFingerprint}, " "))
			if !strings.Contains(hay, qSub) {
				continue
			}
		}
		if f.BeforeSeq == 0 {
			counts[m.Status]++
		}
		switch stFilter {
		case "active":
			if m.Status != "open" && m.Status != "triaged" {
				continue
			}
		case "closed":
			if m.Status != "done" && m.Status != "archived" {
				continue
			}
		case "open", "triaged", "done", "archived":
			if m.Status != stFilter {
				continue
			}
		}
		if len(items) < limit {
			if f.IssueBrief {
				m.Issue.Events = nil
				m.Body = ""
			}
			items = append(items, m)
		} else {
			hasMore = true
			if f.BeforeSeq > 0 {
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		return MemoListResult{}, err
	}

	out := MemoListResult{
		Items:   items,
		Counts:  counts,
		HasMore: hasMore,
	}
	if hasMore && len(items) > 0 {
		out.NextBeforeSeq = items[len(items)-1].Seq
	}
	return out, nil
}

func (s *Store) UpdateMemo(p Principal, id string, patch MemoUpdateInput) (Memo, error) {
	return s.UpdateMemoContext(context.Background(), p, id, patch)
}

func (s *Store) UpdateMemoContext(ctx context.Context, p Principal, id string, patch MemoUpdateInput) (Memo, error) {
	return s.updateMemoContext(ctx, p, id, patch, nil, CollabReadOnlyIdentityInput{})
}

func (s *Store) updateMemoContext(ctx context.Context, p Principal, id string, patch MemoUpdateInput, action *IssuePatch, identity CollabReadOnlyIdentityInput) (Memo, error) {
	if s == nil || s.DB == nil {
		return Memo{}, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	eff, err := s.resolveMemoCaller(ctx, p)
	if err != nil {
		return Memo{}, err
	}
	cur, err := s.GetMemoContext(ctx, p, id)
	if err != nil {
		return Memo{}, err
	}

	wasClosed := cur.Status == "done" || cur.Status == "archived"
	if action != nil {
		if err = s.applyIssuePatch(ctx, eff, &cur, &patch, *action, identity); err != nil {
			return Memo{}, err
		}
	} else {
		// Old wire operations remain compatible, but cannot bypass a claimed Issue
		// or release-gated completion.
		if !eff.IsOwner() && cur.Issue.Assignee != "" {
			return Memo{}, WithEffect(ErrDenied, EffectNone)
		}
		if cur.Issue.FixCommit != "" && patch.Status != nil {
			return Memo{}, WithEffect(errors.New("use issue.update for release-gated state transitions"), EffectNone)
		}
	}
	redacted := cur.Redacted
	if patch.Kind != nil {
		k, err := normalizeMemoKind(*patch.Kind)
		if err != nil {
			return Memo{}, err
		}
		cur.Kind = k
	}
	if patch.Status != nil {
		st, err := normalizeMemoStatus(*patch.Status)
		if err != nil {
			return Memo{}, err
		}
		cur.Status = st
	}
	if patch.Title != nil {
		t, red, err := scrubAXUserText(*patch.Title, MemoMaxTitleRunes)
		if err != nil {
			return Memo{}, err
		}
		if t == "" {
			return Memo{}, WithEffect(errors.New("备忘标题 title 不能为空"), EffectNone)
		}
		cur.Title = t
		redacted = redacted || red
	}
	if patch.Body != nil {
		b, red, err := scrubAXUserText(*patch.Body, MemoMaxBodyRunes)
		if err != nil {
			return Memo{}, err
		}
		cur.Body = b
		redacted = redacted || red
	}
	if patch.WhenHint != nil {
		w, red, err := scrubAXUserText(*patch.WhenHint, MemoMaxWhenHintRunes)
		if err != nil {
			return Memo{}, err
		}
		cur.WhenHint = w
		redacted = redacted || red
	}
	if patch.Cwd != nil {
		c, red, err := scrubAXUserText(*patch.Cwd, MemoMaxCwdRunes)
		if err != nil {
			return Memo{}, err
		}
		cur.Cwd = c
		redacted = redacted || red
	}
	if patch.Resolution != nil {
		r, red, err := scrubAXUserText(*patch.Resolution, MemoMaxResolutionRunes)
		if err != nil {
			return Memo{}, err
		}
		cur.Resolution = r
		redacted = redacted || red
	}
	if patch.Workspace != nil {
		ws := strings.TrimSpace(*patch.Workspace)
		if !eff.IsOwner() {
			if eff.Workspace != "" {
				if ws != eff.Workspace {
					return Memo{}, WithEffect(fmt.Errorf("%w: 缺少工作区 %q 写入权限（当前令牌仅授权工作区 %q）", ErrDenied, ws, eff.Workspace), EffectNone)
				}
			} else if ws != "" {
				return Memo{}, WithEffect(fmt.Errorf("%w: 缺少工作区 %q 写入权限（当前令牌未绑定该工作区）", ErrDenied, ws), EffectNone)
			}
		}
		cur.Workspace = ws
	}
	if patch.Node != nil {
		n := strings.TrimSpace(*patch.Node)
		if !eff.IsOwner() && n != "" && !eff.AllowsNode(n) {
			return Memo{}, WithEffect(fmt.Errorf("%w: 缺少节点 %q 访问权限", ErrDenied, n), EffectNone)
		}
		cur.Node = n
	}

	if cur.Issue.Assignee != "" && cur.Issue.Assignee != "owner" && (patch.Workspace != nil || patch.Node != nil) {
		var actor string
		if e := s.DB.QueryRowContext(ctx, "SELECT actor FROM collab_workers WHERE id=? AND dismissed_at=0", cur.Issue.Assignee).Scan(&actor); e != nil {
			return Memo{}, issueError("先取消现有指派再更改范围")
		}
		target, e := s.CurrentPrincipalContext(ctx, Principal{Name: actor})
		if e != nil || !memoCanAccess(target, cur) {
			return Memo{}, issueError("变更后的范围与领取人权限不一致；请先取消指派")
		}
	}

	previousUpdate := cur.UpdatedAt
	now := time.Now().UnixMilli()
	cur.UpdatedAt = max(now, previousUpdate+1)
	if eff.IsOwner() {
		cur.UpdatedByActor = "owner"
	} else {
		cur.UpdatedByActor = eff.Name
	}
	cur.Redacted = redacted
	isClosed := cur.Status == "done" || cur.Status == "archived"
	if isClosed {
		if cur.ClosedAt == 0 {
			cur.ClosedAt = now
		}
	} else {
		cur.ClosedAt = 0
	}

	redInt := 0
	if cur.Redacted {
		redInt = 1
	}
	events := cur.Issue.Events
	cur.Issue.Events = nil
	metaRaw, err := json.Marshal(cur.Issue)
	if err != nil {
		return Memo{}, err
	}

	// Waiting for retest follows the Issue. Only dismissing and restoring
	// linked observations change their own triage state.
	var triageStatus string
	if patch.Status != nil && isClosed && cur.Issue.CloseReason == "not_planned" {
		triageStatus = "dismissed"
	} else if wasClosed && !isClosed {
		triageStatus = "accepted"
	}
	if triageStatus != "" {
		unlock, err := s.lockAX(ctx)
		if err != nil {
			return Memo{}, err
		}
		defer unlock()
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Memo{}, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE memos SET
		kind=?, status=?, title=?, body=?, when_hint=?, workspace=?, node=?, cwd=?,
		updated_by_actor=?, resolution=?, redacted=?, updated_at=?, closed_at=?, issue_meta=?
		WHERE id=? AND updated_at=?
 AND (status IN ('open','triaged') OR ? NOT IN ('open','triaged') OR (SELECT COUNT(*) FROM memos WHERE status IN ('open','triaged')) < ?)`,
		cur.Kind, cur.Status, cur.Title, cur.Body, cur.WhenHint, cur.Workspace, cur.Node, cur.Cwd,
		cur.UpdatedByActor, cur.Resolution, redInt, cur.UpdatedAt, cur.ClosedAt, string(metaRaw), cur.ID, previousUpdate, cur.Status, MemoHardCap,
	)
	if err != nil {
		return Memo{}, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return Memo{}, err
	}
	if affected != 1 {
		return Memo{}, WithEffect(errors.New("备忘已被其他操作修改或未结项数量达上限，请重新读取再更新"), EffectNone)
	}
	for _, event := range events {
		if _, err = tx.ExecContext(ctx, "INSERT INTO issue_events(issue_id,actor,action,body,at) VALUES(?,?,?,?,?)", cur.ID, event.Actor, event.Action, event.Body, event.At); err != nil {
			return Memo{}, err
		}
	}
	if triageStatus != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE ax_observations SET status=?, updated_at=?
			WHERE json_extract(triage_json,'$.resolution_ref')=?
			AND ((?='dismissed' AND status NOT IN ('verified','dismissed')) OR (?='accepted' AND status='dismissed'))`,
			triageStatus, now, cur.ID, triageStatus, triageStatus); err != nil {
			return Memo{}, WithEffect(err, EffectNone)
		}
	}
	if err = tx.Commit(); err != nil {
		return Memo{}, err
	}
	_ = s.Audit(p.Name, "memo.update", cur.ID+":"+cur.Status)
	return cur, nil
}

func (s *Store) DeleteMemo(p Principal, id string) (bool, error) {
	if s == nil || s.DB == nil {
		return false, WithEffect(errors.New("store unavailable"), EffectNone)
	}
	if !p.IsOwner() {
		return false, WithEffect(ErrDenied, EffectNone)
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false, WithEffect(ErrNotFound, EffectNone)
	}
	res, err := s.DB.Exec(`DELETE FROM memos WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	aff, _ := res.RowsAffected()
	if aff > 0 {
		_ = s.Audit(p.Name, "memo.delete", id)
	}
	return aff > 0, nil
}
