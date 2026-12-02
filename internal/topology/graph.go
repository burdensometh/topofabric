package topology

import (
	"errors"
	"fmt"
	"sort"
	"topofabric/internal/model"
)

type Graph struct {
	Generation uint64
	Functions  map[string]model.Function
	ByPF       map[string][]string
	ByIOMMU    map[int][]string
	ByNUMA     map[int][]string
	Peers      map[string]map[string]Relation
}

type Relation struct{ SamePF, SameIOMMU, SameNUMA bool }

func Build(inv model.Inventory) (*Graph, error) {
	if err := inv.Validate(); err != nil {
		return nil, err
	}
	g := &Graph{Generation: inv.Generation, Functions: map[string]model.Function{}, ByPF: map[string][]string{}, ByIOMMU: map[int][]string{}, ByNUMA: map[int][]string{}, Peers: map[string]map[string]Relation{}}
	for id, f := range inv.Functions {
		g.Functions[id] = f
		g.ByPF[f.PF] = append(g.ByPF[f.PF], id)
		g.ByIOMMU[f.IOMMUGroup] = append(g.ByIOMMU[f.IOMMUGroup], id)
		g.ByNUMA[f.NUMANode] = append(g.ByNUMA[f.NUMANode], id)
	}
	for _, m := range []mapGroup{{s: g.ByPF}, {i: g.ByIOMMU}, {i: g.ByNUMA}} {
		m.sort()
	}
	ids := model.SortedFunctionIDs(inv.Functions)
	for _, a := range ids {
		g.Peers[a] = map[string]Relation{}
		for _, b := range ids {
			if a == b {
				continue
			}
			fa, fb := g.Functions[a], g.Functions[b]
			g.Peers[a][b] = Relation{SamePF: fa.PF == fb.PF, SameIOMMU: fa.IOMMUGroup == fb.IOMMUGroup, SameNUMA: fa.NUMANode == fb.NUMANode}
		}
	}
	if err := g.Validate(); err != nil {
		return nil, err
	}
	return g, nil
}

type mapGroup struct {
	s map[string][]string
	i map[int][]string
}

func (m mapGroup) sort() {
	for k := range m.s {
		sort.Strings(m.s[k])
	}
	for k := range m.i {
		sort.Strings(m.i[k])
	}
}

func (g *Graph) Validate() error {
	if g == nil {
		return errors.New("nil graph")
	}
	if g.Generation == 0 {
		return errors.New("zero generation")
	}
	for id, f := range g.Functions {
		if !contains(g.ByPF[f.PF], id) {
			return fmt.Errorf("%s absent from pf index", id)
		}
		if !contains(g.ByIOMMU[f.IOMMUGroup], id) {
			return fmt.Errorf("%s absent from iommu index", id)
		}
		if !contains(g.ByNUMA[f.NUMANode], id) {
			return fmt.Errorf("%s absent from numa index", id)
		}
	}
	return nil
}

