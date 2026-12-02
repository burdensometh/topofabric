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
	Devices               []DeviceValidation `json:"devices"`
	Errors                []string           `json:"errors,omitempty"`
	Warnings              []string           `json:"warnings,omitempty"`
}
type DeviceValidation struct {
	Name       string `json:"name"`
	FunctionID string `json:"function_id"`
	// OriginalFunctionID carries the function recorded in the manifest when it
	// differs from the currently associated one (rename or identity conflict),
	// so the original allocation stays inspectable.
	OriginalFunctionID string            `json:"original_function_id,omitempty"`
	Nodes              map[string]string `json:"nodes"`
	Healthy            bool              `json:"healthy"`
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
		originalID := envValue(d.ContainerEdits.Env, "TOPOFABRIC_FUNCTION")
		dv := DeviceValidation{Name: d.Name, Nodes: map[string]string{}}
		f, ok := byPCI[pci]
		if !ok {
			dv.OriginalFunctionID = originalID
			v.Errors = append(v.Errors, fmt.Sprintf("device %s references absent pci %s", d.Name, pci))
			v.Valid = false
			v.Devices = append(v.Devices, dv)
			continue
		}
		if originalID != "" && f.ID != originalID {
			if f.Generation > gen {
				// The PCI address is now held by a function record observed
				// after the manifest's observation generation: a different
				// function reused the slot. Refuse to hand the old allocation
				// to it automatically.
				dv.OriginalFunctionID = originalID
				v.Errors = append(v.Errors, fmt.Sprintf("device %s pci %s identity conflict: manifest allocated %s at observation generation %d but current function %s was observed at generation %d", d.Name, pci, originalID, gen, f.ID, f.Generation))
				v.Valid = false
				v.Devices = append(v.Devices, dv)
				continue
			}
			// Same observed identity under a new display name: keep the PCI
			// association and report the original allocation alongside it.
			dv.OriginalFunctionID = originalID
		}
		dv.FunctionID = f.ID
		dv.Healthy = f.Health == model.Healthy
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

func envValue(env []string, key string) string {
	prefix := key + "="
	for _, e := range env {
		if strings.HasPrefix(e, prefix) {
			return strings.TrimPrefix(e, prefix)
		}
	}
	return ""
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
