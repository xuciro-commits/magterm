package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"magterm/internal/capmine"
	"magterm/internal/engine"
)

func loadTrackedAssets(repoRoot, assetsFile string) ([]capmine.TrackedAsset, error) {
	var assets []capmine.TrackedAsset
	if strings.TrimSpace(assetsFile) != "" {
		raw, err := os.ReadFile(assetsFile)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &assets); err != nil {
			return nil, err
		}
		return assets, nil
	}
	if strings.TrimSpace(repoRoot) == "" {
		return nil, nil
	}
	defaults := []struct {
		file     string
		tier     string
		replaces []string
	}{
		{"verified-transfer.mjs", "L3_script", []string{"file.transfer", "file.checksum"}},
		{"repo-ci-snapshot.mjs", "L3_script", []string{"git.status", "gh.run_list"}},
		{"safe-patch.mjs", "L3_script", []string{"py.patch_write"}},
	}
	for _, d := range defaults {
		p := filepath.Join(repoRoot, "scripts", d.file)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			assets = append(assets, capmine.TrackedAsset{
				ID:               "scripts/" + d.file,
				Tier:             d.tier,
				MatchSubstrings:  []string{d.file},
				ReplacesFamilies: d.replaces,
			})
		}
	}
	return assets, nil
}

func runCapabilityMine(args []string) error {
	f := flag.NewFlagSet("capability-mine", flag.ContinueOnError)
	dbPath := f.String("db", filepath.Join(engine.DefaultDir(), "magterm.db"), "只读扫描的 SQLite 数据库路径")
	repoRoot := f.String("repo", "", "可选仓库根目录（用于反查既有 scripts 并自动追踪已沉淀资产代谢）")
	assetsFile := f.String("assets-file", "", "可选 JSON 文件路径（自定义追踪的已沉淀资产清单）")
	sinceMs := f.Int64("since-ms", 0, "仅扫描该毫秒时间戳之后的增量任务")
	untilMs := f.Int64("until-ms", 0, "仅扫描该毫秒时间戳之前的任务")
	maxCand := f.Int("max-candidates", 8, "收敛输出的最大候选卡数（1..10）")
	markdown := f.Bool("markdown", false, "输出人类可读的精简审阅报告")
	submitReview := f.Bool("submit-review", false, "将可行动高价值候选按待审核态（pending）投递至本机 Issues")
	includeL1 := f.Bool("include-l1", false, "投递待审时包含 L1 既有能力发现提示项")
	workspace := f.String("workspace", "magterm", "投递至 Issues 与指纹抑制的作用域工作区")
	if err := f.Parse(args); err != nil {
		return err
	}

	knownAssets, err := loadTrackedAssets(*repoRoot, *assetsFile)
	if err != nil {
		return err
	}

	rep, err := capmine.Mine(context.Background(), capmine.ScanOptions{
		DBPath:        *dbPath,
		RepoRoot:      *repoRoot,
		Workspace:     strings.TrimSpace(*workspace),
		SinceMs:       *sinceMs,
		UntilMs:       *untilMs,
		MaxCandidates: *maxCand,
		KnownAssets:   knownAssets,
	})
	if err != nil {
		return err
	}

	if *submitReview {
		if slices.Contains(rep.Snapshot.UnavailableSources, "memos") {
			return fmt.Errorf("审核抑制数据不可用，拒绝自动投递")
		}
		remote, rErr := localRemote(false)
		if rErr != nil {
			return rErr
		}
		var submitted []map[string]any
		for _, c := range rep.Candidates {
			if c.Vetoed {
				continue
			}
			if c.RecommendedTier == "L1_discovery" && !*includeL1 {
				continue
			}
			kind := "idea"
			labels := []string{"capmine", strings.ToLower(c.EvidenceGrade), strings.ReplaceAll(strings.ToLower(c.RecommendedTier), "_", "-")}
			if c.Direction == "negative_friction" {
				kind = "ops"
				labels = append(labels, "friction")
			}
			body := fmt.Sprintf(
				"【能力挖掘待审候选 · %s · %s】\n- 行为族：%s\n- 支持样本：%d（作用域：%d）\n- 代表步骤：%s\n- 五级落位理由：%s\n- 观察成本：%s\n- 候选指纹：%s",
				c.EvidenceGrade, c.RecommendedTier, c.BehaviorFamily,
				c.SupportSamples, c.DistinctScopes,
				strings.Join(c.RepresentativeSteps, " -> "),
				c.TierRationale,
				capmine.FormatCost(c.Cost),
				c.Fingerprint,
			)
			payload, _ := json.Marshal(map[string]any{
				"request_id":            "capmine-" + c.Fingerprint,
				"title":                 "[能力挖掘候选] " + c.Title,
				"body":                  body,
				"kind":                  kind,
				"labels":                labels,
				"workspace":             strings.TrimSpace(*workspace),
				"review_state":          "pending",
				"candidate_fingerprint": c.Fingerprint,
			})
			rawResp, pErr := remote.Request(context.Background(), "POST", "/api/v1/issues", strings.NewReader(string(payload)))
			if pErr != nil {
				return pErr
			}
			var out map[string]any
			_ = json.Unmarshal(rawResp, &out)
			submitted = append(submitted, out)
		}
		if *markdown {
			fmt.Print(capmine.FormatMarkdown(rep))
			fmt.Printf("\n已同步待审候选至本机 Issues：%d 项\n", len(submitted))
			return nil
		}
		return printJSON(map[string]any{
			"report":    rep,
			"submitted": submitted,
		})
	}

	if *markdown {
		fmt.Print(capmine.FormatMarkdown(rep))
		return nil
	}
	return printJSON(rep)
}
