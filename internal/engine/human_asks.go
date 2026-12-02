package engine

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	StateWaitingForHuman    = "waiting_for_human"
	MaxOpenHumanAsksPerUser = 3
	DefaultHumanAskTTLS     = 1800
)

type HumanAskSpec struct {
	Node       string   `json:"node"`
	Kind       string   `json:"kind"` // "ask" | "confirm" | "handoff"
	Prompt     string   `json:"prompt"`
	Choices    []string `json:"choices,omitempty"`
	AllowInput bool     `json:"allow_input"`
	TTLS       int      `json:"ttl_s,omitempty"`
	RequestID  string   `json:"request_id,omitempty"`
}

type HumanAskRecord struct {
	JobID      string   `json:"job_id"`
	Actor      string   `json:"actor"`
	Node       string   `json:"node"`
	Kind       string   `json:"kind"`
	Prompt     string   `json:"prompt"`
	Choices    []string `json:"choices,omitempty"`
	AllowInput bool     `json:"allow_input"`
	CreatedAt  int64    `json:"created_at"`
	ExpiresAt  int64    `json:"expires_at"`
	AnsweredAt int64    `json:"answered_at,omitempty"`
	Approved   bool     `json:"approved"`
	ReplyText  string   `json:"reply_text,omitempty"`
	AnsweredBy string   `json:"answered_by,omitempty"`
	State      string   `json:"state"`
}

var (
	humanAskNotifyMu      sync.Mutex
	humanAskNotifyCh      = make(chan struct{})
	humanAskTerminatedFns []func(*Store, []string)
)

// RegisterHumanAskTerminatedHook registers a callback invoked whenever one or
// more waiting_for_human jobs are cancelled or expire without human approval.
func RegisterHumanAskTerminatedHook(fn func(*Store, []string)) {
	if fn == nil {
		return
	}
	humanAskNotifyMu.Lock()
	humanAskTerminatedFns = append(humanAskTerminatedFns, fn)
	humanAskNotifyMu.Unlock()
}

func notifyHumanAsksTerminated(s *Store, ids []string) {
	if len(ids) == 0 {
		return
	}
	humanAskNotifyMu.Lock()
	fns := make([]func(*Store, []string), len(humanAskTerminatedFns))
	copy(fns, humanAskTerminatedFns)
	humanAskNotifyMu.Unlock()
	for _, fn := range fns {
		fn(s, ids)
	}
}

func broadcastHumanAskChange() {
	humanAskNotifyMu.Lock()
	close(humanAskNotifyCh)
	humanAskNotifyCh = make(chan struct{})
	humanAskNotifyMu.Unlock()
}

func humanAskSignal() <-chan struct{} {
	humanAskNotifyMu.Lock()
	defer humanAskNotifyMu.Unlock()
	return humanAskNotifyCh
}

func (s *Store) ensureHumanAsksTable() error {
	_, err := s.DB.Exec(`
CREATE TABLE IF NOT EXISTS human_asks(
	job_id TEXT PRIMARY KEY REFERENCES mcp_jobs(id) ON DELETE CASCADE,
	actor TEXT NOT NULL,
	node TEXT NOT NULL,
	kind TEXT NOT NULL,
	prompt TEXT NOT NULL,
	choices_json TEXT NOT NULL DEFAULT '[]',
	allow_input INTEGER NOT NULL DEFAULT 1,
	fingerprint TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	answered_at INTEGER NOT NULL DEFAULT 0,
	approved INTEGER NOT NULL DEFAULT 0,
	reply_text TEXT NOT NULL DEFAULT '',
	answered_by TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS human_asks_actor_fp ON human_asks(actor, fingerprint);
`)
	return err
}

func (s *Store) ExpireStaleHumanAsks() error {
	if err := s.ensureHumanAsksTable(); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	rows, qErr := s.DB.Query(`
SELECT j.id FROM mcp_jobs j
JOIN human_asks a ON a.job_id = j.id
WHERE j.state = ? AND a.expires_at <= ?`, StateWaitingForHuman, now)
	var expiredIDs []string
	if qErr == nil {
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				expiredIDs = append(expiredIDs, id)
			}
		}
		rows.Close()
	}
	if len(expiredIDs) == 0 {
		return nil
	}
	var notified []string
	for _, id := range expiredIDs {
		res, err := s.DB.Exec(`UPDATE mcp_jobs SET state='timed_out', error='human response window expired', updated=? WHERE id=? AND state=?`,
			now, id, StateWaitingForHuman)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			notified = append(notified, id)
		}
	}
	if len(notified) > 0 {
		broadcastHumanAskChange()
		notifyHumanAsksTerminated(s, notified)
	}
	return nil
}

