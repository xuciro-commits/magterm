package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type IssueRelation struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
	Seq    int64  `json:"seq,omitempty"`
	Title  string `json:"title,omitempty"`
	Status string `json:"status,omitempty"`
}

// IssueMeta extends the existing single memo row. No copy of issue status or
// content exists. Historical memo IDs and seq numbers are stable.
type IssueMeta struct {
	Labels               []string        `json:"labels,omitempty"`
	Assignee             string          `json:"assignee,omitempty"`
	ReviewState          string          `json:"review_state,omitempty"`
	CandidateFingerprint string          `json:"candidate_fingerprint,omitempty"`
	Relations            []IssueRelation `json:"relations,omitempty"`
	FixCommit            string          `json:"fix_commit,omitempty"`
	Evidence             string          `json:"evidence,omitempty"`
	ReleaseTag           string          `json:"release_tag,omitempty"`
	ReleaseCommit        string          `json:"release_commit,omitempty"`
	CloseReason          string          `json:"close_reason,omitempty"`
	Events               []IssueEvent    `json:"events,omitempty"`
}
type IssueEvent struct {
	Seq    int64  `json:"seq"`
	At     int64  `json:"at"`
	Actor  string `json:"actor"`
	Action string `json:"action"`
	Body   string `json:"body,omitempty"`
}
type IssuePatch struct {
	Action        string    `json:"action"`
	Title         *string   `json:"title,omitempty"`
	Body          *string   `json:"body,omitempty"`
	Kind          *string   `json:"kind,omitempty"`
	Workspace     *string   `json:"workspace,omitempty"`
	Node          *string   `json:"node,omitempty"`
	Cwd           *string   `json:"cwd,omitempty"`
	WhenHint      *string   `json:"when_hint,omitempty"`
	Labels        *[]string `json:"labels,omitempty"`
	Assignee      string    `json:"assignee,omitempty"`
	ReviewState   string    `json:"review_state,omitempty"`
	RelationKind  string    `json:"relation_kind,omitempty"`
	TargetID      string    `json:"target_id,omitempty"`
	Comment       string    `json:"comment,omitempty"`
	FixCommit     string    `json:"fix_commit,omitempty"`
	Evidence      string    `json:"evidence,omitempty"`
	ReleaseTag    string    `json:"release_tag,omitempty"`
	ReleaseCommit string    `json:"release_commit,omitempty"`
	Reason        string    `json:"reason,omitempty"`
}

var issueSHA = regexp.MustCompile("^[0-9a-f]{40}$")
var issueVersion = regexp.MustCompile("^v(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)$")
var candidateFPRe = regexp.MustCompile("^[A-Za-z0-9_.:-]{4,80}$")

func issueError(msg string) error { return WithEffect(errors.New(msg), EffectNone) }

func normalizeIssueCreateReviewState(raw string, isOwner bool) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "":
		return "", nil
	case "pending":
		return "pending", nil
	case "approved", "deferred", "rejected":
		if !isOwner {
			return "", WithEffect(ErrDenied, EffectNone)
		}
		return v, nil
	default:
		return "", issueError("review_state 必须为 pending|approved|deferred|rejected")
	}
}

func normalizeIssueReviewDecision(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "approve", "approved":
		return "approved", nil
	case "defer", "deferred":
		return "deferred", nil
	case "reject", "rejected":
		return "rejected", nil
	case "pending":
		return "pending", nil
	default:
		return "", issueError("审核结论 review_state 必须为 approved|deferred|rejected|pending")
	}
}

func normalizeIssueReviewStateFilter(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "", "all", "pending", "approved", "deferred", "rejected":
		return v, nil
	default:
		return "", issueError("未知的 review_state 筛选（支持 pending|approved|deferred|rejected|all）")
	}
}

func issueMatchesReviewState(actual, filter string) bool {
	f := strings.ToLower(strings.TrimSpace(filter))
	if f == "" || f == "all" {
		return true
	}
	if f == "approved" {
		return actual == "" || actual == "approved"
	}
	return actual == f
}

