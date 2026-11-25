package matcher

import (
	"fmt"
	"math/rand"
	"time"
	"topofabric/internal/model"
	"topofabric/internal/topology"
)

type Workload struct {
	Inventory model.Inventory
	Requests  []model.Request
}

// GenerateWorkload creates a deterministic, representative topology. Each PF
// owns a configurable number of VFs, NUMA placement repeats by PF, and every VF
// has a distinct IOMMU group. The seed only changes request preferences.
func GenerateWorkload(pfs, vfs, requests int, seed int64) (Workload, error) {
	if pfs < 2 || vfs < 1 || requests < 1 {
		return Workload{}, fmt.Errorf("pfs>=2, vfs>=1 and requests>=1 required")
	}
	functions := map[string]model.Function{}
	minor := 0
	for p := 0; p < pfs; p++ {
		pf := fmt.Sprintf("pf-%04d", p)
		for v := 0; v < vfs; v++ {
			id := fmt.Sprintf("vf-%04d-%03d", p, v)
			minor++
			functions[id] = model.Function{ID: id, PCIAddress: fmt.Sprintf("%04x:%02x:%02x.%d", p/256, (p/8)%256, p%8, v%8), Vendor: "0x1af4", Device: "0x1050", Driver: "vfio-pci", PF: pf, VFIndex: v, IOMMUGroup: p*vfs + v, NUMANode: p % 4, Health: model.Healthy, Generation: 1, Nodes: []model.DeviceNode{{Path: "/dev/topofabric/" + id, Type: "c", Major: 240, Minor: minor, Permissions: "rw"}}}
		}
	}
	inv := model.Inventory{Generation: 1, ObservedAt: time.Unix(1, 0).UTC(), Functions: functions, Aliases: map[string]string{}}
	if err := inv.Validate(); err != nil {
		return Workload{}, err
	}
	rng := rand.New(rand.NewSource(seed))
	out := Workload{Inventory: inv}
	for i := 0; i < requests; i++ {
		n := rng.Intn(4)
		out.Requests = append(out.Requests, model.Request{ID: fmt.Sprintf("request-%06d", i), Count: 2, PreferredNUMA: &n, RequireSameNUMA: true, RequireDistinctPF: true})
	}
	return out, nil
}

type WorkloadResult struct {
	Requests      int    `json:"requests"`
	Matched       int    `json:"matched"`
	Considered    int    `json:"considered"`
	Digest        uint64 `json:"digest"`
	DurationNanos int64  `json:"duration_nanos"`
}

func RunWorkload(w Workload) (WorkloadResult, error) {
	g, err := topology.Build(w.Inventory)
	if err != nil {
		return WorkloadResult{}, err
	}
	m := Matcher{Graph: g, Reserved: map[string]string{}}
	start := time.Now()
	result := WorkloadResult{Requests: len(w.Requests)}
	for _, req := range w.Requests {
		r, err := m.Match(req)
		if err != nil {
			return result, err
		}
		result.Matched++
		result.Considered += r.Considered
		for _, id := range r.FunctionIDs {
			for _, b := range []byte(id) {
				result.Digest = result.Digest*1099511628211 ^ uint64(b)
			}
		}
	}
	result.DurationNanos = time.Since(start).Nanoseconds()
	return result, nil
}

func CheckAgainstReference(w Workload, limit int) error {
	g, err := topology.Build(w.Inventory)
	if err != nil {
		return err
	}
	m := Matcher{Graph: g, Reserved: map[string]string{}}
	if limit > len(w.Requests) {
		limit = len(w.Requests)
	}
	for i := 0; i < limit; i++ {
		fast, err := m.Match(w.Requests[i])
		if err != nil {
			return err
		}
		slow, err := m.Reference(w.Requests[i])
		if err != nil {
			return err
		}
		if fast.Score != slow.Score {
			return fmt.Errorf("request %s differs: fast=%#v reference=%#v", w.Requests[i].ID, fast.Score, slow.Score)
		}
	}
	return nil
}