func normalizeHumanAskSpec(spec HumanAskSpec) (HumanAskSpec, string, error) {
	if spec.Node == "" {
		spec.Node = "local"
	}
	spec.Kind = strings.ToLower(strings.TrimSpace(spec.Kind))
	switch spec.Kind {
	case "", "ask", "help", "request_help":
		spec.Kind = "ask"
	case "confirm":
		spec.Kind = "confirm"
	case "handoff":
		spec.Kind = "handoff"
	default:
		return spec, "", WithEffect(fmt.Errorf("未知人工介入操作 %q，支持 ask、confirm、handoff", spec.Kind), EffectNone)
	}
	spec.Prompt = strings.TrimSpace(spec.Prompt)
	if spec.Prompt == "" {
		return spec, "", WithEffect(errors.New("prompt 不能为空"), EffectNone)
	}
	if len([]rune(spec.Prompt)) > 600 {
		r := []rune(spec.Prompt)
		spec.Prompt = string(r[:600])
	}
	if len(spec.Choices) > 6 {
		spec.Choices = spec.Choices[:6]
	}
	cleanedChoices := make([]string, 0, len(spec.Choices))
	for _, c := range spec.Choices {
		c = strings.TrimSpace(c)
		if c != "" {
			if len([]rune(c)) > 80 {
				r := []rune(c)
				c = string(r[:80])
			}
			cleanedChoices = append(cleanedChoices, c)
		}
	}
	spec.Choices = cleanedChoices
	if spec.TTLS <= 0 {
		spec.TTLS = DefaultHumanAskTTLS
	}
	if spec.TTLS < 5 {
		spec.TTLS = 5
	}
	if spec.TTLS > 86400 {
		spec.TTLS = 86400
	}
	reqID, rErr := normalizeRequestID(spec.RequestID)
	if rErr != nil {
		return spec, "", WithEffect(rErr, EffectNone)
	}
	spec.RequestID = reqID
	rawChoices, _ := json.Marshal(spec.Choices)
	fp := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%t\x00%s", spec.Node, spec.Kind, spec.Prompt, spec.AllowInput, string(rawChoices)))))
	return spec, fp, nil
}

