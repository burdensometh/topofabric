package manifest

import (
	"strings"
	"testing"
	"time"
	"topofabric/internal/model"
)

func readbackFixture() (model.Inventory, model.Allocation) {
	f := model.Function{ID: "vf0", PCIAddress: "0000:00:00.1", PF: "pf0", VFIndex: 0, IOMMUGroup: 1, NUMANode: 0, Health: model.Healthy, Generation: 3, Nodes: []model.DeviceNode{{Path: "/dev/vf0", ContainerPath: "/dev/accel0", Type: "c", Major: 1, Minor: 2, Permissions: "rw"}}}
	inv := model.Inventory{Generation: 3, ObservedAt: time.Now(), Functions: map[string]model.Function{"vf0": f}, Aliases: map[string]string{}}
	a := model.Allocation{ID: "a", RequestID: "r", ObservationGeneration: 3, ManifestGeneration: 4, FunctionIDs: []string{"vf0"}}
	return inv, a
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if strings.Contains(s, want) {
			return true
		}
	}
	return false
}

func TestReadbackRenamedFunctionKeepsIdentity(t *testing.T) {
	inv, a := readbackFixture()
	spec, err := Render(inv, a)
	if err != nil {
		t.Fatal(err)
	}
	renamed := inv.Functions["vf0"]
	renamed.ID = "vf0-renamed"
	renamed.Health = model.Unhealthy
	// The record still carries the manifest's observation generation: only the
	// display name changed, the identity did not.
	current := model.Inventory{Generation: inv.Generation, ObservedAt: time.Now(), Functions: map[string]model.Function{"vf0-renamed": renamed}, Aliases: map[string]string{}}
	v := ValidateReadback(spec, current)
	if !v.Valid {
		t.Fatalf("rename with unchanged identity must stay valid: %#v", v)
	}
	if len(v.Devices) != 1 {
		t.Fatalf("bad devices %#v", v.Devices)
	}
	dv := v.Devices[0]
	if dv.FunctionID != "vf0-renamed" {
		t.Fatalf("association must resolve the current function via pci: %#v", dv)
	}
	if dv.OriginalFunctionID != "vf0" {
		t.Fatalf("original allocation info missing: %#v", dv)
	}
	if dv.Healthy {
		t.Fatalf("current health must be reported: %#v", dv)
	}
	if !contains(v.Warnings, "allocated function vf0-renamed is now unhealthy") {
		t.Fatalf("current health warning missing: %#v", v.Warnings)
	}
}

func TestReadbackPCIReuseIsIdentityConflict(t *testing.T) {
	inv, a := readbackFixture()
	spec, err := Render(inv, a)
	if err != nil {
		t.Fatal(err)
	}
	usurper := inv.Functions["vf0"]
	usurper.ID = "vf9"
	usurper.Generation = 4 // observed after the manifest's generation 3
	current := model.Inventory{Generation: 4, ObservedAt: time.Now(), Functions: map[string]model.Function{"vf9": usurper}, Aliases: map[string]string{}}
	v := ValidateReadback(spec, current)
	if v.Valid {
		t.Fatalf("pci reuse by another generation must be invalid: %#v", v)
	}
	if !contains(v.Errors, "identity conflict") {
		t.Fatalf("identity conflict error missing: %#v", v.Errors)
	}
	if len(v.Devices) != 1 {
		t.Fatalf("bad devices %#v", v.Devices)
	}
	dv := v.Devices[0]
	if dv.FunctionID != "" {
		t.Fatalf("usurper must not take over the old allocation: %#v", dv)
	}
	if dv.OriginalFunctionID != "vf0" {
		t.Fatalf("original allocation info missing: %#v", dv)
	}
}

func TestReadbackSameFunctionNewerGeneration(t *testing.T) {
	inv, a := readbackFixture()
	spec, err := Render(inv, a)
	if err != nil {
		t.Fatal(err)
	}
	f := inv.Functions["vf0"]
	f.Generation = 4 // ordinary rescan: same id, newer record
	current := model.Inventory{Generation: 4, ObservedAt: time.Now(), Functions: map[string]model.Function{"vf0": f}, Aliases: map[string]string{}}
	v := ValidateReadback(spec, current)
	if !v.Valid {
		t.Fatalf("same function id across generations must stay valid: %#v", v)
	}
	dv := v.Devices[0]
	if dv.FunctionID != "vf0" || dv.OriginalFunctionID != "" {
		t.Fatalf("unexpected device validation: %#v", dv)
	}
}

func TestReadbackIgnoresDisplayName(t *testing.T) {
	inv, a := readbackFixture()
	spec, err := Render(inv, a)
	if err != nil {
		t.Fatal(err)
	}
	spec.Devices[0].Name = "renamed-device"
	v := ValidateReadback(spec, inv)
	if !v.Valid {
		t.Fatalf("display name change must not break the pci association: %#v", v)
	}
	if v.Devices[0].FunctionID != "vf0" {
		t.Fatalf("expected association with vf0: %#v", v.Devices[0])
	}
}
