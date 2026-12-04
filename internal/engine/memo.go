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
	Seq            int64  `json:"seq"`
	ID             string `json:"id"`
	Kind           string `json:"kind"`   // "idea" | "ops" | "followup" | "bug" | "research"
	Status         string `json:"status"` // "open" | "triaged" | "done" | "archived"
	Title          string `json:"title"`
	Body           string `json:"body,omitempty"`
	WhenHint       string `json:"when_hint,omitempty"`
	Workspace      string `json:"workspace,omitempty"`
	Node           string `json:"node,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	AuthorKind     string `json:"author_kind"` // "owner" | "agent"
	AuthorActor    string `json:"author_actor"`
	SourceWorker   string `json:"source_worker,omitempty"`
	UpdatedByActor string `json:"updated_by_actor,omitempty"`
	Resolution     string `json:"resolution,omitempty"`
	Redacted       bool   `json:"redacted,omitempty"`
	CreatedAt      int64  `json:"created_at"`
	UpdatedAt      int64  `json:"updated_at"`
	ClosedAt       int64  `json:"closed_at,omitempty"`
}

type MemoAddInput struct {
	RequestID    string
	Identity     CollabReadOnlyIdentityInput
	AuthorSource string
	Kind         string
	Title        string
	Body         string
	WhenHint     string
	Workspace    string
	Node         string
	Cwd          string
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
	Status    string
	Kind      string
	Workspace string
	Node      string
	Query     string
	Limit     int
	BeforeSeq int64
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
		closed_at INTEGER NOT NULL DEFAULT 0
	);
	CREATE UNIQUE INDEX IF NOT EXISTS memos_send_key ON memos(send_key) WHERE send_key <> '';
	CREATE INDEX IF NOT EXISTS memos_status_seq ON memos(status, seq DESC);
	CREATE INDEX IF NOT EXISTS memos_ws_node_seq ON memos(workspace, node, seq DESC);`)
	return err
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

func memoFingerprint(kind, title, body, whenHint, ws, node, cwd string) string {
	b, _ := json.Marshal([]string{kind, title, body, whenHint, ws, node, cwd})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// AddMemo captures a cross-project or cross-node memo (idea, ops maintenance note,
// bug, or follow-up) in status="open" without committing to execution.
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
				return Memo{}, false, WithEffect(ErrDenied, EffectNone)
			}
			ws = fresh.Workspace
		} else if ws != "" {
			return Memo{}, false, WithEffect(ErrDenied, EffectNone)
		}
		if node != "" && !fresh.AllowsNode(node) {
			return Memo{}, false, WithEffect(ErrDenied, EffectNone)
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

	sendKey := ""
	fp := memoFingerprint(kind, title, body, whenHint, ws, node, cwdClean)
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
	// An INSERT guarded by counts in the same statement is atomic even across
	// independently opened stores. A duplicate request still takes precedence.
	rawHex, _ := Random(6)
	id := "mm_" + rawHex
	redInt := 0
	if redacted {
		redInt = 1
	}

	res, err := s.DB.ExecContext(ctx, `INSERT INTO memos(
		id, send_key, send_fingerprint, kind, status, title, body, when_hint,
		workspace, node, cwd, author_kind, author_actor, source_worker, updated_by_actor,
		resolution, redacted, created_at, updated_at, closed_at
	) SELECT ?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,0
 WHERE (SELECT COUNT(*) FROM memos WHERE status IN ('open','triaged')) < ?
 AND (? = 'owner' OR (SELECT COUNT(*) FROM memos WHERE author_kind='agent' AND author_actor=? AND created_at>?) < ?)`,
		id, sendKey, fp, kind, "open", title, body, whenHint,
		ws, node, cwdClean, authorKind, authorActor, sourceWorker, authorActor,
		"", redInt, now, now, MemoHardCap, authorKind, authorActor, now-60_000, MemoActorPerMinuteLimit,
	)
	if err != nil {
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
	}, false, nil
}

const memoSelectCols = `seq, id, kind, status, title, body, when_hint, workspace, node, cwd,
	author_kind, author_actor, source_worker, updated_by_actor, resolution, redacted, created_at, updated_at, closed_at`

