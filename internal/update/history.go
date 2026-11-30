package update

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
)

var stableReleaseTag = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

type ReleaseNote struct {
	Version     string `json:"version"`
	Notes       string `json:"notes"`
	PublishedAt string `json:"published_at,omitempty"`
}
type ReleaseHistory struct {
	Releases []ReleaseNote `json:"releases"`
	Complete bool          `json:"complete"`
	Message  string        `json:"message,omitempty"`
}

// History is explicitly requested by the console. It is independent of the
// six-hour ETag discovery path and never changes the active upgrade candidate.
// GitHub list ordering is not a SemVer guarantee, so scan bounded pages and
// sort by numeric version, excluding drafts and prereleases.
func History(ctx context.Context, cfg Config, from, to string, limit int) (ReleaseHistory, error) {
	cfg = cfg.normalized()
	out := ReleaseHistory{Releases: []ReleaseNote{}}
	if limit < 1 || limit > 1000 {
		return out, fmt.Errorf("invalid history limit")
	}
	seen := map[string]bool{}
	const perPage = 100
	for page := 1; page <= 10; page++ {
		addr := fmt.Sprintf("%s/repos/%s/releases?per_page=%d&page=%d", cfg.APIBase, cfg.Repo, perPage, page)
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
		if e != nil {
			return out, e
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "magterm/"+NormalizeVersion(cfg.CurrentVersion))
		resp, e := cfg.Client.Do(req)
		if e != nil {
			return out, e
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return out, fmt.Errorf("读取更新历史失败: HTTP %d", resp.StatusCode)
		}
		var raw []struct {
			Tag        string `json:"tag_name"`
			Body       string `json:"body"`
			Published  string `json:"published_at"`
			Draft      bool   `json:"draft"`
			Prerelease bool   `json:"prerelease"`
		}
		e = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&raw)
		resp.Body.Close()
		if e != nil {
			return out, e
		}
		for _, r := range raw {
			if r.Draft || r.Prerelease || !stableReleaseTag.MatchString(r.Tag) || seen[r.Tag] {
				continue
			}
			v := NormalizeVersion(r.Tag)
			if _, ok := parseSemver(v); !ok {
				continue
			}
			if from != "" && !Newer(v, from) || to != "" && Newer(v, to) {
				continue
			}
			seen[r.Tag] = true
			body := strings.TrimSpace(r.Body)
			if len(body) > 48000 {
				body = string([]rune(body)[:min(len([]rune(body)), 12000)]) + "\n（说明过长，已截断；完整内容请查看 GitHub Release。）"
			}
			out.Releases = append(out.Releases, ReleaseNote{Version: v, Notes: body, PublishedAt: r.Published})
		}
		if len(raw) < perPage {
			out.Complete = true
			break
		}
	}
	sort.Slice(out.Releases, func(i, j int) bool { return Newer(out.Releases[i].Version, out.Releases[j].Version) })
	if !out.Complete {
		out.Message = "发布记录超过查询上限，当前列表可能不完整。"
	}
	if len(out.Releases) > limit {
		out.Releases = out.Releases[:limit]
		if from != "" {
			out.Complete = false
			out.Message = "跨版本说明超过显示上限，请查看 GitHub Release 完整历史。"
		}
	}
	if to != "" && !seen["v"+NormalizeVersion(to)] {
		out.Complete = false
		out.Message = "目标版本说明未出现在历史列表，请查看目标 Release。"
	}
	return out, nil
}
