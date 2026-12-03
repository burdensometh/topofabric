package matcher

import (
	"fmt"
	"sort"

	"topofabric/internal/model"
)

type BatchResult struct {
	Results  map[string]Result `json:"results"`
	Failed   map[string]string `json:"failed"`
	Reserved map[string]string `json:"reserved"`
	// Stats reports candidate-group reuse for this batch. Nil only for zero
	// requests; populated whenever the batch solver ran.
	Stats *BatchStats `json:"stats,omitempty"`
}

// MatchBatch processes a consecutive queue-reconfiguration batch. Requests are
// ordered deterministically (largest Count first, then Request ID) before
// processing; every successful match reserves its functions into the shared
// map so later requests see the occupancy of earlier items exactly as the
// legacy per-request loop did.
//
// Candidate groupings are enumerated once per ConstraintKey and reused across
// requests with identical hard constraints (see ReusingMatcher). Each request
// still selects against the live reservations, so its choice is identical to
// the old exhaustive-order solver run sequentially. When strict is true the
// first failure aborts the batch; otherwise successful reservations are kept
// and failing requests are reported in Failed with their distinguishable
// reason text.
func (m Matcher) MatchBatch(requests []model.Request, strict bool) (BatchResult, error) {
	ordered := append([]model.Request(nil), requests...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Count != ordered[j].Count {
			return ordered[i].Count > ordered[j].Count
		}
		return ordered[i].ID < ordered[j].ID
	})
	reserved := map[string]string{}
	for k, v := range m.Reserved {
		reserved[k] = v
	}
	out := BatchResult{Results: map[string]Result{}, Failed: map[string]string{}, Reserved: reserved}
	planner := NewReusingMatcher(m.Graph)
	for _, req := range ordered {
		result, err := planner.Match(req, reserved)
		if err != nil {
			out.Failed[req.ID] = err.Error()
			if strict {
				return BatchResult{}, fmt.Errorf("request %s: %w", req.ID, err)
			}
			continue
		}
		if err := Reserve(reserved, req.ID, result.FunctionIDs); err != nil {
			return BatchResult{}, err
		}
		out.Results[req.ID] = result
	}
	stats := planner.Stats
	out.Stats = &stats
	return out, nil
}
