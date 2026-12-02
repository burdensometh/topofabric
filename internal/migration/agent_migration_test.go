package migration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"topofabric/internal/control"
	"topofabric/internal/discovery"
	"topofabric/internal/manifest"
	"topofabric/internal/migration"
	"topofabric/internal/model"
	"topofabric/internal/state"
)

func migFacadeFixtureRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", "testdata", "healthy"))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// writeMigLegacyV1 emits a real v1 sample through the retained old writer.
func writeMigLegacyV1(t *testing.T, path, root string) {
	t.Helper()
	inv, err := (discovery.Scanner{Root: root}).Scan(1)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := discovery.EncodeLegacyV1(&buf, inv); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o640); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateFacadeAndNameReadback(t *testing.T) {
	root := migFacadeFixtureRoot(t)
	dir := t.TempDir()
	source := filepath.Join(dir, "v1", "inventory.json")
	target := filepath.Join(dir, "v2", "inventory.json")
	writeMigLegacyV1(t, source, root)

	report, err := migration.Migrate(context.Background(), migration.Config{
		Source: source,
		Target: target,
		Root:   root,
	})
	if err != nil {
		t.Fatalf("migration.Migrate: %v", err)
	}
	if len(report.FunctionNames) != 4 || report.Generation != 1 {
		t.Fatalf("bad report: %#v", report)
	}

	inv, err := migration.Readback(target)
	if err != nil {
		t.Fatalf("readback: %v", err)
	}
	if f := inv.Functions["vf-a0"]; f.Nodes[0].Major != 240 || f.Nodes[0].Minor != 1 {
		t.Fatalf("missing enriched node numbers: %#v", f.Nodes[0])
	}
	if f := inv.Functions["vf-b1"]; f.Nodes[0].Minor != 4 || f.NUMANode != 1 {
		t.Fatalf("vf-b1 metadata wrong: %#v", f)
	}
}

func TestMigrateCLIRunnerPrintsReceipt(t *testing.T) {
	root := migFacadeFixtureRoot(t)
	dir := t.TempDir()
	source := filepath.Join(dir, "inventory.json")
	target := filepath.Join(dir, "migrated.json")
	writeMigLegacyV1(t, source, root)

	var stdout bytes.Buffer
	err := migration.RunCLI([]string{
		"--input", source,
		"--output", target,
		"--root", root,
		"--generation", "3",
	}, &stdout)
	if err != nil {
		t.Fatalf("RunCLI: %v", err)
	}
	var report migration.Report
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("receipt not JSON: %v\n%s", err, stdout.String())
	}
	if report.Operation != "migrated" || report.Generation != 3 || len(report.FunctionNames) != 4 {
		t.Fatalf("CLI receipt wrong: %#v", report)
	}
	inv, err := discovery.ReadMigrated(target)
	if err != nil {
		t.Fatal(err)
	}
	if inv.Generation != 3 {
		t.Fatalf("CLI generation not applied: %d", inv.Generation)
	}

	// Re-running the CLI is the reopen path and reports already-migrated.
	var again bytes.Buffer
	if err := migration.RunCLI([]string{"--input", source, "--output", target, "--root", root}, &again); err != nil {
		t.Fatalf("re-run CLI: %v", err)
	}
	var second migration.Report
	if err := json.Unmarshal(again.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	if second.Operation != "already-migrated" {
		t.Fatalf("second CLI run operation = %q", second.Operation)
	}
}

