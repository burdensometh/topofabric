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

func (g *Graph) Closure(ids []string, includePF bool) ([]string, error) {
	seen := map[string]bool{}
	for _, id := range ids {
		f, ok := g.Functions[id]
		if !ok {
			return nil, fmt.Errorf("unknown function %s", id)
		}
		seen[id] = true
		if includePF {
			for _, peer := range g.ByPF[f.PF] {
				if g.Functions[peer].VFIndex < 0 {
					seen[peer] = true
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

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

// HealthyIOMMUGroup returns the sorted IDs of every healthy function that
// belongs to group. An IOMMU group is the unit of isolation: an allocation
// that takes any member of the group must cover all of its healthy members.
func (g *Graph) HealthyIOMMUGroup(group int) []string {
	out := make([]string, 0, len(g.ByIOMMU[group]))
	for _, id := range g.ByIOMMU[group] {
		if g.Functions[id].Health == model.Healthy {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// IOMMUGroups returns all IOMMU group ids present in the graph in sorted order.
func (g *Graph) IOMMUGroups() []int {
	out := make([]int, 0, len(g.ByIOMMU))
	for group := range g.ByIOMMU {
		out = append(out, group)
	}
	sort.Ints(out)
	return out
}