func (s *Store) StartHumanAsk(p Principal, spec HumanAskSpec) (MCPJob, HumanAskRecord, bool, error) {
	fresh, err := s.CurrentCapabilityPrincipal(p)
	if err != nil {
		return MCPJob{}, HumanAskRecord{}, false, WithEffect(err, EffectNone)
	}
	spec, fp, err := normalizeHumanAskSpec(spec)
	if err != nil {
		return MCPJob{}, HumanAskRecord{}, false, err
	}
	if !fresh.AllowsNode(spec.Node) {
		return MCPJob{}, HumanAskRecord{}, false, WithEffect(ErrDenied, EffectNone)
	}
	if len(spec.RequestID) > 256 {
		return MCPJob{}, HumanAskRecord{}, false, WithEffect(errors.New("invalid request id"), EffectNone)
	}
	if err := s.ExpireStaleHumanAsks(); err != nil {
		return MCPJob{}, HumanAskRecord{}, false, err
	}

	rt := &s.MCPJobRuntime
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.closed {
		return MCPJob{}, HumanAskRecord{}, false, WithEffect(errors.New("MCP job runtime closed"), EffectNone)
	}

	actor := fresh.Name
	if fresh.Admin && !fresh.Delegated {
		actor = "admin"
	}

	// 1. Exact RequestID idempotency check (covers waiting_for_human, succeeded, cancelled, timed_out)
	if spec.RequestID != "" {
		var existingID, oldFP string
		qErr := s.DB.QueryRow("SELECT id,fingerprint FROM mcp_jobs WHERE actor=? AND request_id=?", actor, spec.RequestID).Scan(&existingID, &oldFP)
		if errors.Is(qErr, sql.ErrNoRows) && fresh.Name != "" && fresh.Name != actor {
			qErr = s.DB.QueryRow("SELECT id,fingerprint FROM mcp_jobs WHERE actor=? AND request_id=?", fresh.Name, spec.RequestID).Scan(&existingID, &oldFP)
		}
		if qErr == nil {
			if oldFP != fp {
				return MCPJob{}, HumanAskRecord{}, false, WithEffect(errors.New("request id reused with different human ask payload"), EffectNone)
			}
			j, jErr := s.MCPJob(fresh, existingID)
			if jErr != nil {
				return MCPJob{}, HumanAskRecord{}, false, jErr
			}
			rec, rErr := s.GetHumanAsk(existingID)
			return j, rec, true, rErr
		}
		if !errors.Is(qErr, sql.ErrNoRows) {
			return MCPJob{}, HumanAskRecord{}, false, qErr
		}
	}

	// 2. Same-actor, same-question open ask deduplication (no duplicate popup)
	now := time.Now().UnixMilli()
	var dupID string
	dupErr := s.DB.QueryRow(`
SELECT j.id FROM mcp_jobs j
JOIN human_asks a ON a.job_id = j.id
WHERE j.actor=? AND j.state=? AND a.fingerprint=? AND a.expires_at > ?
ORDER BY j.created DESC LIMIT 1`,
		actor, StateWaitingForHuman, fp, now).Scan(&dupID)
	if dupErr == nil && dupID != "" {
		j, jErr := s.MCPJob(fresh, dupID)
		if jErr == nil {
			rec, rErr := s.GetHumanAsk(dupID)
			return j, rec, true, rErr
		}
	}

	// 3. Enforce per-client cap of 3 open human asks
	var openCount int
	if err := s.DB.QueryRow(`
SELECT COUNT(1) FROM mcp_jobs j
JOIN human_asks a ON a.job_id = j.id
WHERE j.actor=? AND j.state=? AND a.expires_at > ?`,
		actor, StateWaitingForHuman, now).Scan(&openCount); err != nil {
		return MCPJob{}, HumanAskRecord{}, false, err
	}
	if openCount >= MaxOpenHumanAsksPerUser {
		return MCPJob{}, HumanAskRecord{}, false, WithEffect(fmt.Errorf("当前已有 %d 个待主人批复的挂起请求（上限 %d 个），请先用 jobs / io 领取已有结果后再发起", openCount, MaxOpenHumanAsksPerUser), EffectNone)
	}

	rnd, err := Random(16)
	if err != nil {
		return MCPJob{}, HumanAskRecord{}, false, err
	}
	jobID := "mcpjob-" + rnd
	expiresAt := now + int64(spec.TTLS)*1000
	choicesJSON, _ := json.Marshal(spec.Choices)
	allowInt := 0
	if spec.AllowInput {
		allowInt = 1
	}

	tx, err := s.DB.Begin()
	if err != nil {
		return MCPJob{}, HumanAskRecord{}, false, err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`INSERT INTO mcp_jobs(id,actor,node,capability,operation,revision,request_id,fingerprint,state,created,updated) VALUES(?,?,?,'human',?,1,?,?,?,?,?)`,
		jobID, actor, spec.Node, spec.Kind, spec.RequestID, fp, StateWaitingForHuman, now, now); err != nil {
		return MCPJob{}, HumanAskRecord{}, false, err
	}
	if _, err := tx.Exec(`INSERT INTO human_asks(job_id,actor,node,kind,prompt,choices_json,allow_input,fingerprint,created_at,expires_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		jobID, actor, spec.Node, spec.Kind, spec.Prompt, string(choicesJSON), allowInt, fp, now, expiresAt); err != nil {
		return MCPJob{}, HumanAskRecord{}, false, err
	}
	if _, err := tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", now, actor, "human.ask", jobID); err != nil {
		return MCPJob{}, HumanAskRecord{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return MCPJob{}, HumanAskRecord{}, false, err
	}
	broadcastHumanAskChange()

	j := MCPJob{
		ID:         jobID,
		Actor:      actor,
		Node:       spec.Node,
		Capability: "human",
		Operation:  spec.Kind,
		Revision:   1,
		State:      StateWaitingForHuman,
		Created:    now,
		Updated:    now,
	}
	rec := HumanAskRecord{
		JobID:      jobID,
		Actor:      actor,
		Node:       spec.Node,
		Kind:       spec.Kind,
		Prompt:     spec.Prompt,
		Choices:    spec.Choices,
		AllowInput: spec.AllowInput,
		CreatedAt:  now,
		ExpiresAt:  expiresAt,
		State:      StateWaitingForHuman,
	}
	return j, rec, false, nil
}

func scanHumanAskRow(scanner interface{ Scan(...any) error }) (HumanAskRecord, error) {
	var r HumanAskRecord
	var rawChoices string
	var allowInt, approvedInt int
	err := scanner.Scan(&r.JobID, &r.Actor, &r.Node, &r.Kind, &r.Prompt, &rawChoices, &allowInt, &r.CreatedAt, &r.ExpiresAt, &r.AnsweredAt, &approvedInt, &r.ReplyText, &r.AnsweredBy, &r.State)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	_ = json.Unmarshal([]byte(rawChoices), &r.Choices)
	r.AllowInput = allowInt != 0
	r.Approved = approvedInt != 0
	return r, nil
}

func (s *Store) GetHumanAsk(jobID string) (HumanAskRecord, error) {
	if err := s.ensureHumanAsksTable(); err != nil {
		return HumanAskRecord{}, err
	}
	return scanHumanAskRow(s.DB.QueryRow(`
SELECT a.job_id,a.actor,a.node,a.kind,a.prompt,a.choices_json,a.allow_input,a.created_at,a.expires_at,a.answered_at,a.approved,a.reply_text,a.answered_by,j.state
FROM human_asks a JOIN mcp_jobs j ON j.id = a.job_id
WHERE a.job_id = ?`, jobID))
}

func (s *Store) PendingHumanAsks(node string) ([]HumanAskRecord, error) {
	if err := s.ExpireStaleHumanAsks(); err != nil {
		return nil, err
	}
	q := `
SELECT a.job_id,a.actor,a.node,a.kind,a.prompt,a.choices_json,a.allow_input,a.created_at,a.expires_at,a.answered_at,a.approved,a.reply_text,a.answered_by,j.state
FROM human_asks a JOIN mcp_jobs j ON j.id = a.job_id
WHERE j.state = ?`
	args := []any{StateWaitingForHuman}
	if node != "" && node != "*" {
		q += " AND a.node = ?"
		args = append(args, node)
	}
	q += " ORDER BY a.created_at ASC"
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HumanAskRecord
	for rows.Next() {
		r, sErr := scanHumanAskRow(rows)
		if sErr != nil {
			return nil, sErr
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// AnswerHumanAsk atomically resolves a waiting_for_human job with single-winner
// CAS semantics (desktop + mobile concurrent clicks resolve exactly once).
func (s *Store) AnswerHumanAsk(jobID string, approved bool, replyText, answeredBy string, resultBytes []byte) (HumanAskRecord, bool, error) {
	if err := s.ExpireStaleHumanAsks(); err != nil {
		return HumanAskRecord{}, false, err
	}
	replyText = strings.TrimSpace(replyText)
	if len([]rune(replyText)) > 2000 {
		r := []rune(replyText)
		replyText = string(r[:2000])
	}
	if answeredBy == "" {
		answeredBy = "owner"
	}
	now := time.Now().UnixMilli()
	approvedInt := 0
	if approved {
		approvedInt = 1
	}

	tx, err := s.DB.Begin()
	if err != nil {
		return HumanAskRecord{}, false, err
	}
	defer tx.Rollback()

	res, err := tx.Exec(`UPDATE mcp_jobs SET state='succeeded', result=?, error='', updated=? WHERE id=? AND state=?`,
		resultBytes, now, jobID, StateWaitingForHuman)
	if err != nil {
		return HumanAskRecord{}, false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		_ = tx.Rollback()
		cur, gErr := s.GetHumanAsk(jobID)
		if gErr != nil {
			return HumanAskRecord{}, false, gErr
		}
		return cur, false, nil
	}
	if _, err := tx.Exec(`UPDATE human_asks SET answered_at=?, approved=?, reply_text=?, answered_by=? WHERE job_id=?`,
		now, approvedInt, replyText, answeredBy, jobID); err != nil {
		return HumanAskRecord{}, false, err
	}
	if _, err := tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)",
		now, answeredBy, "human.answer", jobID); err != nil {
		return HumanAskRecord{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return HumanAskRecord{}, false, err
	}
	broadcastHumanAskChange()
	rec, err := s.GetHumanAsk(jobID)
	return rec, true, err
}
