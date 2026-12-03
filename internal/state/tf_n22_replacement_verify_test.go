package state

import (
	"path/filepath"
	"testing"
	"time"
	"topofabric/internal/model"
)

// tfN22ReplacementInventory builds three healthy VFs on two PFs with a shared NUMA
// layout suitable for a one-for-one swap: a=[vf0,vf1] across pf0/pf1, and
// vf2 on pf0 in NUMA 0 (a legal incoming for vf0 while keeping vf1).
func tfN22ReplacementInventory() model.Inventory {
	mk := func(id, pci, pf string, vf, group, numa int) model.Function {
		return model.Function{
			ID: id, PCIAddress: pci, Vendor: "0x1af4", Device: "0x1050", Driver: "vfio-pci",
			PF: pf, VFIndex: vf, IOMMUGroup: group, NUMANode: numa, Health: model.Healthy, Generation: 1,
			Nodes: []model.DeviceNode{{Path: "/dev/topofabric/" + id, Type: "c", Major: 240, Minor: vf + 1, Permissions: "rw"}},
		}
	}
	return model.Inventory{
		Generation: 1, ObservedAt: time.Unix(1, 0).UTC(),
		Functions: map[string]model.Function{
			"vf0": mk("vf0", "0000:3b:00.1", "pf-a", 0, 41, 0),
			"vf1": mk("vf1", "0000:5e:00.1", "pf-b", 0, 51, 0),
			"vf2": mk("vf2", "0000:3b:00.2", "pf-a", 1, 42, 0),
		},
		Aliases: map[string]string{},
	}
}

func tfN22ReplacementConstraints() model.Request {
	return model.Request{ID: "r", Count: 2, RequireSameNUMA: true, RequireDistinctPF: true}
}

