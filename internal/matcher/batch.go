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
}

// MatchBatch is all-or-nothing when strict is true. Otherwise it preserves
// successful deterministic reservations and reports requests that must queue.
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
	for _, req := range ordered {
		current := Matcher{Graph: m.Graph, Reserved: reserved}
		result, err := current.Match(req)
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
	return out, nil
}
