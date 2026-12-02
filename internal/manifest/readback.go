package manifest

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"topofabric/internal/model"
)

type Validation struct {
	Valid                 bool               `json:"valid"`
	AllocationID          string             `json:"allocation_id"`
	ObservationGeneration uint64             `json:"observation_generation"`
	Stale                 bool               `json:"stale,omitempty"`
	StaleReason           string             `json:"stale_reason,omitempty"`
	Devices               []DeviceValidation `json:"devices"`
	Errors                []string           `json:"errors,omitempty"`
	Warnings              []string           `json:"warnings,omitempty"`
}
type DeviceValidation struct {
	Name       string            `json:"name"`
	FunctionID string            `json:"function_id"`
	Nodes      map[string]string `json:"nodes"`
	Healthy    bool              `json:"healthy"`
}

func ValidateReadback(spec Spec, inv model.Inventory) Validation {
	v := Validation{Valid: true, AllocationID: spec.Annotations["topofabric.io/allocation"]}
	gen, err := strconv.ParseUint(spec.Annotations["topofabric.io/observation-generation"], 10, 64)
	if err != nil {
		v.Errors = append(v.Errors, "invalid observation generation")
		v.Valid = false
	} else {
		v.ObservationGeneration = gen
		if gen != inv.Generation {
			v.Warnings = append(v.Warnings, fmt.Sprintf("manifest generation %d differs from inventory %d", gen, inv.Generation))
		}
	}
	byPCI := map[string]model.Function{}
	for _, f := range inv.Functions {
		byPCI[f.PCIAddress] = f
	}
	for _, d := range spec.Devices {
		pci := d.Annotations["topofabric.io/pci"]
		f, ok := byPCI[pci]
		dv := DeviceValidation{Name: d.Name, FunctionID: f.ID, Nodes: map[string]string{}, Healthy: f.Health == model.Healthy}
		if !ok {
			v.Errors = append(v.Errors, fmt.Sprintf("device %s references absent pci %s", d.Name, pci))
			v.Valid = false
			v.Devices = append(v.Devices, dv)
			continue
		}
		known := map[string]model.DeviceNode{}
		for _, n := range f.Nodes {
			known[n.Path] = n
		}
		for _, n := range d.ContainerEdits.DeviceNodes {
			actual, ok := known[n.HostPath]
			if !ok {
				v.Errors = append(v.Errors, fmt.Sprintf("device %s host node %s absent", d.Name, n.HostPath))
				v.Valid = false
				continue
			}
			target := actual.ContainerPath
			if target == "" {
				target = actual.Path
			}
			if target != n.Path {
				v.Errors = append(v.Errors, fmt.Sprintf("device %s node %s targets %s, inventory says %s", d.Name, n.HostPath, n.Path, target))
				v.Valid = false
			}
			dv.Nodes[n.Path] = n.HostPath
		}
		if f.Health != model.Healthy {
			v.Warnings = append(v.Warnings, fmt.Sprintf("allocated function %s is now %s", f.ID, f.Health))
		}
		v.Devices = append(v.Devices, dv)
	}
	sort.Slice(v.Devices, func(i, j int) bool { return v.Devices[i].Name < v.Devices[j].Name })
	sort.Strings(v.Errors)
	sort.Strings(v.Warnings)
	return v
}

func ResolveAlias(inv model.Inventory, alias string) (string, string, error) {
	id := inv.Aliases[alias]
	if id == "" {
		return "", "", fmt.Errorf("unknown alias %s", alias)
	}
	f := inv.Functions[id]
	path := f.Aliases[alias]
	if path == "" {
		return "", "", fmt.Errorf("alias %s has no path on %s", alias, id)
	}
	return id, path, nil
}
func DeviceNames(spec Spec) []string {
	out := make([]string, 0, len(spec.Devices))
	for _, d := range spec.Devices {
		out = append(out, d.Name)
	}
	sort.Strings(out)
	return out
}
func QualifiedNames(spec Spec) []string {
	out := []string{}
	for _, n := range DeviceNames(spec) {
		out = append(out, strings.Replace(spec.Kind, "/", "/", 1)+"="+n)
	}
	return out
}
