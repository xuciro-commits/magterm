package engine

import (
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"unicode/utf8"
)

type EngineerPersona struct {
	Name   string
	Gender string
}

var engineerRoster = []EngineerPersona{
	{Name: "林知夏", Gender: "female"},
	{Name: "陆川", Gender: "male"},
	{Name: "苏晚晴", Gender: "female"},
	{Name: "周叙白", Gender: "male"},
	{Name: "沈清禾", Gender: "female"},
	{Name: "陈予泽", Gender: "male"},
	{Name: "唐棠", Gender: "female"},
	{Name: "顾言", Gender: "male"},
	{Name: "宋知微", Gender: "female"},
	{Name: "程野", Gender: "male"},
	{Name: "叶蓁", Gender: "female"},
	{Name: "许嘉树", Gender: "male"},
	{Name: "陈瑶", Gender: "female"},
	{Name: "沈括", Gender: "male"},
	{Name: "许诺", Gender: "female"},
	{Name: "江牧", Gender: "male"},
	{Name: "姜宁", Gender: "female"},
	{Name: "林远", Gender: "male"},
	{Name: "顾清浅", Gender: "female"},
	{Name: "谢景行", Gender: "male"},
	{Name: "周予安", Gender: "female"},
	{Name: "宋凛", Gender: "male"},
	{Name: "温书意", Gender: "female"},
	{Name: "韩牧之", Gender: "male"},
	{Name: "孟听澜", Gender: "female"},
	{Name: "裴知行", Gender: "male"},
	{Name: "秦语桐", Gender: "female"},
	{Name: "赵清源", Gender: "male"},
	{Name: "夏星眠", Gender: "female"},
	{Name: "梁怀瑾", Gender: "male"},
	{Name: "方知意", Gender: "female"},
	{Name: "闻人策", Gender: "male"},
	{Name: "乔安然", Gender: "female"},
	{Name: "贺云舟", Gender: "male"},
	{Name: "谢明姝", Gender: "female"},
	{Name: "纪明远", Gender: "male"},
}

func normalizeEngineerGender(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "female", "f", "woman", "girl", "女", "女性", "女工程师":
		return "female"
	case "male", "m", "man", "boy", "男", "男性", "男工程师":
		return "male"
	default:
		return ""
	}
}

func rosterGenderForName(name string) string {
	for _, p := range engineerRoster {
		if strings.EqualFold(p.Name, name) {
			return p.Gender
		}
	}
	return ""
}

func cleanEngineerName(raw string) string {
	v := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if v == "" || utf8.RuneCountInString(v) > 20 {
		return ""
	}
	if strings.ContainsAny(v, "#*@/\\:\r\n\t") {
		return ""
	}
	switch strings.ToLower(v) {
	case "owner", "admin", "local-admin", "all", "主人", "手机端", "全部", "全部工牌", "全部会话":
		return ""
	}
	return v
}

func (r *CollabRuntime) isEngineerNameTakenLocked(excludeWorkerID, candidate string) bool {
	cand := strings.ToLower(strings.TrimSpace(candidate))
	if cand == "" {
		return true
	}
	for id, w := range r.workers {
		if w == nil || id == excludeWorkerID || w.DismissedAt > 0 {
			continue
		}
		if strings.ToLower(strings.TrimSpace(w.EngineerName)) == cand ||
			strings.ToLower(strings.TrimSpace(w.OwnerAlias)) == cand ||
			strings.ToLower(strings.TrimSpace(w.Actor)) == cand {
			return true
		}
	}
	return false
}

func (r *CollabRuntime) assignDefaultPersonaLocked(excludeWorkerID, seed string, preferGender string) EngineerPersona {
	wantG := normalizeEngineerGender(preferGender)
	h := fnv.New32a()
	_, _ = h.Write([]byte(seed))
	start := (r.personaCursor + int(h.Sum32()%uint32(len(engineerRoster)))) % len(engineerRoster)
	r.personaCursor = (r.personaCursor + 1) % len(engineerRoster)

	for pass := 0; pass < 2; pass++ {
		for i := 0; i < len(engineerRoster); i++ {
			p := engineerRoster[(start+i)%len(engineerRoster)]
			if pass == 0 && wantG != "" && p.Gender != wantG {
				continue
			}
			if !r.isEngineerNameTakenLocked(excludeWorkerID, p.Name) {
				return p
			}
		}
	}
	for suffix := 2; suffix < 1000; suffix++ {
		base := engineerRoster[start%len(engineerRoster)]
		if wantG != "" {
			for _, p := range engineerRoster {
				if p.Gender == wantG {
					base = p
					break
				}
			}
		}
		cand := fmt.Sprintf("%s%d", base.Name, suffix)
		if !r.isEngineerNameTakenLocked(excludeWorkerID, cand) {
			return EngineerPersona{Name: cand, Gender: base.Gender}
		}
	}
	return EngineerPersona{Name: "林知夏", Gender: "female"}
}

