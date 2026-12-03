package matcher

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"topofabric/internal/model"
	"topofabric/internal/topology"
)

var ErrNoMatch = errors.New("no device group satisfies request")

// NoMatchError carries the distinguish-able reasons why a request could not be
// placed. It wraps ErrNoMatch so errors.Is(err, ErrNoMatch) keeps working,
// while callers can inspect Rejected (per-reason function/group counts) and
// the stable ReasonCodes.
type NoMatchError struct {
	RequestID  string         `json:"request_id,omitempty"`
	Eligible   int            `json:"eligible"`
	Considered int            `json:"considered"`
	Rejected   map[string]int `json:"rejected"`
}

func (e *NoMatchError) Error() string {
	return fmt.Sprintf("%s: eligible=%d rejected=%v", ErrNoMatch, e.Eligible, e.Rejected)
}

func (e *NoMatchError) Unwrap() error { return ErrNoMatch }

// ReasonCodes returns the non-zero rejection reason keys in stable order.
// The keys are the same codes produced by Matcher.filter ("unhealthy",
// "reserved", "vendor", "device", "driver", "physical-function", "alias")
// and by group validation ("group-constraint").
func (e *NoMatchError) ReasonCodes() []string {
	out := make([]string, 0, len(e.Rejected))
	for reason, n := range e.Rejected {
		if n > 0 {
			out = append(out, reason)
		}
	}
	sort.Strings(out)
	return out
}

var reasonPriority = map[string]int{
	"group-constraint":  0,
	"reserved":          1,
	"unhealthy":         2,
	"alias":             3,
	"vendor":            4,
	"device":            5,
	"driver":            6,
	"physical-function": 7,
}

// PrimaryReason picks the single most actionable reason: the rejection class
// with the largest count, with a fixed priority and lexical tie-break so the
// answer is deterministic across runs.
func (e *NoMatchError) PrimaryReason() string {
	if len(e.Rejected) == 0 {
		return "no-candidate-group"
	}
	reasons := e.ReasonCodes()
	best := reasons[0]
	for _, r := range reasons[1:] {
		bc, rc := e.Rejected[best], e.Rejected[r]
		bp, rp := reasonPriority[best], reasonPriority[r]
		if rc > bc || (rc == bc && (rp < bp || (rp == bp && r < best))) {
			best = r
		}
	}
	return best
}

// AsNoMatch returns the structured no-match diagnostic when err is (or wraps)
// a *NoMatchError.
func AsNoMatch(err error) (*NoMatchError, bool) {
	var nm *NoMatchError
	if errors.As(err, &nm) {
		return nm, true
	}
	return nil, false
}

// PrimaryReason classifies any matcher error into a stable reason code.
func PrimaryReason(err error) string {
	if nm, ok := AsNoMatch(err); ok {
		return nm.PrimaryReason()
	}
	if err != nil {
		return "error"
	}
	return ""
}

type Result struct {
	FunctionIDs []string       `json:"function_ids"`
	Score       Score          `json:"score"`
	Considered  int            `json:"considered"`
	Rejected    map[string]int `json:"rejected"`
}
type Score struct {
	NUMADistance int    `json:"numa_distance"`
	PFCount      int    `json:"pf_count"`
	IOMMUCount   int    `json:"iommu_count"`
	StableKey    string `json:"stable_key"`
}
type Matcher struct {
	Graph    *topology.Graph
	Reserved map[string]string
}

func (m Matcher) Match(req model.Request) (Result, error) {
	if err := req.Validate(); err != nil {
		return Result{}, err
	}
	if m.Graph == nil {
		return Result{}, errors.New("nil topology")
	}
	if req.Count > len(m.Graph.Functions) {
		return Result{}, fmt.Errorf("%w: requested %d, inventory has %d", ErrNoMatch, req.Count, len(m.Graph.Functions))
	}
	candidates := m.Graph.OrderedHealthy(req.PreferredNUMA)
	eligible := make([]string, 0, len(candidates))
	rejected := map[string]int{}
	for _, id := range candidates {
		f := m.Graph.Functions[id]
		reason := m.filter(f, req)
		if reason != "" {
			rejected[reason]++
			continue
		}
		eligible = append(eligible, id)
	}
	best := Result{Rejected: rejected}
	found := false
	chosen := make([]string, 0, req.Count)
	var walk func(int)
	walk = func(pos int) {
		if len(chosen) == req.Count {
			best.Considered++
			if !m.groupValid(chosen, req) {
				rejected["group-constraint"]++
				return
			}
			closed, err := m.Graph.Closure(chosen, req.IncludePF)
			if err != nil {
				return
			}
			if len(closed) < req.Count {
				return
			}
			score := m.score(closed, req)
			if !found || less(score, best.Score) {
				found = true
				best.FunctionIDs = append([]string(nil), closed...)
				best.Score = score
			}
			return
		}
		remaining := req.Count - len(chosen)
		if len(eligible)-pos < remaining {
			return
		}
		for i := pos; i < len(eligible); i++ {
			id := eligible[i]
			if !m.partialValid(chosen, id, req) {
				continue
			}
			chosen = append(chosen, id)
			walk(i + 1)
			chosen = chosen[:len(chosen)-1]
		}
	}
	walk(0)
	if !found {
		return Result{}, &NoMatchError{RequestID: req.ID, Eligible: len(eligible), Considered: best.Considered, Rejected: rejected}
	}
	best.Rejected = rejected
	return best, nil
}

