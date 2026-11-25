package discovery

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"time"
	"topofabric/internal/model"
)

// LegacySnapshotV1 is the exact format emitted by the pre-generation writer.
// It is retained so migration tests create their samples through real old code.
type LegacySnapshotV1 struct {
	Version     int            `json:"version"`
	CreatedUnix int64          `json:"created_unix"`
	Devices     []LegacyDevice `json:"devices"`
}
type LegacyDevice struct {
	Name     string   `json:"name"`
	BDF      string   `json:"bdf"`
	PF       string   `json:"pf"`
	Group    int      `json:"group"`
	NUMA     int      `json:"numa"`
	DevNodes []string `json:"dev_nodes"`
	OK       bool     `json:"ok"`
}

func EncodeLegacyV1(w io.Writer, inv model.Inventory) error {
	if err := inv.Validate(); err != nil {
		return err
	}
	ids := model.SortedFunctionIDs(inv.Functions)
	devices := make([]LegacyDevice, 0, len(ids))
	for _, id := range ids {
		f := inv.Functions[id]
		nodes := make([]string, 0, len(f.Nodes))
		for _, n := range f.Nodes {
			nodes = append(nodes, n.Path)
		}
		sort.Strings(nodes)
		devices = append(devices, LegacyDevice{Name: f.ID, BDF: f.PCIAddress, PF: f.PF, Group: f.IOMMUGroup, NUMA: f.NUMANode, DevNodes: nodes, OK: f.Health == model.Healthy})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(LegacySnapshotV1{Version: 1, CreatedUnix: inv.ObservedAt.Unix(), Devices: devices})
}

func DecodeLegacyV1(r io.Reader, nodeCatalog map[string]model.DeviceNode) (model.Inventory, error) {
	var snap LegacySnapshotV1
	if err := json.NewDecoder(io.LimitReader(r, 16<<20)).Decode(&snap); err != nil {
		return model.Inventory{}, err
	}
	if snap.Version != 1 {
		return model.Inventory{}, fmt.Errorf("not a v1 snapshot")
	}
	inv := model.Inventory{Generation: 1, ObservedAt: time.Unix(snap.CreatedUnix, 0).UTC(), Functions: map[string]model.Function{}, Aliases: map[string]string{}}
	for _, d := range snap.Devices {
		nodes := make([]model.DeviceNode, 0, len(d.DevNodes))
		for _, p := range d.DevNodes {
			n, ok := nodeCatalog[p]
			if !ok {
				return model.Inventory{}, fmt.Errorf("legacy node %s has no catalog entry", p)
			}
			nodes = append(nodes, n)
		}
		health := model.Unhealthy
		if d.OK {
			health = model.Healthy
		}
		inv.Functions[d.Name] = model.Function{ID: d.Name, PCIAddress: d.BDF, PF: d.PF, VFIndex: -1, IOMMUGroup: d.Group, NUMANode: d.NUMA, Nodes: nodes, Aliases: map[string]string{}, Health: health, Generation: 1}
	}
	return inv, inv.Validate()
}