// applyCheckinPersonaLocked adopts an AI's self-chosen developer name if valid
// and non-colliding; otherwise keeps or assigns a unique roster name.
func (r *CollabRuntime) applyCheckinPersonaLocked(w *CollabWorker, reqName, reqGender string) {
	if w == nil {
		return
	}
	g := normalizeEngineerGender(reqGender)
	clean := cleanEngineerName(reqName)
	if clean != "" && !r.isEngineerNameTakenLocked(w.ID, clean) {
		w.EngineerName = clean
		if g != "" {
			w.EngineerGender = g
		} else if rg := rosterGenderForName(clean); rg != "" {
			w.EngineerGender = rg
		} else if w.EngineerGender == "" {
			w.EngineerGender = "female"
		}
		return
	}
	if w.EngineerName == "" {
		p := r.assignDefaultPersonaLocked(w.ID, w.ID, g)
		w.EngineerName = p.Name
		w.EngineerGender = p.Gender
	} else if g != "" {
		w.EngineerGender = g
	}
}

func (s *Store) SetWorkerPersona(workerID string, engineerName, engineerGender, ownerAlias *string) (CollabWorker, error) {
	s.Collab.mu.Lock()
	s.Collab.initLocked()
	w, ok := s.Collab.workers[strings.TrimSpace(workerID)]
	if !ok || w.DismissedAt > 0 {
		s.Collab.mu.Unlock()
		return CollabWorker{}, ErrNotFound
	}
	if engineerGender != nil {
		if g := normalizeEngineerGender(*engineerGender); g != "" {
			w.EngineerGender = g
		}
	}
	if engineerName != nil {
		raw := strings.TrimSpace(*engineerName)
		if raw == "" {
			p := s.Collab.assignDefaultPersonaLocked(w.ID, w.ID, w.EngineerGender)
			w.EngineerName = p.Name
			if engineerGender == nil || normalizeEngineerGender(*engineerGender) == "" {
				w.EngineerGender = p.Gender
			}
		} else {
			clean := cleanEngineerName(raw)
			if clean == "" {
				s.Collab.mu.Unlock()
				return CollabWorker{}, WithEffect(errors.New("工程师姓名格式无效（不超过 20 字且不含 #*@/ 等保留字符）"), EffectNone)
			}
			if s.Collab.isEngineerNameTakenLocked(w.ID, clean) {
				s.Collab.mu.Unlock()
				return CollabWorker{}, WithEffect(fmt.Errorf("工程师姓名「%s」已被其他在岗工牌使用，请换一个名字", clean), EffectNone)
			}
			w.EngineerName = clean
			if (engineerGender == nil || normalizeEngineerGender(*engineerGender) == "") && rosterGenderForName(clean) != "" {
				w.EngineerGender = rosterGenderForName(clean)
			}
			if w.EngineerGender == "" {
				w.EngineerGender = "female"
			}
		}
	}
	if ownerAlias != nil {
		w.OwnerAlias = truncateCollabLine(*ownerAlias, 32)
		if w.OwnerAlias != "" {
			w.OnboardReminds = 0
		}
	}
	w.DisplayTitle = formatWorkerTitle(*w)
	cp := *w
	s.Collab.bumpBoardLocked()
	s.Collab.mu.Unlock()
	s.saveCollabWorker(cp)
	return cp, nil
}

func (r *CollabRuntime) resolveWorkerByEngineerNameLocked(target string, now int64) (*CollabWorker, error) {
	cand := strings.ToLower(strings.TrimSpace(target))
	if cand == "" {
		return nil, nil
	}
	activeWaiterSet := map[string]bool{}
	for _, wt := range r.waiters {
		if wt.workerID != "" && wt.listening {
			activeWaiterSet[wt.workerID] = true
		}
	}
	var online, offline []*CollabWorker
	for _, w := range r.workers {
		if w == nil || w.DismissedAt > 0 {
			continue
		}
		if strings.ToLower(strings.TrimSpace(w.EngineerName)) == cand ||
			(w.OwnerAlias != "" && strings.ToLower(strings.TrimSpace(w.OwnerAlias)) == cand) {
			if r.computeWorkerStateLocked(w, activeWaiterSet[w.ID], now) == "offline" {
				offline = append(offline, w)
			} else {
				online = append(online, w)
			}
		}
	}
	if len(online) == 1 {
		return online[0], nil
	}
	if len(online) > 1 {
		return nil, WithEffect(fmt.Errorf("姓名「%s」匹配多个在岗工牌，请指定具体工牌 ID", target), EffectNone)
	}
	if len(offline) == 1 {
		return offline[0], nil
	}
	if len(offline) > 1 {
		return nil, WithEffect(fmt.Errorf("姓名「%s」匹配多个历史工牌，请指定具体工牌 ID", target), EffectNone)
	}
	return nil, nil
}
