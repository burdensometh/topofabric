package model

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

type Health string

const (
	Healthy   Health = "healthy"
	Unhealthy Health = "unhealthy"
	Unknown   Health = "unknown"
)

type Function struct {
	ID         string            `json:"id"`
	PCIAddress string            `json:"pci_address"`
	Vendor     string            `json:"vendor"`
	Device     string            `json:"device"`
	Driver     string            `json:"driver"`
	PF         string            `json:"pf"`
	VFIndex    int               `json:"vf_index"`
	IOMMUGroup int               `json:"iommu_group"`
	NUMANode   int               `json:"numa_node"`
	Nodes      []DeviceNode      `json:"nodes"`
	Aliases    map[string]string `json:"aliases,omitempty"`
	Health     Health            `json:"health"`
	Generation uint64            `json:"generation"`
}

type DeviceNode struct {
	Path          string `json:"path"`
	ContainerPath string `json:"container_path,omitempty"`
	Type          string `json:"type"`
	Major         int    `json:"major"`
	Minor         int    `json:"minor"`
	Permissions   string `json:"permissions"`
}

type Inventory struct {
	Generation uint64              `json:"generation"`
	ObservedAt time.Time           `json:"observed_at"`
	Functions  map[string]Function `json:"functions"`
	Aliases    map[string]string   `json:"aliases"`
}

type Request struct {
	ID                string   `json:"id"`
	Count             int      `json:"count"`
	AllowedVendors    []string `json:"allowed_vendors,omitempty"`
	AllowedDevices    []string `json:"allowed_devices,omitempty"`
	AllowedDrivers    []string `json:"allowed_drivers,omitempty"`
	PreferredNUMA     *int     `json:"preferred_numa,omitempty"`
	RequireSameNUMA   bool     `json:"require_same_numa,omitempty"`
	RequireSameIOMMU  bool     `json:"require_same_iommu,omitempty"`
	RequireDistinctPF bool     `json:"require_distinct_pf,omitempty"`
	IncludePF         bool     `json:"include_pf,omitempty"`
	NodeAlias         string   `json:"node_alias,omitempty"`
}

type Allocation struct {
	ID                    string   `json:"id"`
	RequestID             string   `json:"request_id"`
	ObservationGeneration uint64   `json:"observation_generation"`
	ManifestGeneration    uint64   `json:"manifest_generation"`
	FunctionIDs           []string `json:"function_ids"`
	// RequestedFunctionIDs holds the VFs the request actually counted.
	RequestedFunctionIDs []string `json:"requested_function_ids,omitempty"`
	// AttachedPFFunctionIDs holds the physical control functions injected
	// because the request set include_pf. They are part of FunctionIDs and the
	// reservation, but never counted against Request.Count.
	AttachedPFFunctionIDs []string          `json:"attached_pf_function_ids,omitempty"`
	ResolvedNodes         map[string]string `json:"resolved_nodes"`
	CreatedAt             time.Time         `json:"created_at"`
	Stale                 bool              `json:"stale"`
	StaleReason           string            `json:"stale_reason,omitempty"`
}

type Pending struct {
	Request   Request   `json:"request"`
	QueuedAt  time.Time `json:"queued_at"`
	Attempts  int       `json:"attempts"`
	LastError string    `json:"last_error,omitempty"`
}

type Receipt struct {
	Operation             string      `json:"operation"`
	ObservationGeneration uint64      `json:"observation_generation"`
	Allocation            *Allocation `json:"allocation,omitempty"`
	Pending               *Pending    `json:"pending,omitempty"`
	ManifestPath          string      `json:"manifest_path,omitempty"`
	Warnings              []string    `json:"warnings,omitempty"`
}

func (f Function) Validate() error {
	if strings.TrimSpace(f.ID) == "" || strings.TrimSpace(f.PCIAddress) == "" {
		return errors.New("function id and pci address are required")
	}
	if f.PF == "" {
		return errors.New("pf identity is required")
	}
	if f.IOMMUGroup < 0 {
		return fmt.Errorf("function %s has negative iommu group", f.ID)
	}
	if f.Health != Healthy && f.Health != Unhealthy && f.Health != Unknown {
		return fmt.Errorf("function %s has invalid health %q", f.ID, f.Health)
	}
	seen := map[string]bool{}
	for _, n := range f.Nodes {
		if n.Path == "" || !strings.HasPrefix(n.Path, "/") {
			return fmt.Errorf("function %s has non-absolute node", f.ID)
		}
		if seen[n.Path] {
			return fmt.Errorf("function %s repeats node %s", f.ID, n.Path)
		}
		seen[n.Path] = true
		if n.Type != "c" && n.Type != "b" {
			return fmt.Errorf("node %s has invalid type", n.Path)
		}
		if n.Major < 0 || n.Minor < 0 {
			return fmt.Errorf("node %s has negative device number", n.Path)
		}
	}
	return nil
}

func (i Inventory) Validate() error {
	if i.Generation == 0 {
		return errors.New("inventory generation must be non-zero")
	}
	addresses := map[string]string{}
	for id, f := range i.Functions {
		if id != f.ID {
			return fmt.Errorf("function map key %s differs from id %s", id, f.ID)
		}
		if err := f.Validate(); err != nil {
			return err
		}
		if other := addresses[f.PCIAddress]; other != "" {
			return fmt.Errorf("pci address %s used by %s and %s", f.PCIAddress, other, id)
		}
		addresses[f.PCIAddress] = id
	}
	for alias, id := range i.Aliases {
		if alias == "" {
			return errors.New("empty inventory alias")
		}
		if _, ok := i.Functions[id]; !ok {
			return fmt.Errorf("alias %s references missing function %s", alias, id)
		}
	}
	return nil
}

func (r Request) Validate() error {
	if strings.TrimSpace(r.ID) == "" {
		return errors.New("request id is required")
	}
	if r.Count <= 0 {
		return errors.New("request count must be positive")
	}
	if r.RequireSameIOMMU && r.RequireDistinctPF && r.Count > 1 {
		return errors.New("same iommu and distinct pf cannot both be required for a multi-device request")
	}
	return nil
}

func SortedFunctionIDs(m map[string]Function) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func CloneInventory(in Inventory) Inventory {
	out := in
	out.Functions = make(map[string]Function, len(in.Functions))
	for id, f := range in.Functions {
		f.Nodes = append([]DeviceNode(nil), f.Nodes...)
		f.Aliases = cloneMap(f.Aliases)
		out.Functions[id] = f
	}
	out.Aliases = cloneMap(in.Aliases)
	return out
}

func cloneMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