func (m Matcher) filter(f model.Function, r model.Request) string {
	if f.Health != model.Healthy {
		return "unhealthy"
	}
	if owner := m.Reserved[f.ID]; owner != "" && owner != r.ID {
		return "reserved"
	}
	if !member(f.Vendor, r.AllowedVendors) {
		return "vendor"
	}
	if !member(f.Device, r.AllowedDevices) {
		return "device"
	}
	if !member(f.Driver, r.AllowedDrivers) {
		return "driver"
	}
	if f.VFIndex < 0 {
		return "physical-function"
	}
	if r.NodeAlias != "" {
		if _, ok := f.Aliases[r.NodeAlias]; !ok {
			return "alias"
		}
	}
	return ""
}
func member(v string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, x := range allowed {
		if strings.EqualFold(v, x) {
			return true
		}
	}
	return false
}

func (m Matcher) partialValid(chosen []string, next string, r model.Request) bool {
	nf := m.Graph.Functions[next]
	for _, id := range chosen {
		f := m.Graph.Functions[id]
		if r.RequireSameNUMA && f.NUMANode != nf.NUMANode {
			return false
		}
		if r.RequireSameIOMMU && f.IOMMUGroup != nf.IOMMUGroup {
			return false
		}
		if r.RequireDistinctPF && f.PF == nf.PF {
			return false
		}
	}
	return true
}
func (m Matcher) groupValid(ids []string, r model.Request) bool {
	if len(ids) != r.Count {
		return false
	}
	if r.RequireSameIOMMU {
		return m.Graph.ValidateIOMMUClosure(ids) == nil
	}
	return true
}

func (m Matcher) score(ids []string, r model.Request) Score {
	pfs := map[string]bool{}
	groups := map[int]bool{}
	distance := 0
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	for _, id := range sorted {
		f := m.Graph.Functions[id]
		pfs[f.PF] = true
		groups[f.IOMMUGroup] = true
		distance += topology.Distance(f, r.PreferredNUMA)
	}
	return Score{NUMADistance: distance, PFCount: len(pfs), IOMMUCount: len(groups), StableKey: strings.Join(sorted, "|")}
}
func less(a, b Score) bool {
	if a.NUMADistance != b.NUMADistance {
		return a.NUMADistance < b.NUMADistance
	}
	if a.PFCount != b.PFCount {
		return a.PFCount < b.PFCount
	}
	if a.IOMMUCount != b.IOMMUCount {
		return a.IOMMUCount < b.IOMMUCount
	}
	return a.StableKey < b.StableKey
}

func Reserve(reserved map[string]string, allocationID string, ids []string) error {
	if allocationID == "" {
		return errors.New("allocation id required")
	}
	for _, id := range ids {
		if owner := reserved[id]; owner != "" && owner != allocationID {
			return fmt.Errorf("function %s already reserved by %s", id, owner)
		}
	}
	for _, id := range ids {
		reserved[id] = allocationID
	}
	return nil
}
func Release(reserved map[string]string, allocationID string) []string {
	out := []string{}
	for id, owner := range reserved {
		if owner == allocationID {
			delete(reserved, id)
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// Reference enumerates every combination and is intentionally independent from
// the branch pruning in Match. Benchmarks and tests use it as a correctness oracle.
func (m Matcher) Reference(req model.Request) (Result, error) {
	if err := req.Validate(); err != nil {
		return Result{}, err
	}
	ids := model.SortedFunctionIDs(m.Graph.Functions)
	best := Result{Rejected: map[string]int{}}
	found := false
	pick := []string{}
	var enum func(int)
	enum = func(pos int) {
		if len(pick) == req.Count {
			ok := true
			for _, id := range pick {
				if m.filter(m.Graph.Functions[id], req) != "" {
					ok = false
					break
				}
			}
			if ok && referenceGroupValid(m.Graph, pick, req) {
				closed, _ := m.Graph.Closure(pick, req.IncludePF)
				s := m.score(closed, req)
				best.Considered++
				if !found || less(s, best.Score) {
					found = true
					best.FunctionIDs = append([]string(nil), closed...)
					best.Score = s
				}
			}
			return
		}
		if pos >= len(ids) {
			return
		}
		for i := pos; i < len(ids); i++ {
			pick = append(pick, ids[i])
			enum(i + 1)
			pick = pick[:len(pick)-1]
		}
	}
	enum(0)
	if !found {
		return Result{}, ErrNoMatch
	}
	return best, nil
}

// referenceGroupValid deliberately does not call the optimized matcher's
// partial pruning. It is the small exhaustive oracle used to prove that
// pruning preserves all request constraints.
func referenceGroupValid(graph *topology.Graph, ids []string, req model.Request) bool {
	if len(ids) != req.Count {
		return false
	}
	for i := 0; i < len(ids); i++ {
		a := graph.Functions[ids[i]]
		for j := i + 1; j < len(ids); j++ {
			b := graph.Functions[ids[j]]
			if req.RequireSameNUMA && a.NUMANode != b.NUMANode {
				return false
			}
			if req.RequireSameIOMMU && a.IOMMUGroup != b.IOMMUGroup {
				return false
			}
			if req.RequireDistinctPF && a.PF == b.PF {
				return false
			}
		}
	}
	if req.RequireSameIOMMU {
		return graph.ValidateIOMMUClosure(ids) == nil
	}
	return true
}