func TestTFN22ReplacementCommitSwitchesStateAndReplays(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Observe(tfN22ReplacementInventory()); err != nil {
		t.Fatal(err)
	}
	alloc := model.Allocation{
		ID: "alloc-r-g1", RequestID: "r", ObservationGeneration: 1, ManifestGeneration: 3,
		FunctionIDs: []string{"vf0", "vf1"}, CreatedAt: time.Unix(2, 0).UTC(),
	}
	if err := s.CommitAllocation(alloc); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordManifest(ManifestRecord{AllocationID: alloc.ID, Generation: 3, Path: filepath.Join(dir, "cdi", "alloc-r-g1.json"), SHA256: "old-sha", PublishedAt: time.Unix(3, 0).UTC()}); err != nil {
		t.Fatal(err)
	}

	r := Replacement{
		ID:                    "repl-alloc-r-g1-vf0",
		AllocationID:          alloc.ID,
		RequestID:             "r",
		VictimID:              "vf0",
		KeptIDs:               []string{"vf1"},
		IncomingID:            "vf2",
		FunctionIDs:           []string{"vf1", "vf2"},
		Constraints:           tfN22ReplacementConstraints(),
		ObservationGeneration: 1,
		ManifestGeneration:    4,
		OldManifest:           ReplacementManifest{Generation: 3, Path: filepath.Join(dir, "cdi", "alloc-r-g1.json"), SHA256: "old-sha"},
	}
	if err := s.BeginReplacement(r); err != nil {
		t.Fatalf("BeginReplacement: %v", err)
	}
	// Before commit the old allocation and reservations are untouched and the
	// active manifest still points at the original record.
	view := s.View()
	if got := view.Allocations[alloc.ID].FunctionIDs; len(got) != 2 || got[0] != "vf0" {
		t.Fatalf("begin mutated allocation: %v", got)
	}
	if view.Reserved["vf0"] != alloc.ID || view.Reserved["vf2"] != "" {
		t.Fatalf("begin mutated reservations: %#v", view.Reserved)
	}
	if view.Manifests[alloc.ID].SHA256 != "old-sha" {
		t.Fatal("active manifest changed at begin")
	}

	r.NewManifest = &ReplacementManifest{Generation: 4, Path: filepath.Join(dir, "cdi", "repl.json"), SHA256: "new-sha", PublishedAt: time.Unix(4, 0).UTC()}
	if err := s.RecordReplacementPublished(r); err != nil {
		t.Fatalf("RecordReplacementPublished: %v", err)
	}
	if err := s.CommitReplacement(r); err != nil {
		t.Fatalf("CommitReplacement: %v", err)
	}

	view = s.View()
	got := view.Allocations[alloc.ID]
	if len(got.FunctionIDs) != 2 || got.FunctionIDs[0] != "vf1" || got.FunctionIDs[1] != "vf2" {
		t.Fatalf("committed allocation = %v", got.FunctionIDs)
	}
	if got.Stale {
		t.Fatal("allocation stale after commit")
	}
	if view.Reserved["vf0"] != "" {
		t.Fatalf("victim still reserved: %#v", view.Reserved)
	}
	if view.Reserved["vf1"] != alloc.ID || view.Reserved["vf2"] != alloc.ID {
		t.Fatalf("new set reservations wrong: %#v", view.Reserved)
	}
	if view.Manifests[alloc.ID].SHA256 != "new-sha" || view.Manifests[alloc.ID].Path != filepath.Join(dir, "cdi", "repl.json") {
		t.Fatalf("active manifest not switched: %#v", view.Manifests[alloc.ID])
	}
	if view.Replacements[r.ID].Status != ReplacementCommitted {
		t.Fatalf("replacement status = %s", view.Replacements[r.ID].Status)
	}
	if open := view.OpenReplacements(); len(open) != 0 {
		t.Fatalf("committed replacement still open: %#v", open)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen: the committed switch is reconstructed from the checksummed log.
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	rv := reopened.View()
	if strings := rv.Allocations[alloc.ID].FunctionIDs; len(strings) != 2 || strings[0] != "vf1" || strings[1] != "vf2" {
		t.Fatalf("replayed allocation = %v", strings)
	}
	if rv.Reserved["vf0"] != "" || rv.Reserved["vf2"] != alloc.ID {
		t.Fatalf("replayed reservations wrong: %#v", rv.Reserved)
	}
	if rv.Manifests[alloc.ID].SHA256 != "new-sha" {
		t.Fatalf("replayed active manifest = %#v", rv.Manifests[alloc.ID])
	}
	if rv.Replacements[r.ID].Status != ReplacementCommitted {
		t.Fatal("replayed replacement not committed")
	}
}

func TestTFN22ReplacementCommitRejectsCrossOwnerConflict(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Observe(tfN22ReplacementInventory()); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitAllocation(model.Allocation{ID: "alloc-a", RequestID: "r", ObservationGeneration: 1, ManifestGeneration: 2, FunctionIDs: []string{"vf0", "vf1"}, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	r := Replacement{
		ID: "repl-a-vf0", AllocationID: "alloc-a", RequestID: "r", VictimID: "vf0",
		KeptIDs: []string{"vf1"}, IncomingID: "vf2", FunctionIDs: []string{"vf1", "vf2"},
		Constraints: tfN22ReplacementConstraints(), ObservationGeneration: 1, ManifestGeneration: 4,
	}
	if err := s.BeginReplacement(r); err != nil {
		t.Fatal(err)
	}
	// Another allocation claims the incoming device before the commit.
	if err := s.CommitAllocation(model.Allocation{ID: "alloc-b", RequestID: "rb", ObservationGeneration: 1, ManifestGeneration: 5, FunctionIDs: []string{"vf2"}, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	r.NewManifest = &ReplacementManifest{Generation: 4, Path: "/tmp/repl.json", SHA256: "sha"}
	if err := s.CommitReplacement(r); err == nil {
		t.Fatal("commit over a device reserved by another allocation must fail")
	}
	view := s.View()
	if view.Reserved["vf2"] != "alloc-b" {
		t.Fatalf("conflict commit mutated reservation: %#v", view.Reserved)
	}
	if view.Manifests["alloc-a"] != (ManifestRecord{}) {
		t.Fatal("failed commit must not install a manifest record")
	}
	if view.Replacements[r.ID].Status != ReplacementPrepared {
		t.Fatalf("saga status after failed commit = %s", view.Replacements[r.ID].Status)
	}
}

func TestTFN22BeginReplacementRejectsInvalidPlans(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Observe(tfN22ReplacementInventory()); err != nil {
		t.Fatal(err)
	}
	base := model.Allocation{ID: "alloc-a", RequestID: "r", ObservationGeneration: 1, ManifestGeneration: 2, FunctionIDs: []string{"vf0", "vf1"}, CreatedAt: time.Now()}
	if err := s.CommitAllocation(base); err != nil {
		t.Fatal(err)
	}
	good := Replacement{
		ID: "repl-1", AllocationID: "alloc-a", VictimID: "vf0",
		KeptIDs: []string{"vf1"}, IncomingID: "vf2", FunctionIDs: []string{"vf1", "vf2"},
		Constraints: tfN22ReplacementConstraints(),
	}
	if err := s.BeginReplacement(good); err != nil {
		t.Fatalf("good plan rejected: %v", err)
	}
	// A second open replacement for the same allocation is refused.
	second := good
	second.ID = "repl-2"
	if err := s.BeginReplacement(second); err == nil {
		t.Fatal("concurrent open replacement for same allocation accepted")
	}
	// Victim not a member.
	bad := good
	bad.ID = "repl-3"
	bad.VictimID = "vf2"
	if err := s.BeginReplacement(bad); err == nil {
		t.Fatal("plan with non-member victim accepted")
	}
	// New set still containing the victim.
	bad = good
	bad.ID = "repl-4"
	bad.FunctionIDs = []string{"vf0", "vf2"}
	if err := s.BeginReplacement(bad); err == nil {
		t.Fatal("plan keeping victim in new set accepted")
	}
	// Duplicate replacement id.
	if err := s.BeginReplacement(good); err == nil {
		t.Fatal("duplicate replacement id accepted")
	}
}
