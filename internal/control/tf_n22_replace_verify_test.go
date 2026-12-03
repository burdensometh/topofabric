package control

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"topofabric/internal/discovery"
	"topofabric/internal/manifest"
	"topofabric/internal/model"
	"topofabric/internal/state"
)

const tfN22HealthyRootRel = "../../testdata/healthy"

func tfN22HealthyRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(tfN22HealthyRootRel)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func tfN22NewReplaceTestService(t *testing.T) (*Service, *state.Store, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	cdiDir := filepath.Join(dir, "cdi")
	svc := &Service{Store: store, Publisher: manifest.Publisher{Dir: cdiDir}}
	return svc, store, dir
}

func tfN22SwapRequest() model.Request {
	n := 0
	return model.Request{ID: "r", Count: 2, PreferredNUMA: &n, RequireSameNUMA: true, RequireDistinctPF: true}
}

func tfN22ReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

// The fixture allocates [vf-a0, vf-b0] for the standard swap request;
// vf-a1 is the healthy same-NUMA, distinct-PF replacement for vf-a0.
func TestTFN22ReplaceKeepsHealthyPeerAndCommitsNewSet(t *testing.T) {
	svc, store, dir := tfN22NewReplaceTestService(t)
	defer store.Close()
	root := tfN22HealthyRoot(t)

	inv, err := svc.Observe(discovery.Scanner{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	req := tfN22SwapRequest()
	receipt, err := svc.Allocate(req)
	if err != nil {
		t.Fatal(err)
	}
	allocID := receipt.Allocation.ID
	if got := receipt.Allocation.FunctionIDs; strings.Join(got, ",") != "vf-a0,vf-b0" {
		t.Fatalf("initial allocation = %v, want [vf-a0 vf-b0]", got)
	}
	oldRecord := store.View().Manifests[allocID]
	if oldRecord.Path == "" {
		t.Fatal("missing old manifest record")
	}
	oldBytes := tfN22ReadFile(t, oldRecord.Path)
	oldSpec, oldPub, err := manifest.Read(oldRecord.Path)
	if err != nil {
		t.Fatal(err)
	}
	if oldPub.SHA256 != oldRecord.SHA256 {
		t.Fatal("old manifest digest mismatch before replacement")
	}
	if !tfN22SpecHasPCI(oldSpec, "0000:3b:00.1") || !tfN22SpecHasPCI(oldSpec, "0000:5e:00.1") {
		t.Fatalf("old manifest does not describe the original set: %+v", oldSpec.Devices)
	}
	if got := oldSpec.Annotations["topofabric.io/observation-generation"]; got != "1" {
		t.Fatalf("old manifest generation annotation = %q, want 1", got)
	}

	repl, err := svc.Replace(ReplaceRequest{AllocationID: allocID, VictimID: "vf-a0", Request: req})
	if err != nil {
		t.Fatalf("Replace: %v", err)
	}
	if repl.Replacement == nil || repl.Replacement.Status != state.ReplacementCommitted {
		t.Fatalf("bad replacement receipt: %#v", repl)
	}
	if repl.Resumed {
		t.Fatal("first Replace of a fresh plan must report Resumed=false")
	}
	if repl.Allocation == nil || strings.Join(repl.Allocation.FunctionIDs, ",") != "vf-a1,vf-b0" {
		t.Fatalf("new allocation set = %#v", repl.Allocation)
	}
	if repl.ManifestPath == oldRecord.Path || repl.ManifestPath == "" {
		t.Fatalf("active manifest path did not switch: old=%q new=%q", oldRecord.Path, repl.ManifestPath)
	}
	if nodes := repl.Allocation.ResolvedNodes; nodes["accelerator-b"] != "/dev/topofabric/vf-a1" || nodes["accelerator-c"] != "/dev/topofabric/vf-b0" {
		t.Fatalf("resolved nodes not rebuilt for new set: %#v", nodes)
	}
	if _, staleAlias := repl.Allocation.ResolvedNodes["accelerator-a"]; staleAlias {
		t.Fatalf("victim alias still resolved after commit: %#v", repl.Allocation.ResolvedNodes)
	}

	view := store.View()
	alloc := view.Allocations[allocID]
	if strings.Join(alloc.FunctionIDs, ",") != "vf-a1,vf-b0" {
		t.Fatalf("committed allocation = %v", alloc.FunctionIDs)
	}
	if alloc.Stale {
		t.Fatal("committed replacement left allocation stale")
	}
	if alloc.ObservationGeneration != inv.Generation {
		t.Fatalf("observation generation = %d, want %d", alloc.ObservationGeneration, inv.Generation)
	}
	if owner := view.Reserved["vf-a0"]; owner != "" {
		t.Fatalf("victim vf-a0 still reserved by %s after commit", owner)
	}
	if view.Reserved["vf-a1"] != allocID || view.Reserved["vf-b0"] != allocID {
		t.Fatalf("new set reservations wrong: %#v", view.Reserved)
	}
	if len(view.Manifests) != 1 {
		t.Fatalf("expected exactly one active manifest record, got %d", len(view.Manifests))
	}
	active := view.Manifests[allocID]
	if active.Path != repl.ManifestPath || active.SHA256 != repl.Replacement.NewManifest.SHA256 {
		t.Fatal("active manifest record does not match committed replacement")
	}
	if len(view.Replacements) != 1 || view.Replacements[repl.Replacement.ID].Status != state.ReplacementCommitted {
		t.Fatalf("replacement map wrong: %#v", view.Replacements)
	}

	// The new manifest is readable and validates against the current inventory.
	newSpec, newPub, err := manifest.Read(repl.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if newPub.SHA256 != active.SHA256 {
		t.Fatal("new manifest digest mismatch")
	}
	validation := manifest.ValidateReadback(newSpec, view.Inventory)
	if !validation.Valid {
		t.Fatalf("new manifest readback invalid: %v", validation.Errors)
	}
	if tfN22SpecHasPCI(newSpec, "0000:3b:00.1") {
		t.Fatal("new manifest still references victim pci 0000:3b:00.1")
	}
	if !tfN22SpecHasPCI(newSpec, "0000:3b:00.2") || !tfN22SpecHasPCI(newSpec, "0000:5e:00.1") {
		t.Fatalf("new manifest missing incoming/kept pci: %+v", newSpec.Devices)
	}
	inspections, err := svc.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	if len(inspections) != 1 || !inspections[0].Valid {
		t.Fatalf("inspect after replace = %#v", inspections)
	}

	// The original manifest file is untouched and remains readable at its
	// original generation (the original generation artifact).
	afterOld := tfN22ReadFile(t, oldRecord.Path)
	if string(afterOld) != string(oldBytes) {
		t.Fatal("original manifest bytes changed during replacement")
	}
	oldSpecAgain, _, err := manifest.Read(oldRecord.Path)
	if err != nil {
		t.Fatalf("old manifest no longer readable: %v", err)
	}
	if got := oldSpecAgain.Annotations["topofabric.io/observation-generation"]; got != "1" {
		t.Fatalf("old manifest generation drifted to %q", got)
	}
	if !tfN22SpecHasPCI(oldSpecAgain, "0000:3b:00.1") {
		t.Fatal("old manifest lost its original device set")
	}

	// Reopen replays the committed saga and reports the allocation valid.
	store.Close()
	reopened, report, err := Reopen(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if len(report.Errors) != 0 {
		t.Fatalf("reopen errors: %v", report.Errors)
	}
	if report.InventoryGeneration != 1 || len(report.Allocations) != 1 || !report.Allocations[0].Valid {
		t.Fatalf("reopen report wrong: %#v", report.Allocations)
	}
	if len(report.Replacements) != 1 || report.Replacements[0].Status != string(state.ReplacementCommitted) || report.Replacements[0].Resumable {
		t.Fatalf("reopen replacements wrong: %#v", report.Replacements)
	}

	// A reopened service has nothing to resume and a repeated Replace is
	// idempotent: no second lineage or manifest appears.
	svc2 := &Service{Store: reopened, Publisher: manifest.Publisher{Dir: filepath.Join(dir, "cdi")}}
	resumed, err := svc2.ResumeReplacements()
	if err != nil {
		t.Fatal(err)
	}
	if len(resumed) != 0 {
		t.Fatalf("expected no open replacements after reopen, got %d", len(resumed))
	}
	again, err := svc2.Replace(ReplaceRequest{AllocationID: allocID, VictimID: "vf-a0", Request: req})
	if err != nil {
		t.Fatalf("idempotent Replace after commit: %v", err)
	}
	if again.ManifestPath != repl.ManifestPath {
		t.Fatalf("idempotent retry changed manifest path: %q vs %q", again.ManifestPath, repl.ManifestPath)
	}
	if len(reopened.View().Replacements) != 1 || len(reopened.View().Manifests) != 1 {
		t.Fatal("retry created duplicate replacement/manifest records")
	}
}

func TestTFN22ReplaceIncomingCannotStealOtherAllocation(t *testing.T) {
	svc, store, _ := tfN22NewReplaceTestService(t)
	defer store.Close()
	if _, err := svc.Observe(discovery.Scanner{Root: tfN22HealthyRoot(t)}); err != nil {
		t.Fatal(err)
	}
	req := tfN22SwapRequest()
	first, err := svc.Allocate(req)
	if err != nil {
		t.Fatal(err)
	}
	alloc1 := first.Allocation.ID
	oldPath := store.View().Manifests[alloc1].Path

	// A second workload takes the only eligible same-PF sibling vf-a1.
	second, err := svc.Allocate(model.Request{ID: "r2", Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	alloc2 := second.Allocation.ID
	if strings.Join(second.Allocation.FunctionIDs, ",") != "vf-a1" {
		t.Fatalf("second allocation = %v, want [vf-a1]", second.Allocation.FunctionIDs)
	}
	if store.View().Reserved["vf-a1"] != alloc2 {
		t.Fatalf("vf-a1 not owned by %s: %#v", alloc2, store.View().Reserved)
	}

	_, err = svc.Replace(ReplaceRequest{AllocationID: alloc1, VictimID: "vf-a0", Request: req})
	if err == nil || !strings.Contains(err.Error(), "no replacement") {
		t.Fatalf("auto swap with stolen candidate should fail with no replacement, got %v", err)
	}
	_, err = svc.Replace(ReplaceRequest{AllocationID: alloc1, VictimID: "vf-a0", IncomingID: "vf-a1", Request: req})
	if err == nil || !strings.Contains(err.Error(), "reserved by "+alloc2) {
		t.Fatalf("explicit stolen candidate should be rejected, got %v", err)
	}

	after := store.View()
	if strings.Join(after.Allocations[alloc1].FunctionIDs, ",") != "vf-a0,vf-b0" {
		t.Fatalf("failed replace mutated allocation: %v", after.Allocations[alloc1].FunctionIDs)
	}
	if after.Manifests[alloc1].Path != oldPath {
		t.Fatal("active manifest path changed after failed replace")
	}
	if after.Reserved["vf-a0"] != alloc1 || after.Reserved["vf-b0"] != alloc1 || after.Reserved["vf-a1"] != alloc2 {
		t.Fatalf("reservations changed after failed replace: %#v", after.Reserved)
	}
	if len(after.Replacements) != 0 {
		t.Fatalf("failed planning must not persist a replacement, got %#v", after.Replacements)
	}
	// Both original manifests remain valid.
	validations, err := svc.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	if len(validations) != 2 {
		t.Fatalf("expected 2 active manifests, got %d", len(validations))
	}
	for _, v := range validations {
		if !v.Valid {
			t.Fatalf("manifest invalid after rejected swap: %v", v.Errors)
		}
	}
}

func TestTFN22ReplacePublishFailureRetriesAndResumesAfterReopen(t *testing.T) {
	svc, store, dir := tfN22NewReplaceTestService(t)
	if _, err := svc.Observe(discovery.Scanner{Root: tfN22HealthyRoot(t)}); err != nil {
		t.Fatal(err)
	}
	req := tfN22SwapRequest()
	first, err := svc.Allocate(req)
	if err != nil {
		t.Fatal(err)
	}
	allocID := first.Allocation.ID
	replID := "repl-" + allocID + "-vf-a0"
	oldRecord := store.View().Manifests[allocID]
	oldBytes := tfN22ReadFile(t, oldRecord.Path)

	// The new-manifest rename fails: the old manifest must stay the sole
	// readable/active manifest and the confirmed plan must be durable.
	svc.Publisher.BeforeRename = func(_, _ string) error { return errors.New("injected rename failure") }
	_, err = svc.Replace(ReplaceRequest{AllocationID: allocID, VictimID: "vf-a0", Request: req})
	if err == nil || !strings.Contains(err.Error(), "publish replacement") {
		t.Fatalf("expected publish failure, got %v", err)
	}

	if string(tfN22ReadFile(t, oldRecord.Path)) != string(oldBytes) {
		t.Fatal("failed publish modified the old manifest")
	}
	view := store.View()
	if view.Manifests[allocID].SHA256 != oldRecord.SHA256 || view.Manifests[allocID].Path != oldRecord.Path {
		t.Fatal("active manifest record switched despite publish failure")
	}
	alloc := view.Allocations[allocID]
	if strings.Join(alloc.FunctionIDs, ",") != "vf-a0,vf-b0" {
		t.Fatalf("allocation mutated by failed publish: %v", alloc.FunctionIDs)
	}
	if view.Reserved["vf-a0"] != allocID || view.Reserved["vf-a1"] != "" {
		t.Fatalf("reservations wrong during failed window: %#v", view.Reserved)
	}
	r, ok := view.Replacements[replID]
	if !ok {
		t.Fatalf("confirmed replacement %s not durable: %#v", replID, view.Replacements)
	}
	if r.Status != state.ReplacementPrepared || r.IncomingID != "vf-a1" || r.NewManifest != nil {
		t.Fatalf("unexpected durable replacement: %#v", r)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "cdi"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".topofabric-") || strings.Contains(e.Name(), "repl-") {
			t.Fatalf("failed publish left staging artifact %s", e.Name())
		}
	}
	store.Close()

	// Reopen in a new process-like service with a healthy publisher and resume.
	reopened, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	svc2 := &Service{Store: reopened, Publisher: manifest.Publisher{Dir: filepath.Join(dir, "cdi")}}
	receipts, err := svc2.ResumeReplacements()
	if err != nil {
		t.Fatalf("resume after reopen: %v", err)
	}
	if len(receipts) != 1 || receipts[0].Replacement.Status != state.ReplacementCommitted {
		t.Fatalf("resume receipts wrong: %#v", receipts)
	}
	view2 := reopened.View()
	if strings.Join(view2.Allocations[allocID].FunctionIDs, ",") != "vf-a1,vf-b0" {
		t.Fatalf("resumed allocation wrong: %v", view2.Allocations[allocID].FunctionIDs)
	}
	if view2.Reserved["vf-a0"] != "" || view2.Reserved["vf-a1"] != allocID {
		t.Fatalf("resumed reservations wrong: %#v", view2.Reserved)
	}
	if string(tfN22ReadFile(t, oldRecord.Path)) != string(oldBytes) {
		t.Fatal("old manifest changed across resume")
	}
	validations, err := svc2.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	if len(validations) != 1 || !validations[0].Valid {
		t.Fatalf("resumed manifest invalid: %#v", validations)
	}
	tfN22AssertSingleManifestEvent(t, dir)
}

func TestTFN22ReplaceRetryOnSameServiceAdoptsPlan(t *testing.T) {
	svc, store, _ := tfN22NewReplaceTestService(t)
	defer store.Close()
	if _, err := svc.Observe(discovery.Scanner{Root: tfN22HealthyRoot(t)}); err != nil {
		t.Fatal(err)
	}
	req := tfN22SwapRequest()
	first, err := svc.Allocate(req)
	if err != nil {
		t.Fatal(err)
	}
	allocID := first.Allocation.ID

	svc.Publisher.BeforeRename = func(_, _ string) error { return errors.New("transient failure") }
	if _, err := svc.Replace(ReplaceRequest{AllocationID: allocID, VictimID: "vf-a0", Request: req}); err == nil {
		t.Fatal("first replace should fail")
	}
	svc.Publisher.BeforeRename = nil

	// Retry with the same service/request must adopt the confirmed lineage.
	receipt, err := svc.Replace(ReplaceRequest{AllocationID: allocID, VictimID: "vf-a0", Request: req})
	if err != nil {
		t.Fatalf("retry replace: %v", err)
	}
	if !receipt.Resumed {
		t.Fatal("retry adopting an open saga must report Resumed=true")
	}
	if receipt.Replacement.ID != "repl-"+allocID+"-vf-a0" {
		t.Fatalf("retry created a new lineage: %s", receipt.Replacement.ID)
	}
	view := store.View()
	if len(view.Replacements) != 1 || len(view.Manifests) != 1 {
		t.Fatalf("retry produced duplicate records: replacements=%d manifests=%d", len(view.Replacements), len(view.Manifests))
	}
	if strings.Join(view.Allocations[allocID].FunctionIDs, ",") != "vf-a1,vf-b0" {
		t.Fatalf("retry did not commit new set: %v", view.Allocations[allocID].FunctionIDs)
	}
}

func TestTFN22ReplaceCommitJournalFailureRecovers(t *testing.T) {
	svc, store, _ := tfN22NewReplaceTestService(t)
	defer store.Close()
	if _, err := svc.Observe(discovery.Scanner{Root: tfN22HealthyRoot(t)}); err != nil {
		t.Fatal(err)
	}
	req := tfN22SwapRequest()
	first, err := svc.Allocate(req)
	if err != nil {
		t.Fatal(err)
	}
	allocID := first.Allocation.ID
	replID := "repl-" + allocID + "-vf-a0"

	// Fail the first commit event append (before it is written); the saga is
	// left at the published stage and must be continuable.
	commitAttempts := 0
	store.Journal().BeforeSync = func(e state.Event) error {
		if e.Type == "replacement.committed" {
			commitAttempts++
			if commitAttempts == 1 {
				return errors.New("injected journal sync failure")
			}
		}
		return nil
	}

	if _, err := svc.Replace(ReplaceRequest{AllocationID: allocID, VictimID: "vf-a0", Request: req}); err == nil {
		t.Fatal("replace should fail when commit event cannot be appended")
	}
	view := store.View()
	if view.Replacements[replID].Status != state.ReplacementPublished {
		t.Fatalf("expected published stage after commit append failure, got %s", view.Replacements[replID].Status)
	}
	if strings.Join(view.Allocations[allocID].FunctionIDs, ",") != "vf-a0,vf-b0" {
		t.Fatal("commit failure must not switch the allocation")
	}

	receipt, err := svc.ResumeReplacement(replID)
	if err != nil {
		t.Fatalf("resume after commit failure: %v", err)
	}
	if receipt.Replacement.Status != state.ReplacementCommitted {
		t.Fatalf("resume did not commit: %#v", receipt.Replacement)
	}
	view2 := store.View()
	if strings.Join(view2.Allocations[allocID].FunctionIDs, ",") != "vf-a1,vf-b0" {
		t.Fatalf("post-resume set wrong: %v", view2.Allocations[allocID].FunctionIDs)
	}
	if view2.Reserved["vf-a0"] != "" || view2.Reserved["vf-a1"] != allocID {
		t.Fatalf("post-resume reservations wrong: %#v", view2.Reserved)
	}
}

func TestTFN22ReplaceAfterHealthObservationClearsStale(t *testing.T) {
	svc, store, _ := tfN22NewReplaceTestService(t)
	defer store.Close()
	inv, err := svc.Observe(discovery.Scanner{Root: tfN22HealthyRoot(t)})
	if err != nil {
		t.Fatal(err)
	}
	req := tfN22SwapRequest()
	first, err := svc.Allocate(req)
	if err != nil {
		t.Fatal(err)
	}
	allocID := first.Allocation.ID
	if _, err := svc.SetHealth("vf-a0", model.Unhealthy); err != nil {
		t.Fatal(err)
	}
	if !store.View().Allocations[allocID].Stale {
		t.Fatal("allocation should be stale after victim health change")
	}

	if _, err := svc.Replace(ReplaceRequest{AllocationID: allocID, VictimID: "vf-a0", Request: req}); err != nil {
		t.Fatalf("replace unhealthy victim: %v", err)
	}
	alloc := store.View().Allocations[allocID]
	if alloc.Stale || alloc.StaleReason != "" {
		t.Fatalf("stale flag not cleared by commit: %#v", alloc)
	}
	if alloc.ObservationGeneration != inv.Generation+1 {
		t.Fatalf("generation = %d, want %d", alloc.ObservationGeneration, inv.Generation+1)
	}
	validations, err := svc.Inspect()
	if err != nil {
		t.Fatal(err)
	}
	if len(validations) != 1 || !validations[0].Valid {
		t.Fatalf("inspect after health-driven replace invalid: %#v", validations)
	}
	for _, w := range validations[0].Warnings {
		if strings.Contains(w, "differs from inventory") {
			t.Fatalf("new manifest generation mismatch warning: %q", w)
		}
	}
}

func TestTFN22ReplaceRejectsGroupViolationsAndUnknownMembers(t *testing.T) {
	svc, store, _ := tfN22NewReplaceTestService(t)
	defer store.Close()
	if _, err := svc.Observe(discovery.Scanner{Root: tfN22HealthyRoot(t)}); err != nil {
		t.Fatal(err)
	}
	req := tfN22SwapRequest()
	first, err := svc.Allocate(req)
	if err != nil {
		t.Fatal(err)
	}
	allocID := first.Allocation.ID

	// Keeping vf-a0 means the only same-PF sibling vf-a1 violates
	// distinct-PF and vf-b1 violates same-NUMA: no legal incoming.
	if _, err := svc.Replace(ReplaceRequest{AllocationID: allocID, VictimID: "vf-b0", Request: req}); err == nil {
		t.Fatal("replace of vf-b0 should have no satisfying replacement")
	}
	if _, err := svc.Replace(ReplaceRequest{AllocationID: allocID, VictimID: "vf-a0", IncomingID: "vf-b1", Request: req}); err == nil {
		t.Fatal("cross-NUMA incoming should be rejected")
	}
	if _, err := svc.Replace(ReplaceRequest{AllocationID: allocID, VictimID: "vf-ghost", Request: req}); err == nil {
		t.Fatal("unknown victim should be rejected")
	}
	if _, err := svc.Replace(ReplaceRequest{AllocationID: "alloc-missing-g1", VictimID: "vf-a0", Request: req}); err == nil {
		t.Fatal("missing allocation should be rejected")
	}
	view := store.View()
	if strings.Join(view.Allocations[allocID].FunctionIDs, ",") != "vf-a0,vf-b0" {
		t.Fatalf("state mutated by rejected replacements: %v", view.Allocations[allocID].FunctionIDs)
	}
	if len(view.Replacements) != 0 {
		t.Fatalf("rejected replacements persisted: %#v", view.Replacements)
	}
}

func tfN22SpecHasPCI(spec manifest.Spec, pci string) bool {
	for _, d := range spec.Devices {
		if d.Annotations["topofabric.io/pci"] == pci {
			return true
		}
	}
	return false
}

// tfN22AssertSingleManifestEvent checks the journal never records more than one
// manifest.published event for the original allocation lineage: replacement
// publication is carried by replacement.* events and the active pointer is
// switched by the commit event.
func tfN22AssertSingleManifestEvent(t *testing.T, dir string) {
	t.Helper()
	j, events, err := state.OpenJournal(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	var published, committed int
	for _, e := range events {
		switch e.Type {
		case "manifest.published":
			published++
		case "replacement.committed":
			committed++
		}
	}
	if published != 1 {
		t.Fatalf("expected exactly 1 manifest.published event, got %d", published)
	}
	if committed != 1 {
		t.Fatalf("expected exactly 1 replacement.committed event, got %d", committed)
	}
}
