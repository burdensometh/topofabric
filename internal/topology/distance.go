package topology

import (
	"fmt"
	"sort"
	"topofabric/internal/model"
)

// Distance ranks candidates without turning preference into eligibility.
// Lower values are preferred; stable IDs break ties reproducibly.
func Distance(f model.Function, preferred *int) int {
	if preferred == nil {
		return 0
	}
	if f.NUMANode < 0 {
		return 1 << 20
	}
	d := f.NUMANode - *preferred
	if d < 0 {
		d = -d
	}
	return d
}

func (g *Graph) OrderedHealthy(preferred *int) []string {
	ids := g.HealthyIDs()
	sort.SliceStable(ids, func(i, j int) bool {
		a, b := g.Functions[ids[i]], g.Functions[ids[j]]
		da, db := Distance(a, preferred), Distance(b, preferred)
		if da != db {
			return da < db
		}
		if a.PF != b.PF {
			return a.PF < b.PF
		}
		if a.VFIndex != b.VFIndex {
			return a.VFIndex < b.VFIndex
		}
		return a.ID < b.ID
	})
	return ids
}

func (g *Graph) Explain(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		f, ok := g.Functions[id]
		if !ok {
			out = append(out, fmt.Sprintf("%s missing", id))
			continue
		}
		out = append(out, fmt.Sprintf("%s pci=%s pf=%s vf=%d iommu=%d numa=%d health=%s", f.ID, f.PCIAddress, f.PF, f.VFIndex, f.IOMMUGroup, f.NUMANode, f.Health))
	}
	return out
}
