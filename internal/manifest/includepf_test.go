package manifest

import (
	"strings"
	"testing"
	"time"
	"topofabric/internal/model"
)

func pfInventory() model.Inventory {
	vf := model.Function{
		ID: "vf0", PCIAddress: "0000:00:00.1", PF: "pf0", VFIndex: 0, IOMMUGroup: 1, NUMANode: 0,
		Health: model.Healthy, Generation: 3,
		Nodes: []model.DeviceNode{{Path: "/dev/vf0", ContainerPath: "/dev/accel0", Type: "c", Major: 1, Minor: 2, Permissions: "rw"}},
	}
	pf := model.Function{
		ID: "pf0", PCIAddress: "0000:00:00.0", PF: "pf0", VFIndex: -1, IOMMUGroup: 9, NUMANode: 0,
		Health: model.Healthy, Generation: 3,
		Nodes: []model.DeviceNode{{Path: "/dev/pf0", ContainerPath: "/dev/pfctl0", Type: "c", Major: 1, Minor: 1, Permissions: "rw"}},
	}
	return model.Inventory{Generation: 3, ObservedAt: time.Now(), Functions: map[string]model.Function{"vf0": vf, "pf0": pf}, Aliases: map[string]string{}}
}

func TestRenderRolesAndReadbackSplit(t *testing.T) {
	inv := pfInventory()
	alloc := model.Allocation{
		ID: "a", RequestID: "r", ObservationGeneration: 3, ManifestGeneration: 4,
		FunctionIDs:           []string{"pf0", "vf0"},
		RequestedFunctionIDs:  []string{"vf0"},
		AttachedPFFunctionIDs: []string{"pf0"},
	}
	spec, err := Render(inv, alloc)
	if err != nil {
		t.Fatal(err)
	}
	roles := map[string]string{}
	for _, d := range spec.Devices {
		roles[d.Annotations["topofabric.io/pci"]] = d.Annotations[RoleAnnotation]
	}
	if roles["0000:00:00.1"] != roleVF || roles["0000:00:00.0"] != rolePF {
		t.Fatalf("role annotations wrong: %v", roles)
	}
	v := ValidateReadback(spec, inv)
	if !v.Valid {
		t.Fatalf("readback invalid: %#v", v.Errors)
	}
	if len(v.RequestedDevices) != 1 || v.RequestedDevices[0] != "vf0" {
		t.Fatalf("requested split wrong: %v", v.RequestedDevices)
	}
	if len(v.AttachedPFDevices) != 1 || v.AttachedPFDevices[0] != "pf0" {
		t.Fatalf("attached PF split wrong: %v", v.AttachedPFDevices)
	}
}

func TestRenderRejectsBadPermissionsOnAttachedPF(t *testing.T) {
	inv := pfInventory()
	pf := inv.Functions["pf0"]
	pf.Nodes[0].Permissions = "rwx"
	inv.Functions["pf0"] = pf
	alloc := model.Allocation{ID: "a", RequestID: "r", ObservationGeneration: 3, ManifestGeneration: 4, FunctionIDs: []string{"pf0", "vf0"}}
	if _, err := Render(inv, alloc); err == nil || !strings.Contains(err.Error(), "permission") {
		t.Fatalf("want permission error, got %v", err)
	}

	pf.Nodes[0].Permissions = ""
	inv.Functions["pf0"] = pf
	if _, err := Render(inv, alloc); err == nil || !strings.Contains(err.Error(), "permission") {
		t.Fatalf("want empty-permission error, got %v", err)
	}
}

func TestRenderRejectsContainerPathCollisionAcrossVFAndPF(t *testing.T) {
	inv := pfInventory()
	pf := inv.Functions["pf0"]
	// The PF control node would land on the same container path as the VF node
	// while backing a different host node.
	pf.Nodes[0].ContainerPath = "/dev/accel0"
	pf.Nodes[0].Path = "/dev/pf0-other"
	inv.Functions["pf0"] = pf
	alloc := model.Allocation{ID: "a", RequestID: "r", ObservationGeneration: 3, ManifestGeneration: 4, FunctionIDs: []string{"pf0", "vf0"}}
	_, err := Render(inv, alloc)
	if err == nil || !strings.Contains(err.Error(), "container path") {
		t.Fatalf("want collision error, got %v", err)
	}
}

func TestRenderAcceptsSameHostNodeSharedInContainer(t *testing.T) {
	// Identical host -> container mappings are allowed (idempotent), only
	// divergent host nodes colliding on one path are rejected.
	inv := pfInventory()
	pf := inv.Functions["pf0"]
	pf.Nodes[0].Path = "/dev/vf0"
	pf.Nodes[0].ContainerPath = "/dev/accel0"
	inv.Functions["pf0"] = pf
	alloc := model.Allocation{ID: "a", RequestID: "r", ObservationGeneration: 3, ManifestGeneration: 4, FunctionIDs: []string{"pf0", "vf0"}}
	if _, err := Render(inv, alloc); err != nil {
		t.Fatalf("identical mapping must not collide: %v", err)
	}
}

func TestReadbackInfersMissingRoleAnnotation(t *testing.T) {
	inv := pfInventory()
	alloc := model.Allocation{ID: "a", RequestID: "r", ObservationGeneration: 3, ManifestGeneration: 4, FunctionIDs: []string{"pf0", "vf0"}}
	spec, err := Render(inv, alloc)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a legacy spec rendered before role tracking existed.
	for i := range spec.Devices {
		delete(spec.Devices[i].Annotations, RoleAnnotation)
	}
	v := ValidateReadback(spec, inv)
	if !v.Valid {
		t.Fatalf("legacy spec must remain valid: %v", v.Errors)
	}
	if len(v.RequestedDevices) != 1 || v.RequestedDevices[0] != "vf0" ||
		len(v.AttachedPFDevices) != 1 || v.AttachedPFDevices[0] != "pf0" {
		t.Fatalf("roles not inferred: requested=%v attached=%v", v.RequestedDevices, v.AttachedPFDevices)
	}
	hasWarning := false
	for _, w := range v.Warnings {
		if strings.Contains(w, "missing role annotation") {
			hasWarning = true
		}
	}
	if !hasWarning {
		t.Fatalf("missing-annotation warning absent: %v", v.Warnings)
	}
}

func TestReadbackFlagsRoleMismatch(t *testing.T) {
	inv := pfInventory()
	alloc := model.Allocation{ID: "a", RequestID: "r", ObservationGeneration: 3, ManifestGeneration: 4, FunctionIDs: []string{"vf0"}}
	spec, err := Render(inv, alloc)
	if err != nil {
		t.Fatal(err)
	}
	// Tamper: mark the VF device as a PF.
	for i := range spec.Devices {
		if spec.Devices[i].Annotations["topofabric.io/pci"] == "0000:00:00.1" {
			spec.Devices[i].Annotations[RoleAnnotation] = rolePF
		}
	}
	v := ValidateReadback(spec, inv)
	if v.Valid {
		t.Fatal("role mismatch must invalidate readback")
	}
	found := false
	for _, e := range v.Errors {
		if strings.Contains(e, "role") {
			found = true
		}
	}
	if !found {
		t.Fatalf("role error missing from %v", v.Errors)
	}
}