func (g *Graph) HealthyIDs() []string {
	out := []string{}
	for id, f := range g.Functions {
		if f.Health == model.Healthy {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}
func (g *Graph) Function(id string) (model.Function, bool) { f, ok := g.Functions[id]; return f, ok }
func (g *Graph) Relation(a, b string) (Relation, bool) {
	m, ok := g.Peers[a]
	if !ok {
		return Relation{}, false
	}
	r, ok := m[b]
	return r, ok
}
func contains(v []string, s string) bool {
	i := sort.SearchStrings(v, s)
	return i < len(v) && v[i] == s
}

type GroupSummary struct {
	Key         string   `json:"key"`
	FunctionIDs []string `json:"function_ids"`
	Healthy     int      `json:"healthy"`
	Unhealthy   int      `json:"unhealthy"`
}

func (g *Graph) PFSummaries() []GroupSummary {
	keys := make([]string, 0, len(g.ByPF))
	for k := range g.ByPF {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]GroupSummary, 0, len(keys))
	for _, k := range keys {
		sum := GroupSummary{Key: k, FunctionIDs: append([]string(nil), g.ByPF[k]...)}
		for _, id := range sum.FunctionIDs {
			if g.Functions[id].Health == model.Healthy {
				sum.Healthy++
			} else {
				sum.Unhealthy++
			}
		}
		out = append(out, sum)
	}
	return out
}

// IsPhysicalFunction reports whether id is a physical (control) function.
// Physical functions carry VFIndex - 1; virtual functions carry their VF ordinal.
func (g *Graph) IsPhysicalFunction(id string) bool {
	f, ok := g.Functions[id]
	return ok && f.VFIndex < 0
}

// ClosureDetail expands a set of requested virtual functions into the functions
// that must be injected into the container. Requested holds exactly the VFs the
// caller asked for (one per requested unit); AttachedPF holds the distinct
// physical control functions pulled in because includePF is set. A physical
// function is never counted as a requested unit.
//
// An attached PF is only admitted when it exists, is healthy, and is not
// reserved by another isolation domain. A PF reserved by owner itself is
// harmless (idempotent re-attachment within the same allocation attempt).
func (g *Graph) ClosureDetail(ids []string, includePF bool, reserved map[string]string, owner string) (requested []string, attachedPF []string, err error) {
	seenRequested := map[string]bool{}
	seenPF := map[string]bool{}
	for _, id := range ids {
		f, ok := g.Functions[id]
		if !ok {
			return nil, nil, fmt.Errorf("unknown function %s", id)
		}
		if !seenRequested[id] {
			seenRequested[id] = true
			requested = append(requested, id)
		}
		if !includePF {
			continue
		}
		pfID := physicalOf(g, f.PF)
		if pfID == "" {
			return nil, nil, fmt.Errorf("%w: no physical function for pf %s", ErrAttachedPFMissing, f.PF)
		}
		pf := g.Functions[pfID]
		if pf.Health != model.Healthy {
			return nil, nil, fmt.Errorf("%w: pf %s is %s", ErrAttachedPFUnhealthy, pfID, pf.Health)
		}
		if holder := reserved[pfID]; holder != "" && holder != owner {
			return nil, nil, fmt.Errorf("%w: pf %s held by %s", ErrAttachedPFReserved, pfID, holder)
		}
		if !seenPF[pfID] {
			seenPF[pfID] = true
			attachedPF = append(attachedPF, pfID)
		}
	}
	sort.Strings(requested)
	sort.Strings(attachedPF)
	return requested, attachedPF, nil
}

// physicalOf returns the function id whose own PF identity equals pf, or "".
func physicalOf(g *Graph, pf string) string {
	for _, id := range g.ByPF[pf] {
		if g.Functions[id].VFIndex < 0 {
			return id
		}
	}
	return ""
}

// Closure keeps the merged (requested + attached) sorted view used by callers
// that do not need the role split. It applies the same admission checks as
// ClosureDetail.
func (g *Graph) Closure(ids []string, includePF bool, reserved map[string]string, owner string) ([]string, error) {
	requested, attached, err := g.ClosureDetail(ids, includePF, reserved, owner)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(requested)+len(attached))
	for _, id := range append(append([]string(nil), requested...), attached...) {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Attached-PF admission failures are exported so the matcher can attribute
// rejections without parsing error text.
var (
	ErrAttachedPFReserved  = errors.New("attached physical function reserved")
	ErrAttachedPFUnhealthy = errors.New("attached physical function unhealthy")
	ErrAttachedPFMissing   = errors.New("attached physical function missing")
)

func (g *Graph) ValidateIOMMUClosure(ids []string) error {
	selected := map[string]bool{}
	for _, id := range ids {
		selected[id] = true
	}
	groups := map[int]bool{}
	for _, id := range ids {
		f, ok := g.Functions[id]
		if !ok {
			return fmt.Errorf("unknown function %s", id)
		}
		groups[f.IOMMUGroup] = true
	}
	for group := range groups {
		for _, id := range g.ByIOMMU[group] {
			if !selected[id] && g.Functions[id].Health == model.Healthy {
				return fmt.Errorf("iommu group %d is partially selected; healthy peer %s omitted", group, id)
			}
		}
	}
	return nil
}