func scanMemoRow(scanner interface{ Scan(...any) error }) (Memo, error) {
	var m Memo
	var red int
	err := scanner.Scan(
		&m.Seq, &m.ID, &m.Kind, &m.Status, &m.Title, &m.Body, &m.WhenHint, &m.Workspace, &m.Node, &m.Cwd,
		&m.AuthorKind, &m.AuthorActor, &m.SourceWorker, &m.UpdatedByActor, &m.Resolution, &red, &m.CreatedAt, &m.UpdatedAt, &m.ClosedAt,
	)
	m.Redacted = red != 0
	return m, err
}

func (s *Store) memoBySendKey(ctx context.Context, sendKey string) (Memo, string, bool, error) {
	var m Memo
	var red int
	var fp string
	err := s.DB.QueryRowContext(ctx, `SELECT `+memoSelectCols+`, send_fingerprint FROM memos WHERE send_key = ?`, sendKey).Scan(
		&m.Seq, &m.ID, &m.Kind, &m.Status, &m.Title, &m.Body, &m.WhenHint, &m.Workspace, &m.Node, &m.Cwd,
		&m.AuthorKind, &m.AuthorActor, &m.SourceWorker, &m.UpdatedByActor, &m.Resolution, &red, &m.CreatedAt, &m.UpdatedAt, &m.ClosedAt, &fp,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Memo{}, "", false, nil
	}
	if err != nil {
		return Memo{}, "", false, err
	}
	m.Redacted = red != 0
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
		return Memo{}, WithEffect(ErrDenied, EffectNone)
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
	case "", "all", "*", "active", "open", "triaged", "done", "archived":
	default:
		return MemoListResult{}, WithEffect(fmt.Errorf("未知的备忘状态筛选 %q（支持 active|open|triaged|done|archived|all）", f.Status), EffectNone)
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
		if qSub != "" {
			hay := strings.ToLower(strings.Join([]string{m.Title, m.Body, m.WhenHint, m.Cwd, m.Resolution}, " "))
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
		case "open", "triaged", "done", "archived":
			if m.Status != stFilter {
				continue
			}
		}
		if len(items) < limit {
			items = append(items, m)
		} else {
			hasMore = true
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

// UpdateMemo modifies fields or lifecycle status ("open"|"triaged"|"done"|"archived")
// within the caller's current workspace and node grants.
func (s *Store) UpdateMemo(p Principal, id string, patch MemoUpdateInput) (Memo, error) {
	return s.UpdateMemoContext(context.Background(), p, id, patch)
}

func (s *Store) UpdateMemoContext(ctx context.Context, p Principal, id string, patch MemoUpdateInput) (Memo, error) {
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
					return Memo{}, WithEffect(ErrDenied, EffectNone)
				}
			} else if ws != "" {
				return Memo{}, WithEffect(ErrDenied, EffectNone)
			}
		}
		cur.Workspace = ws
	}
	if patch.Node != nil {
		n := strings.TrimSpace(*patch.Node)
		if !eff.IsOwner() && n != "" && !eff.AllowsNode(n) {
			return Memo{}, WithEffect(ErrDenied, EffectNone)
		}
		cur.Node = n
	}

	previousUpdate := cur.UpdatedAt
	now := max(time.Now().UnixMilli(), previousUpdate+1)
	cur.UpdatedAt = now
	if eff.IsOwner() {
		cur.UpdatedByActor = "owner"
	} else {
		cur.UpdatedByActor = eff.Name
	}
	cur.Redacted = redacted
	if cur.Status == "done" || cur.Status == "archived" {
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
	res, err := s.DB.ExecContext(ctx, `UPDATE memos SET
		kind=?, status=?, title=?, body=?, when_hint=?, workspace=?, node=?, cwd=?,
		updated_by_actor=?, resolution=?, redacted=?, updated_at=?, closed_at=?
		WHERE id=? AND updated_at=?
 AND (status IN ('open','triaged') OR ? NOT IN ('open','triaged') OR (SELECT COUNT(*) FROM memos WHERE status IN ('open','triaged')) < ?)`,
		cur.Kind, cur.Status, cur.Title, cur.Body, cur.WhenHint, cur.Workspace, cur.Node, cur.Cwd,
		cur.UpdatedByActor, cur.Resolution, redInt, cur.UpdatedAt, cur.ClosedAt, cur.ID, previousUpdate, cur.Status, MemoHardCap,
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
	_ = s.Audit(p.Name, "memo.update", cur.ID+":"+cur.Status)
	return cur, nil
}

// DeleteMemo permanently removes a memo record. Restricted strictly to Owner
// so AI agents can never destroy captured user ideas or ops reminders.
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
