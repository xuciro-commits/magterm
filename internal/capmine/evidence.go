package capmine

// Terminal state, parsed spec and execution evidence are different facts.
func (j NormalizedJob) terminal() bool {
	switch j.State {
	case "succeeded", "failed", "canceled", "cancelled", "timed_out", "lost", "interrupted":
		return true
	default:
		return false
	}
}
func (j NormalizedJob) failed() bool {
	return j.terminal() && (j.State != "succeeded" || (j.HasExitCode && j.ExitCode != 0))
}
func hasFamily(j NormalizedJob, family string) bool {
	for _, a := range j.Atoms {
		if a.Family == family {
			return true
		}
	}
	return false
}

type jobEvidence struct {
	seen            map[int]bool
	scopes, workers map[string]bool
	cost            CostVector
}

func newEvidence() *jobEvidence {
	return &jobEvidence{seen: map[int]bool{}, scopes: map[string]bool{}, workers: map[string]bool{}, cost: CostVector{TokenCost: "unknown", HostCalls: "unknown", AvoidableCost: "unknown"}}
}
func (e *jobEvidence) add(index int, j NormalizedJob) {
	if e.seen[index] {
		return
	}
	e.seen[index] = true
	e.scopes[j.Scope] = true
	if j.BoundWorker != "" {
		e.workers[j.BoundWorker] = true
	}
	e.cost.ObservedJobs++
	e.cost.ParsedAtoms += len(j.Atoms)
	e.cost.SpecBytes += j.SpecBytes
	e.cost.JobDurationSumMs += j.DurationMs
	if j.failed() {
		e.cost.FailedJobs++
	}
	if !j.terminal() {
		e.cost.UnresolvedJobs++
	}
}
