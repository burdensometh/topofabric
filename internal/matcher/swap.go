package matcher

import (
	"errors"
	"fmt"
	"sort"
	"topofabric/internal/model"
)

// SwapResult is the deterministic outcome of a one-for-one device replacement.
// Kept is the surviving part of the original allocation, Incoming is the new
// device, and FunctionIDs is the complete new group in sorted order (the same
// shape Result.FunctionIDs has for a fresh match).
type SwapResult struct {
	Incoming    string         `json:"incoming"`
	Kept        []string       `json:"kept"`
	FunctionIDs []string       `json:"function_ids"`
	Score       Score          `json:"score"`
	Considered  int            `json:"considered"`
	Rejected    map[string]int `json:"rejected"`
}

// MatchSwap chooses the best replacement for the single victim absent from
// kept. kept are the healthy devices the workload keeps; current is every
// function currently held by the allocation (kept plus the victim) and is
// never eligible as an incoming device. Candidates reserved by any other
// allocation are excluded through m.Reserved. The assembled group must satisfy
// every constraint of req exactly as a fresh Match would.
func (m Matcher) MatchSwap(req model.Request, kept, current []string) (SwapResult, error) {
	if err := req.Validate(); err != nil {
		return SwapResult{}, err
	}
	if m.Graph == nil {
		return SwapResult{}, errors.New("nil topology")
	}
	if len(kept) == 0 {
		return SwapResult{}, errors.New("replacement requires at least one kept device")
	}
	if req.Count != len(kept)+1 {
		return SwapResult{}, fmt.Errorf("replacement group size %d does not match request count %d", len(kept)+1, req.Count)
	}
	if err := m.validateKept(kept, req); err != nil {
		return SwapResult{}, err
	}
	currentSet := idSet(current)
	keptSet := idSet(kept)
	if len(keptSet) != len(kept) {
		return SwapResult{}, errors.New("kept devices contain duplicates")
	}
	best := SwapResult{Kept: append([]string(nil), kept...), Rejected: map[string]int{}}
	found := false
	for _, id := range m.Graph.OrderedHealthy(req.PreferredNUMA) {
		if currentSet[id] {
			best.Rejected["current-allocation"]++
			continue
		}
		if owner := m.Reserved[id]; owner != "" {
			best.Rejected["reserved"]++
			continue
		}
		if reason := m.eligible(m.Graph.Functions[id], req); reason != "" {
			best.Rejected[reason]++
			continue
		}
		group := append(append([]string(nil), kept...), id)
		if !m.swapGroupValid(group, req) {
			best.Rejected["group-constraint"]++
			continue
		}
		closed, err := m.Graph.Closure(group, req.IncludePF)
		if err != nil {
			return SwapResult{}, err
		}
		score := m.score(closed, req)
		best.Considered++
		if !found || less(score, best.Score) {
			found = true
			best.Incoming = id
			best.FunctionIDs = append([]string(nil), closed...)
			best.Score = score
		}
	}
	if !found {
		return SwapResult{}, fmt.Errorf("%w: no replacement for kept=%v rejected=%v", ErrNoMatch, sortedCopy(kept), best.Rejected)
	}
	best.Kept = append([]string(nil), kept...)
	return best, nil
}

// CheckSwap validates an operator-selected incoming device against the same
// rules MatchSwap uses for auto-selection. It returns the scored new group when
// the candidate is usable.
func (m Matcher) CheckSwap(req model.Request, kept, current []string, incoming string) (SwapResult, error) {
	if err := req.Validate(); err != nil {
		return SwapResult{}, err
	}
	if m.Graph == nil {
		return SwapResult{}, errors.New("nil topology")
	}
	if incoming == "" {
		return SwapResult{}, errors.New("incoming device id required")
	}
	if len(kept) == 0 {
		return SwapResult{}, errors.New("replacement requires at least one kept device")
	}
	if req.Count != len(kept)+1 {
		return SwapResult{}, fmt.Errorf("replacement group size %d does not match request count %d", len(kept)+1, req.Count)
	}
	if err := m.validateKept(kept, req); err != nil {
		return SwapResult{}, err
	}
	f, ok := m.Graph.Functions[incoming]
	if !ok {
		return SwapResult{}, fmt.Errorf("incoming function %s absent from inventory", incoming)
	}
	for _, id := range current {
		if id == incoming {
			return SwapResult{}, fmt.Errorf("incoming %s is already part of the allocation", incoming)
		}
	}
	if owner := m.Reserved[incoming]; owner != "" {
		return SwapResult{}, fmt.Errorf("incoming %s reserved by %s", incoming, owner)
	}
	if reason := m.eligible(f, req); reason != "" {
		return SwapResult{}, fmt.Errorf("incoming %s fails constraint %s", incoming, reason)
	}
	group := append(append([]string(nil), kept...), incoming)
	if !m.swapGroupValid(group, req) {
		return SwapResult{}, fmt.Errorf("replacement group %v violates request constraints", sortedCopy(group))
	}
	closed, err := m.Graph.Closure(group, req.IncludePF)
	if err != nil {
		return SwapResult{}, err
	}
	return SwapResult{
		Incoming:    incoming,
		Kept:        append([]string(nil), kept...),
		FunctionIDs: append([]string(nil), closed...),
		Score:       m.score(closed, req),
		Considered:  1,
		Rejected:    map[string]int{},
	}, nil
}

// validateKept ensures the surviving devices exist, are healthy and already
// satisfy the pairwise placement constraints among themselves.
func (m Matcher) validateKept(kept []string, req model.Request) error {
	for _, id := range kept {
		f, ok := m.Graph.Functions[id]
		if !ok {
			return fmt.Errorf("kept function %s absent from inventory", id)
		}
		if f.Health != model.Healthy {
			return fmt.Errorf("kept function %s is %s and cannot be retained", id, f.Health)
		}
	}
	if !pairwiseGroupValid(m.Graph, kept, req) {
		return fmt.Errorf("kept devices %v no longer satisfy the group constraints", sortedCopy(kept))
	}
	// IOMMU closure is a property of the complete new group, so it is checked
	// by swapGroupValid once the incoming device is assembled; the kept subset
	// is intentionally one device short.
	return nil
}

// swapGroupValid applies the exact whole-group checks used by fresh matching,
// including the count equality and IOMMU closure.
func (m Matcher) swapGroupValid(group []string, req model.Request) bool {
	if len(group) != req.Count {
		return false
	}
	if !pairwiseGroupValid(m.Graph, group, req) {
		return false
	}
	if req.RequireSameIOMMU {
		return m.Graph.ValidateIOMMUClosure(group) == nil
	}
	return true
}

func idSet(ids []string) map[string]bool {
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out
}

func sortedCopy(ids []string) []string {
	out := append([]string(nil), ids...)
	sort.Strings(out)
	return out
}
