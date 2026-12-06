package capmine

import (
	"fmt"
	"strings"
)

// FormatMarkdown renders a concise, owner-reviewable summary of the mining report
// (<= 10 candidate cards, 3-minute review target, zero raw command/secret leakage).
func FormatMarkdown(r Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Capability Mining 离线反审报告\n\n")
	fmt.Fprintf(&b, "- **快照规模**：总任务 `%d`（绑定工牌 `%d` / 未绑定 `%d` / 识别动作 `%d` / MCP 任务 `%v`）\n",
		r.Snapshot.TotalJobs, r.Snapshot.BoundJobs, r.Snapshot.UnboundJobs, r.Snapshot.RecognizedJobs, optionalCount(r.Snapshot.MCPJobsCount))
	fmt.Fprintf(&b, "- **扫描性能**：耗时 `%dms`，结束时进程堆内存 `%d KiB`\n", r.ScanElapsedMs, r.HeapAllocAfterBytes/1024)
	fmt.Fprintf(&b, "- **治理收敛**：待审候选 `%d` 张，自否决反例 `%d` 项，已拒/已抑制指纹 `%d` 项\n\n",
		len(r.Candidates), len(r.VetoedCandidates), r.SuppressedCount)

	fmt.Fprintf(&b, "- **范围**：全部工作区任务；审核抑制工作区 %q\n", r.Snapshot.ReviewWorkspace)
	if rm := r.Snapshot.RouteMetrics; rm != nil {
		fmt.Fprintf(&b, "- **路由与长任务观测**（保留句柄生命周期累计；窗口增量未知）：句柄 `%d`（绑定 `%d` / 高重试 `%d`）· 总调用 `%d`（执行 `%d` / 续读 `%d` / 失败 `%d`）· 等待 `%dms` · 宿主 Token `%s`\n",
			rm.TaskHandles, rm.BoundHandles, rm.HighRetryTasks, rm.TotalCalls, rm.ExecuteCalls, rm.ResumeCalls, rm.FailedCalls, rm.WaitedMs, rm.ModelTokens)
	}
	if len(r.Snapshot.UnavailableSources) > 0 {
		fmt.Fprintf(&b, "- **不可用数据源**：%s\n", strings.Join(r.Snapshot.UnavailableSources, ", "))
	}
	pf := r.Views.Friction.PythonFriction
	fmt.Fprintf(&b, "## 一、摩擦与突发折叠视图（可逆摘要）\n\n")
	fmt.Fprintf(&b, "- **连续同动作突发（≥3 跳）**：共 `%d` 段\n", r.Views.Friction.BurstTotal)
	fmt.Fprintf(&b, "- **Python / 原地改写归因**：Heredoc 共 `%d` 条 → 纯只读查询 `%d` 条、文件改写 `%d` 条（成功 `%d` / 纯补丁失败 `%d` / 含测试未确定归因 `%d`）；`sed -i` `%d` 条（失败 `%d`）\n\n",
		pf.TotalHeredocJobs, pf.InspectReadOnlyJobs, pf.PatchWriteJobs, pf.PatchWriteSucceeded, pf.PatchErrorFailed, pf.PatchWithTestAmbiguous, pf.SedInplaceJobs, pf.SedInplaceFailed)

	fmt.Fprintf(&b, "## 二、待审高价值候选卡（≤10）\n\n")
	if len(r.Candidates) == 0 {
		b.WriteString("（当前窗口无新增待审候选）\n\n")
	}
	for i, c := range r.Candidates {
		fmt.Fprintf(&b, "### %d. [%s · %s] %s (`%s`)\n", i+1, c.EvidenceGrade, c.RecommendedTier, c.Title, c.Fingerprint)
		fmt.Fprintf(&b, "- **方向与支持度**：`%s` · 支持样本 `%d` · 作用域 `%d` · 代表步骤 `%s`\n",
			c.Direction, c.SupportSamples, c.DistinctScopes, strings.Join(c.RepresentativeSteps, " -> "))
		fmt.Fprintf(&b, "- **五级落位理由**：%s\n", c.TierRationale)
		fmt.Fprintf(&b, "- **观察成本**：%s\n", FormatCost(c.Cost))
		for _, rev := range c.ReverseLookup {
			fmt.Fprintf(&b, "- **既有能力反查**：`[%s]` `%s` (%s) — %s\n", rev.Layer, rev.AssetID, rev.Status, rev.Summary)
		}
		for _, ce := range c.Counterexamples {
			fmt.Fprintf(&b, "- **反例与边界记录**：`%s` (%s) — %s\n", ce.Rule, ce.Disposition, ce.Reason)
		}
		if len(c.EvidenceShortIDs) > 0 {
			fmt.Fprintf(&b, "- **本机脱敏任务索引**：`%s`\n", strings.Join(c.EvidenceShortIDs, "`, `"))
		}
		b.WriteString("\n")
	}

	if len(r.AssetMetabolism) > 0 {
		fmt.Fprintf(&b, "## 三、已沉淀资产代谢健康度\n\n")
		for _, a := range r.AssetMetabolism {
			fmt.Fprintf(&b, "- **`%s`** (`%s`)：命中 `%d` · 失败 `%d` · 手写绕过 `%d` → **%s**（%s）\n",
				a.AssetID, a.Tier, a.Hits, a.Failures, a.ManualBypasses, a.Status, a.Advice)
		}
	}
	return b.String()
}

func optionalCount(n *int) any {
	if n == nil {
		return "unknown"
	}
	return *n
}

func FormatCost(c CostVector) string {
	return fmt.Sprintf("任务 %d | 解析动作 %d | 任务时长之和 %dms | spec %dB | 失败任务 %d | 未决 %d | 宿主调用 %s | Token %s | 可节省成本 %s", c.ObservedJobs, c.ParsedAtoms, c.JobDurationSumMs, c.SpecBytes, c.FailedJobs, c.UnresolvedJobs, c.HostCalls, c.TokenCost, c.AvoidableCost)
}
