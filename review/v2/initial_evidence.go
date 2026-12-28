package v2

import (
	"context"
	"slices"
	"sync"
)

func (r *reviewRun) initialEvidenceForAgent(ctx context.Context, id int, diffs []change, budget int) *agentEvidence {
	if r.options.Profile != ProfileFCRSA {
		return r.gatherInitialEvidence(ctx, diffs, budget)
	}
	type key struct{ groupID, budget int }
	load := sync.OnceValue(func() *agentEvidence { return r.gatherInitialEvidence(ctx, diffs, budget) })
	get, _ := r.initialEvidenceCache.LoadOrStore(key{groupID: id, budget: budget}, load)
	cached := get.(func() *agentEvidence)()
	agentCopy := *cached
	// A follow-up read can replace or remove windows. Their existing source
	// lines are read-only, but each agent owns the window slice itself.
	agentCopy.windows = slices.Clone(cached.windows)
	return &agentCopy
}