func normalizeCandidateFingerprint(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	if !candidateFPRe.MatchString(v) {
		return "", issueError("candidate_fingerprint 格式无效")
	}
	return v, nil
}

func normalizeIssueRelationKind(raw string) (forward, inverse string, err error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "batch", "together":
		return "batch", "batch", nil
	case "related":
		return "related", "related", nil
	case "depends_on":
		return "depends_on", "blocks", nil
	case "blocks":
		return "blocks", "depends_on", nil
	case "duplicate":
		return "duplicate", "duplicated_by", nil
	case "duplicated_by":
		return "duplicated_by", "duplicate", nil
	default:
		return "", "", issueError("关联类型 relation_kind 必须为 batch|depends_on|blocks|duplicate|related")
	}
}

func normalizeIssueLabels(raw []string) ([]string, error) {
	if len(raw) > 20 {
		return nil, issueError("最多 20 个标签")
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "" || len([]rune(v)) > 48 || strings.ContainsAny(v, "\r\n\x00") {
			return nil, issueError("标签不能为空或超过 48 字")
		}
		clean, _, err := scrubAXUserText(v, 48)
		if err != nil {
			return nil, err
		}
		if !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	sort.Strings(out)
	return out, nil
}
func issueLabelKind(label string) string {
	switch label {
	case "task":
		return "followup"
	case "enhancement":
		return "idea"
	default:
		return label
	}
}
func issueHasLabel(m Memo, label string) bool {
	label = strings.ToLower(strings.TrimSpace(label))
	if issueLabelKind(label) == m.Kind {
		return true
	}
	for _, v := range m.Issue.Labels {
		if v == label {
			return true
		}
	}
	return false
}
func (s *Store) resolveIssueID(ctx context.Context, id string) (string, error) {
	id = strings.TrimSpace(id)
	rawNum := strings.TrimPrefix(id, "#")
	isNumeric := len(rawNum) > 0
	for i := 0; i < len(rawNum); i++ {
		if rawNum[i] < '0' || rawNum[i] > '9' {
			isNumeric = false
			break
		}
	}
	if strings.HasPrefix(id, "#") || isNumeric {
		n, err := strconv.ParseInt(rawNum, 10, 64)
		if err != nil || n <= 0 {
			return "", WithEffect(ErrNotFound, EffectNone)
		}
		if err = s.DB.QueryRowContext(ctx, "SELECT id FROM memos WHERE seq=?", n).Scan(&id); err != nil {
			return "", WithEffect(ErrNotFound, EffectNone)
		}
	}
	return id, nil
}
func (s *Store) UpdateIssue(ctx context.Context, p Principal, id string, patch IssuePatch, identity CollabReadOnlyIdentityInput) (Memo, error) {
	if patch.Action == "link" || patch.Action == "unlink" {
		return s.updateIssueRelation(ctx, p, id, patch, identity)
	}
	id, err := s.resolveIssueID(ctx, id)
	if err != nil {
		return Memo{}, err
	}
	var prevAssignee string
	if p.IsOwner() && patch.Action == "assign" {
		_ = s.DB.QueryRowContext(ctx, "SELECT COALESCE(json_extract(issue_meta,'$.assignee'),'') FROM memos WHERE id=?", id).Scan(&prevAssignee)
	}
	m, err := s.updateMemoContext(ctx, p, id, MemoUpdateInput{}, &patch, identity)
	if err != nil {
		return Memo{}, err
	}
	if p.IsOwner() && patch.Action == "assign" && m.Issue.Assignee != "" && m.Issue.Assignee != "owner" && m.Issue.Assignee != prevAssignee && strings.Contains(m.Issue.Assignee, "#") {
		_, _, _ = s.SendCollabMessage(p, "owner", CollabSendSpec{
			To:   m.Issue.Assignee,
			Kind: "note",
			Body: fmt.Sprintf("已指派 Issue #%d 给你，可调用 issue/get(id=\"#%d\") 查看详情并推进。", m.Seq, m.Seq),
		})
	}
	if patch.Action == "close" || patch.Action == "released" || patch.Action == "reopen" || (patch.Action == "review" && m.Status == "done") {
		s.SyncIssueAXObservations(ctx, m)
	}
	return m, nil
}

func upsertRelation(list []IssueRelation, rel IssueRelation) ([]IssueRelation, error) {
	for i := range list {
		if list[i].Target == rel.Target {
			list[i].Kind = rel.Kind
			list[i].Seq = rel.Seq
			return list, nil
		}
	}
	if len(list) >= 30 {
		return nil, issueError("单个 Issue 最多关联 30 个其他事项")
	}
	return append(list, rel), nil
}

func removeRelation(list []IssueRelation, targetID string) []IssueRelation {
	out := list[:0]
	for _, r := range list {
		if r.Target != targetID {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *Store) updateIssueRelation(ctx context.Context, p Principal, rawSrcID string, patch IssuePatch, identity CollabReadOnlyIdentityInput) (Memo, error) {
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
	actor := "owner"
	if !eff.IsOwner() {
		res, iErr := s.ResolveCollabIdentityReadOnlyContext(ctx, eff, identity)
		if iErr != nil {
			return Memo{}, iErr
		}
		if res.State != "resolved" {
			return Memo{}, issueError("请先建立会话身份（collab/checkin），再操作 Issue")
		}
		actor = res.Worker.ID
	}

	srcID, err := s.resolveIssueID(ctx, rawSrcID)
	if err != nil {
		return Memo{}, err
	}
	dstID, err := s.resolveIssueID(ctx, patch.TargetID)
	if err != nil {
		return Memo{}, issueError("未找到要关联的目标 Issue")
	}
	if srcID == dstID {
		return Memo{}, issueError("不能将 Issue 关联到自身")
	}

	src, err := s.GetMemoContext(ctx, p, srcID)
	if err != nil {
		return Memo{}, err
	}
	dst, err := s.GetMemoContext(ctx, p, dstID)
	if err != nil {
		return Memo{}, err
	}

	var evAction, srcEvBody, dstEvBody string
	if patch.Action == "link" {
		fwd, inv, kErr := normalizeIssueRelationKind(patch.RelationKind)
		if kErr != nil {
			return Memo{}, kErr
		}
		var uErr error
		src.Issue.Relations, uErr = upsertRelation(src.Issue.Relations, IssueRelation{Kind: fwd, Target: dst.ID, Seq: dst.Seq})
		if uErr != nil {
			return Memo{}, uErr
		}
		dst.Issue.Relations, uErr = upsertRelation(dst.Issue.Relations, IssueRelation{Kind: inv, Target: src.ID, Seq: src.Seq})
		if uErr != nil {
			return Memo{}, uErr
		}
		evAction = "linked"
		srcEvBody = fmt.Sprintf("%s #%d", fwd, dst.Seq)
		dstEvBody = fmt.Sprintf("%s #%d", inv, src.Seq)
	} else {
		src.Issue.Relations = removeRelation(src.Issue.Relations, dst.ID)
		dst.Issue.Relations = removeRelation(dst.Issue.Relations, src.ID)
		evAction = "unlinked"
		srcEvBody = fmt.Sprintf("#%d", dst.Seq)
		dstEvBody = fmt.Sprintf("#%d", src.Seq)
	}

	now := max(time.Now().UnixMilli(), max(src.UpdatedAt, dst.UpdatedAt)+1)
	updActor := "owner"
	if !eff.IsOwner() {
		updActor = eff.Name
	}
	src.Issue.Events = nil
	dst.Issue.Events = nil
	srcRaw, err := json.Marshal(src.Issue)
	if err != nil {
		return Memo{}, err
	}
	dstRaw, err := json.Marshal(dst.Issue)
	if err != nil {
		return Memo{}, err
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Memo{}, err
	}
	defer tx.Rollback()
	r1, err := tx.ExecContext(ctx, `UPDATE memos SET updated_by_actor=?, updated_at=?, issue_meta=? WHERE id=? AND updated_at=?`,
		updActor, now, string(srcRaw), src.ID, src.UpdatedAt)
	if err != nil {
		return Memo{}, err
	}
	a1, _ := r1.RowsAffected()
	r2, err := tx.ExecContext(ctx, `UPDATE memos SET updated_by_actor=?, updated_at=?, issue_meta=? WHERE id=? AND updated_at=?`,
		updActor, now, string(dstRaw), dst.ID, dst.UpdatedAt)
	if err != nil {
		return Memo{}, err
	}
	a2, _ := r2.RowsAffected()
	if a1 != 1 || a2 != 1 {
		return Memo{}, issueError("关联的 Issue 已被并发修改，请刷新后重试")
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO issue_events(issue_id,actor,action,body,at) VALUES(?,?,?,?,?)", src.ID, actor, evAction, srcEvBody, now); err != nil {
		return Memo{}, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO issue_events(issue_id,actor,action,body,at) VALUES(?,?,?,?,?)", dst.ID, actor, evAction, dstEvBody, now); err != nil {
		return Memo{}, err
	}
	if err = tx.Commit(); err != nil {
		return Memo{}, err
	}
	src.UpdatedAt = now
	src.UpdatedByActor = updActor
	s.enrichIssueRelations(ctx, eff, &src)
	return src, nil
}

func (s *Store) enrichIssueRelations(ctx context.Context, eff Principal, m *Memo) {
	if len(m.Issue.Relations) == 0 {
		return
	}
	enriched := make([]IssueRelation, 0, len(m.Issue.Relations))
	for _, r := range m.Issue.Relations {
		target, err := scanMemoRow(s.DB.QueryRowContext(ctx, `SELECT `+memoSelectCols+` FROM memos WHERE id=?`, r.Target))
		if err != nil || !memoCanAccess(eff, target) {
			continue
		}
		r.Seq = target.Seq
		r.Title = target.Title
		r.Status = target.Status
		enriched = append(enriched, r)
	}
	m.Issue.Relations = enriched
}

type IssueDetail struct {
	Issue        Memo            `json:"issue"`
	Events       []IssueEvent    `json:"events"`
	NextBefore   int64           `json:"next_before,omitempty"`
	Observations []AXObservation `json:"observations,omitempty"`
}

func (s *Store) GetIssue(ctx context.Context, p Principal, id string, before int64) (IssueDetail, error) {
	id, err := s.resolveIssueID(ctx, id)
	if err != nil {
		return IssueDetail{}, err
	}
	eff, err := s.resolveMemoCaller(ctx, p)
	if err != nil {
		return IssueDetail{}, err
	}
	m, err := s.GetMemoContext(ctx, p, id)
	if err != nil {
		return IssueDetail{}, err
	}
	s.enrichIssueRelations(ctx, eff, &m)
	q := "SELECT seq,actor,action,body,at FROM issue_events WHERE issue_id=?"
	args := []any{id}
	if before > 0 {
		q += " AND seq<?"
		args = append(args, before)
	}
	rows, err := s.DB.QueryContext(ctx, q+" ORDER BY seq DESC LIMIT 101", args...)
	if err != nil {
		return IssueDetail{}, err
	}
	events := []IssueEvent{}
	for rows.Next() {
		var e IssueEvent
		if err = rows.Scan(&e.Seq, &e.Actor, &e.Action, &e.Body, &e.At); err != nil {
			rows.Close()
			return IssueDetail{}, err
		}
		events = append(events, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return IssueDetail{}, err
	}
	result := IssueDetail{Issue: m, Events: events}
	if len(events) > 100 {
		result.Events = events[:100]
		result.NextBefore = result.Events[99].Seq
	}
	if p.IsOwner() && before == 0 {
		result.Observations, err = s.IssueObservations(ctx, p, id)
	}
	return result, err
}
func (s *Store) applyIssuePatch(ctx context.Context, p Principal, m *Memo, base *MemoUpdateInput, a IssuePatch, identity CollabReadOnlyIdentityInput) error {
	actor := "owner"
	if !p.IsOwner() {
		res, err := s.ResolveCollabIdentityReadOnlyContext(ctx, p, identity)
		if err != nil {
			return err
		}
		if res.State != "resolved" {
			return issueError("请先建立会话身份（collab/checkin），再操作 Issue")
		}
		actor = res.Worker.ID
	}
	meta := &m.Issue
	closed := m.Status == "done" || m.Status == "archived"
	manage := p.IsOwner() || meta.Assignee == actor || (meta.Assignee == "" && m.AuthorActor == p.Name && (m.SourceWorker == "" || m.SourceWorker == actor))
	setStatus := func(v string) { base.Status = &v }
	appendEvent := func(action, body string) {
		meta.Events = append(meta.Events, IssueEvent{At: time.Now().UnixMilli(), Actor: actor, Action: action, Body: body})
	}
	clean := func(v string, max int) (string, error) { x, _, err := scrubAXUserText(v, max); return x, err }
	if a.Action == "comment" {
		var count int
		if err := s.DB.QueryRowContext(ctx, "SELECT count(*) FROM issue_events WHERE issue_id=? AND action='comment'", m.ID).Scan(&count); err != nil {
			return err
		}
		if count >= 2000 {
			return issueError("评论已达 2000 条，请新建关联 Issue；仍可处理或关闭当前事项")
		}
	}
	// Each operation has one state transition, serialized by the same row CAS
	// as the legacy memo update. Untrusted caller cannot set identity fields.
	switch a.Action {
	case "review":
		if !p.IsOwner() {
			return WithEffect(ErrDenied, EffectNone)
		}
		rawDecision := a.ReviewState
		if rawDecision == "" {
			rawDecision = a.Reason
		}
		decision, err := normalizeIssueReviewDecision(rawDecision)
		if err != nil {
			return err
		}
		note, err := clean(a.Evidence, 1000)
		if err != nil {
			return err
		}
		meta.ReviewState = decision
		switch decision {
		case "approved":
			if closed {
				meta.CloseReason = ""
				if meta.Assignee != "" {
					setStatus("triaged")
				} else {
					setStatus("open")
				}
			}
		case "deferred":
			if meta.Assignee != "" && meta.Assignee != "owner" {
				meta.Assignee = ""
			}
			if !closed && meta.FixCommit == "" {
				setStatus("open")
			}
		case "rejected":
			if note == "" {
				note = "主人审核：暂不纳入开发"
			}
			meta.CloseReason = "not_planned"
			meta.Evidence = note
			setStatus("done")
		}
		evBody := decision
		if note != "" {
			evBody += " " + note
		}
		appendEvent("reviewed", evBody)
	case "claim":
		if closed {
			return issueError("已关闭的 Issue 不能领取")
		}
		if !p.IsOwner() && (meta.ReviewState == "pending" || meta.ReviewState == "deferred" || meta.ReviewState == "rejected") {
			return issueError("该 Issue 尚未通过主人审核准入（当前审核状态：" + meta.ReviewState + "），请等待主人审核后再领取")
		}
		if meta.Assignee == actor {
			return nil
		}
		if meta.Assignee != "" {
			return issueError("Issue 已被领取：" + meta.Assignee)
		}
		meta.Assignee = actor
		setStatus("triaged")
		appendEvent("claimed", actor)
	case "assign":
		who := strings.TrimSpace(a.Assignee)
		if !p.IsOwner() {
			if who != "owner" || closed || (meta.Assignee != "" && meta.Assignee != actor) {
				return WithEffect(ErrDenied, EffectNone)
			}
		}
		if closed {
			return issueError("已关闭的 Issue 不能指派")
		}
		if who != "" && who != "owner" {
			var client string
			if err := s.DB.QueryRowContext(ctx, "SELECT actor FROM collab_workers WHERE id=? AND dismissed_at=0", who).Scan(&client); err != nil {
				return issueError("未找到可指派的会话")
			}
			target, err := s.CurrentPrincipalContext(ctx, Principal{Name: client})
			if err != nil || !memoCanAccess(target, *m) {
				return issueError("目标会话没有该 Issue 的工作区或节点权限，请调整事项范围或选择其他会话")
			}
		}
		if p.IsOwner() && who != "" && (meta.ReviewState == "pending" || meta.ReviewState == "deferred") {
			meta.ReviewState = "approved"
		}
		if meta.Assignee == who {
			return nil
		}
		meta.Assignee = who
		if who == "" && meta.FixCommit == "" {
			setStatus("open")
		} else {
			setStatus("triaged")
		}
		appendEvent("assigned", who)
	case "unclaim":
		if closed || !manage {
			return WithEffect(ErrDenied, EffectNone)
		}
		if meta.Assignee == "" {
			return nil
		}
		meta.Assignee = ""
		if meta.FixCommit == "" {
			setStatus("open")
		}
		appendEvent("unclaimed", "")
	case "comment":
		body, err := clean(a.Comment, 4000)
		if err != nil {
			return err
		}
		if body == "" {
			return issueError("评论不能为空")
		}
		appendEvent("comment", body)
	case "edit":
		if !manage {
			return WithEffect(ErrDenied, EffectNone)
		}
		base.Title = a.Title
		base.Body = a.Body
		base.Kind = a.Kind
		base.Workspace = a.Workspace
		base.Node = a.Node
		base.Cwd = a.Cwd
		base.WhenHint = a.WhenHint
		if a.Labels != nil {
			v, err := normalizeIssueLabels(*a.Labels)
			if err != nil {
				return err
			}
			meta.Labels = v
		}
		appendEvent("edited", "")
	case "ready":
		if closed || !manage || meta.Assignee == "" {
			return issueError("必须先领取开放的 Issue")
		}
		if !issueSHA.MatchString(a.FixCommit) {
			return issueError("需要完整的修复提交 SHA")
		}
		evidence, err := clean(a.Evidence, 4000)
		if err != nil {
			return err
		}
		if evidence == "" {
			return issueError("需要测试或验收证据")
		}
		meta.FixCommit = a.FixCommit
		meta.Evidence = evidence
		setStatus("triaged")
		appendEvent("ready", a.FixCommit+" "+evidence)
	case "close":
		if !manage {
			return WithEffect(ErrDenied, EffectNone)
		}
		if closed {
			return nil
		}
		reason := a.Reason
		if reason == "" {
			reason = "completed"
		}
		if reason != "completed" && reason != "duplicate" && reason != "not_planned" {
			return issueError("关闭原因必须为 completed|duplicate|not_planned")
		}
		if reason == "completed" && meta.FixCommit != "" {
			return issueError("代码事项需通过正式发布验收后关闭")
		}
		if reason != "completed" && !p.IsOwner() {
			return WithEffect(ErrDenied, EffectNone)
		}
		evidence, err := clean(a.Evidence, 4000)
		if err != nil {
			return err
		}
		if evidence == "" {
			if p.IsOwner() && reason == "completed" {
				evidence = "主人已处理完成"
			} else {
				return issueError("需要关闭依据；重复问题请写关联 Issue 编号")
			}
		}
		if reason == "not_planned" && meta.ReviewState == "pending" {
			meta.ReviewState = "rejected"
		}
		meta.CloseReason = reason
		meta.Evidence = evidence
		setStatus("done")
		appendEvent("closed", reason+" "+evidence)
	case "released":
		// This is an owner attestation, called by the release verifier only after
		// publication and ancestry checks. Agents cannot fabricate a release.
		if !p.IsOwner() {
			return WithEffect(ErrDenied, EffectNone)
		}
		if closed && meta.ReleaseTag == a.ReleaseTag && meta.ReleaseCommit == a.ReleaseCommit {
			return nil
		}
		if closed || meta.FixCommit == "" || a.FixCommit != meta.FixCommit || !issueVersion.MatchString(a.ReleaseTag) || !issueSHA.MatchString(a.ReleaseCommit) {
			return issueError("发布证据不匹配待发版事项")
		}
		meta.ReleaseTag = a.ReleaseTag
		meta.ReleaseCommit = a.ReleaseCommit
		meta.CloseReason = "completed"
		setStatus("done")
		appendEvent("released", a.ReleaseTag+" "+a.ReleaseCommit)
	case "reopen":
		if !manage {
			return WithEffect(ErrDenied, EffectNone)
		}
		if !closed && meta.FixCommit == "" {
			return nil
		}
		meta.FixCommit = ""
		meta.Evidence = ""
		meta.ReleaseTag = ""
		meta.ReleaseCommit = ""
		meta.CloseReason = ""
		if meta.ReviewState == "rejected" {
			meta.ReviewState = "pending"
		}
		if meta.Assignee != "" {
			setStatus("triaged")
		} else {
			setStatus("open")
		}
		appendEvent("reopened", "")
	default:
		return issueError(fmt.Sprintf("unknown issue action %q", a.Action))
	}
	return nil
}

func (s *Store) LinkAXObservationIssue(ctx context.Context, p Principal, obsID, issueID string) (AXObservation, error) {
	if !p.IsOwner() {
		return AXObservation{}, WithEffect(ErrDenied, EffectNone)
	}
	issueID, err := s.resolveIssueID(ctx, issueID)
	if err != nil {
		return AXObservation{}, err
	}
	m, err := s.GetMemoContext(ctx, p, issueID)
	if err != nil {
		return AXObservation{}, err
	}
	if m.Status == "done" || m.Status == "archived" {
		return AXObservation{}, issueError("请先重新打开目标 Issue")
	}
	seq, err := ParseAXObservationID(obsID)
	if err != nil {
		return AXObservation{}, err
	}
	unlock, err := s.lockAX(ctx)
	if err != nil {
		return AXObservation{}, err
	}
	defer unlock()
	obs, err := scanAXObservation(s.DB.QueryRowContext(ctx, "SELECT "+axSelectCols+" FROM ax_observations WHERE seq=?", seq))
	if err != nil {
		return AXObservation{}, err
	}
	if ref := obs.OwnerTriage.ResolutionRef; ref != "" && ref != m.ID {
		return AXObservation{}, issueError("反馈已归入其他 Issue")
	}
	if obs.OwnerTriage.Status == "dismissed" || obs.OwnerTriage.Status == "verified" {
		return AXObservation{}, issueError("请先重新打开反馈")
	}
	status := "accepted"
	return s.updateAXObservationTriageLocked(seq, AXTriagePatch{Status: &status, ResolutionRef: &m.ID})
}

// Only the owner may read raw observation evidence; an Issue claim grants no
// access to another caller's original AX trace.
func (s *Store) IssueObservations(ctx context.Context, p Principal, issueID string) ([]AXObservation, error) {
	if !p.IsOwner() {
		return nil, WithEffect(ErrDenied, EffectNone)
	}
	rows, err := s.DB.QueryContext(ctx, "SELECT "+axSelectCols+" FROM ax_observations WHERE json_extract(triage_json,'$.resolution_ref')=? ORDER BY seq DESC LIMIT 100", issueID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AXObservation{}
	for rows.Next() {
		o, e := scanAXObservation(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (s *Store) GetIssueObservation(ctx context.Context, p Principal, id string) (AXObservation, error) {
	if !p.IsOwner() {
		return AXObservation{}, WithEffect(ErrDenied, EffectNone)
	}
	seq, err := ParseAXObservationID(id)
	if err != nil {
		return AXObservation{}, err
	}
	return scanAXObservation(s.DB.QueryRowContext(ctx, "SELECT "+axSelectCols+" FROM ax_observations WHERE seq=?", seq))
}

type IssueAssignee struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Workspace string `json:"workspace,omitempty"`
	Node      string `json:"node,omitempty"`
}

func (s *Store) IssueAssignees(ctx context.Context, p Principal) ([]IssueAssignee, error) {
	if !p.IsOwner() {
		return nil, WithEffect(ErrDenied, EffectNone)
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT w.id,COALESCE(NULLIF(w.owner_alias,''),w.id),c.workspace,w.node FROM collab_workers w JOIN clients c ON c.name=w.actor WHERE c.revoked=0 AND w.dismissed_at=0 ORDER BY w.last_seen_at DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []IssueAssignee{{ID: "owner", Title: "我"}}
	for rows.Next() {
		var a IssueAssignee
		if err = rows.Scan(&a.ID, &a.Title, &a.Workspace, &a.Node); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Common owner list path: count filtered states in SQLite and fetch only one
// page of metadata. No decoding of bodies or histories of off-page Issues.
// OwnerOpenIssueCount is the same active-state count as the owner Issues
// list, without decoding list items or returning any private issue body.
func (s *Store) OwnerOpenIssueCount(ctx context.Context, p Principal) (int, error) {
	if !p.IsOwner() {
		return 0, ErrDenied
	}
	var count int
	err := s.DB.QueryRowContext(ctx, "SELECT count(*) FROM memos WHERE status IN ('open','triaged')").Scan(&count)
	return count, err
}

func (s *Store) listOwnerIssues(ctx context.Context, f MemoListFilter, status string, limit int, conditions []string, args []any) (MemoListResult, error) {
	if f.Label != "" {
		label := strings.ToLower(strings.TrimSpace(f.Label))
		conditions = append(conditions, "(kind=? OR EXISTS (SELECT 1 FROM json_each(issue_meta,'$.labels') WHERE value=?))")
		args = append(args, issueLabelKind(label), label)
	}
	if f.Assignee != "" {
		conditions = append(conditions, "json_extract(issue_meta,'$.assignee')=?")
		args = append(args, f.Assignee)
	}
	if f.ReviewState != "" && f.ReviewState != "all" {
		rs := strings.ToLower(strings.TrimSpace(f.ReviewState))
		if rs == "approved" {
			conditions = append(conditions, "COALESCE(json_extract(issue_meta,'$.review_state'),'') IN ('','approved')")
		} else {
			conditions = append(conditions, "COALESCE(json_extract(issue_meta,'$.review_state'),'')=?")
			args = append(args, rs)
		}
	}
	where := func(c []string) string {
		if len(c) == 0 {
			return ""
		}
		return " WHERE " + strings.Join(c, " AND ")
	}
	result := MemoListResult{Items: make([]Memo, 0, min(limit+1, 51)), Counts: map[string]int{"open": 0, "triaged": 0, "done": 0, "archived": 0}}
	if f.BeforeSeq == 0 {
		rows, err := s.DB.QueryContext(ctx, "SELECT status,count(*) FROM memos"+where(conditions)+" GROUP BY status", args...)
		if err != nil {
			return result, err
		}
		for rows.Next() {
			var st string
			var n int
			if err = rows.Scan(&st, &n); err != nil {
				rows.Close()
				return result, err
			}
			result.Counts[st] = n
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return result, err
		}
	}
	switch status {
	case "active":
		conditions = append(conditions, "status IN ('open','triaged')")
	case "closed":
		conditions = append(conditions, "status IN ('done','archived')")
	case "open", "triaged", "done", "archived":
		conditions = append(conditions, "status=?")
		args = append(args, status)
	}
	cols := strings.Replace(memoSelectCols, "title, body, when_hint", "title, '' AS body, when_hint", 1)
	args = append(args, limit+1)
	rows, err := s.DB.QueryContext(ctx, "SELECT "+cols+" FROM memos"+where(conditions)+" ORDER BY seq DESC LIMIT ?", args...)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		m, err := scanMemoRow(rows)
		if err != nil {
			return result, err
		}
		m.Issue.Events = nil
		result.Items = append(result.Items, m)
	}
	if err = rows.Err(); err != nil {
		return result, err
	}
	if len(result.Items) > limit {
		result.Items = result.Items[:limit]
		result.HasMore = true
		result.NextBeforeSeq = result.Items[limit-1].Seq
	}
	return result, nil
}