// TestMigratedInventoryDrivesReadbackPipeline proves the migrated document is
// not just parseable: its enriched nodes render a CDI spec that publishes
// atomically and validates on reopen through the state journal and the same
// readback validator used by `topofabric inspect`. The v1 record has no
// vf_index (the baseline decoder leaves it -1 and migration never invents
// fields), so matcher selection is out of scope here; the allocation identity
// uses the original function names the matcher would return.
func TestMigratedInventoryDrivesReadbackPipeline(t *testing.T) {
	root := migFacadeFixtureRoot(t)
	dir := t.TempDir()
	v1Path := filepath.Join(dir, "v1.json")
	v2Path := filepath.Join(dir, "v2.json")
	writeMigLegacyV1(t, v1Path, root)

	if _, err := migration.Migrate(context.Background(), migration.Config{
		Source: v1Path, Target: v2Path, Root: root,
	}); err != nil {
		t.Fatal(err)
	}
	inv, err := migration.Readback(v2Path)
	if err != nil {
		t.Fatal(err)
	}

	stateDir := filepath.Join(dir, "state")
	store, err := state.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Observe(inv); err != nil {
		t.Fatalf("observe migrated inventory: %v", err)
	}
	alloc := model.Allocation{
		ID:                    "alloc-mig-g1",
		RequestID:             "migrated-r",
		ObservationGeneration: inv.Generation,
		ManifestGeneration:    2,
		FunctionIDs:           []string{"vf-a0", "vf-b0"},
		CreatedAt:             time.Unix(1_700_000_000, 0),
	}
	for _, id := range alloc.FunctionIDs {
		if _, ok := inv.Functions[id]; !ok {
			t.Fatalf("allocation uses non-original function name %q", id)
		}
	}
	if err := store.CommitAllocation(alloc); err != nil {
		t.Fatalf("commit allocation: %v", err)
	}
	spec, err := manifest.Render(inv, alloc)
	if err != nil {
		t.Fatalf("render CDI from migrated inventory: %v", err)
	}
	publisher := manifest.Publisher{Dir: filepath.Join(stateDir, "cdi")}
	publication, err := publisher.Publish(alloc.ID, spec)
	if err != nil {
		t.Fatalf("publish CDI: %v", err)
	}
	if err := store.RecordManifest(state.ManifestRecord{
		AllocationID: alloc.ID,
		Generation:   alloc.ManifestGeneration,
		Path:         publication.Path,
		SHA256:       publication.SHA256,
		PublishedAt:  time.Unix(1_700_000_001, 0),
	}); err != nil {
		t.Fatalf("record manifest: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, report, err := control.Reopen(stateDir)
	if err != nil {
		t.Fatalf("reopen state: %v", err)
	}
	defer reopened.Close()
	if len(report.Allocations) != 1 {
		t.Fatalf("reopen allocations = %d, report=%#v errors=%v", len(report.Allocations), report.Allocations, report.Errors)
	}
	item := report.Allocations[0]
	if !item.Valid {
		t.Fatalf("migrated-manifest readback invalid: %s", strings.Join(report.Errors, "; "))
	}
	if item.SHA256 != publication.SHA256 {
		t.Fatal("manifest digest mismatch across reopen")
	}

	// Direct readback validation against the migrated inventory must agree.
	specRead, pub, err := manifest.Read(publication.Path)
	if err != nil {
		t.Fatal(err)
	}
	validation := manifest.ValidateReadback(specRead, inv)
	if !validation.Valid {
		t.Fatalf("ValidateReadback failed: %v", validation.Errors)
	}
	if validation.ObservationGeneration != inv.Generation {
		t.Fatalf("observation generation read back = %d", validation.ObservationGeneration)
	}
	if pub.SHA256 != publication.SHA256 {
		t.Fatal("read digest differs")
	}
}

func TestMigrateRecoverSweepsTemps(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, ".topofabric-migrate-dead.tmp")
	if err := os.WriteFile(stale, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	removed, err := migration.Recover(dir)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("stale temp was not removed")
	}
	if removed, err := migration.Recover(dir); err != nil || removed != 0 {
		t.Fatalf("second Recover = (%d, %v), want (0, nil)", removed, err)
	}
}

func TestMigrateCLIAliasFlags(t *testing.T) {
	root := migFacadeFixtureRoot(t)
	dir := t.TempDir()
	source := filepath.Join(dir, "v1.json")
	target := filepath.Join(dir, "out.json")
	writeMigLegacyV1(t, source, root)

	var stdout bytes.Buffer
	if err := migration.RunCLI([]string{"--v1", source, "--catalog", root, "--out", target}, &stdout); err != nil {
		t.Fatalf("alias CLI flags: %v", err)
	}
	var report migration.Report
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("receipt not JSON: %v", err)
	}
	if report.Operation != "migrated" || report.Target != target {
		t.Fatalf("alias flags not honored: %#v", report)
	}
	if _, err := migration.Readback(target); err != nil {
		t.Fatalf("alias output unreadable: %v", err)
	}
}
