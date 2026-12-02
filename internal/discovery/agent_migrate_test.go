package discovery_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"topofabric/internal/discovery"
	"topofabric/internal/model"
)

const migTempPrefix = ".topofabric-migrate-"

func migFixtureRoot(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "testdata", "healthy"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// migLegacySampleV1 encodes the real synthetic fixture inventory through the
// retained old writer, so migration tests exercise the real v1 format.
func migLegacySampleV1(t *testing.T, gen uint64) ([]byte, model.Inventory, *discovery.NodeCatalog) {
	t.Helper()
	root := migFixtureRoot(t)
	inv, err := (discovery.Scanner{Root: root, Clock: func() time.Time { return time.Unix(1_700_000_000, 0) }}).Scan(gen)
	if err != nil {
		t.Fatalf("scan fixture: %v", err)
	}
	var buf bytes.Buffer
	if err := discovery.EncodeLegacyV1(&buf, inv); err != nil {
		t.Fatalf("encode legacy v1: %v", err)
	}
	catalog, err := discovery.LoadNodeCatalog(root)
	if err != nil {
		t.Fatalf("load node catalog: %v", err)
	}
	return buf.Bytes(), inv, catalog
}

func migMustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func migListTemps(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), migTempPrefix) {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestMigrateLoadNodeCatalogFromCallerDirectory(t *testing.T) {
	catalog, err := discovery.LoadNodeCatalog(migFixtureRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	if catalog.Len() != 4 {
		t.Fatalf("catalog paths = %d, want 4 (%v)", catalog.Len(), catalog.Paths())
	}
	want := map[string]model.DeviceNode{
		"/dev/topofabric/vf-a0": {Path: "/dev/topofabric/vf-a0", ContainerPath: "/dev/topofabric/vf-a0", Type: "c", Major: 240, Minor: 1, Permissions: "rw"},
		"/dev/topofabric/vf-a1": {Path: "/dev/topofabric/vf-a1", ContainerPath: "/dev/topofabric/vf-a1", Type: "c", Major: 240, Minor: 2, Permissions: "rw"},
		"/dev/topofabric/vf-b0": {Path: "/dev/topofabric/vf-b0", ContainerPath: "/dev/topofabric/vf-b0", Type: "c", Major: 240, Minor: 3, Permissions: "rw"},
		"/dev/topofabric/vf-b1": {Path: "/dev/topofabric/vf-b1", ContainerPath: "/dev/topofabric/vf-b1", Type: "c", Major: 240, Minor: 4, Permissions: "rw"},
	}
	for path, wantNode := range want {
		got, err := catalog.Resolve(path)
		if err != nil {
			t.Fatalf("resolve %s: %v", path, err)
		}
		if !reflect.DeepEqual(got, wantNode) {
			t.Fatalf("catalog node %s = %#v, want %#v", path, got, wantNode)
		}
	}
}

func TestMigrateTransformEnrichesNodesAndPreservesNames(t *testing.T) {
	v1Bytes, scanned, catalog := migLegacySampleV1(t, 1)

	inv, err := discovery.DecodeLegacyV1Catalog(bytes.NewReader(v1Bytes), catalog, 7)
	if err != nil {
		t.Fatalf("migrate decode: %v", err)
	}
	if inv.Generation != 7 {
		t.Fatalf("observation generation = %d, want 7", inv.Generation)
	}
	wantNames := []string{"vf-a0", "vf-a1", "vf-b0", "vf-b1"}
	if got := model.SortedFunctionIDs(inv.Functions); !reflect.DeepEqual(got, wantNames) {
		t.Fatalf("function names = %v, want %v", got, wantNames)
	}
	for _, name := range wantNames {
		f := inv.Functions[name]
		if f.ID != name {
			t.Fatalf("map key/name mismatch for %s: %q", name, f.ID)
		}
		if f.Generation != 7 {
			t.Fatalf("function %s generation = %d, want 7", name, f.Generation)
		}
		if len(f.Nodes) != 1 {
			t.Fatalf("function %s nodes = %d", name, len(f.Nodes))
		}
		wantNodes := scanned.Functions[name].Nodes
		if !reflect.DeepEqual(f.Nodes, wantNodes) {
			t.Fatalf("function %s nodes migrated = %#v, catalog/scanner = %#v", name, f.Nodes, wantNodes)
		}
	}
	if inv.Functions["vf-b1"].NUMANode != 1 {
		t.Fatal("numa node not preserved")
	}
	if err := inv.Validate(); err != nil {
		t.Fatalf("migrated inventory invalid: %v", err)
	}

	// The new format round-trips through EncodeSnapshot/DecodeSnapshot and
	// reads back under the original function names with the node numbers.
	var v2 bytes.Buffer
	if err := discovery.EncodeSnapshot(&v2, inv); err != nil {
		t.Fatal(err)
	}
	got, err := discovery.DecodeSnapshot(&v2)
	if err != nil {
		t.Fatalf("decode v2: %v", err)
	}
	if got.Generation != 7 {
		t.Fatalf("v2 generation = %d, want 7", got.Generation)
	}
	a0 := got.Functions["vf-a0"]
	if a0.Nodes[0].Major != 240 || a0.Nodes[0].Minor != 1 {
		t.Fatalf("vf-a0 node numbers not carried into new format: %#v", a0.Nodes[0])
	}
	b1 := got.Functions["vf-b1"]
	if b1.Nodes[0].Major != 240 || b1.Nodes[0].Minor != 4 {
		t.Fatalf("vf-b1 node numbers not carried into new format: %#v", b1.Nodes[0])
	}
}

func TestMigrateFilePublishesAtomicallyAndIsIdempotent(t *testing.T) {
	v1Bytes, _, catalog := migLegacySampleV1(t, 1)
	dir := t.TempDir()
	source := filepath.Join(dir, "v1", "inventory.json")
	if err := os.MkdirAll(filepath.Dir(source), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, v1Bytes, 0o640); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "v2", "inventory.v2.json")

	report, err := discovery.Migrate(discovery.MigrateConfig{Source: source, Target: target, Catalog: catalog})
	if err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if report.Operation != discovery.MigrateOperationCreated {
		t.Fatalf("operation = %q, want %q", report.Operation, discovery.MigrateOperationCreated)
	}
	if report.SourceVersion != 1 || report.TargetVersion != 2 {
		t.Fatalf("versions = %d -> %d", report.SourceVersion, report.TargetVersion)
	}
	if !reflect.DeepEqual(report.FunctionNames, []string{"vf-a0", "vf-a1", "vf-b0", "vf-b1"}) {
		t.Fatalf("report names = %v", report.FunctionNames)
	}
	if report.NodeCount != 4 || report.SHA256 == "" || report.Bytes == 0 {
		t.Fatalf("bad report %#v", report)
	}

	// Old state is untouched: the v1 bytes are exactly what the writer emitted.
	sourceAfter, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sourceAfter, v1Bytes) {
		t.Fatal("v1 source was modified by separate-target migration")
	}
	// The complete new state is readable by original names.
	readback, err := discovery.ReadMigrated(target)
	if err != nil {
		t.Fatalf("ReadMigrated: %v", err)
	}
	if _, ok := readback.Functions["vf-a0"]; !ok {
		t.Fatal("readback missing original name vf-a0")
	}
	// No temp files left behind.
	if temps := migListTemps(t, filepath.Dir(target)); len(temps) != 0 {
		t.Fatalf("temp files remain: %v", temps)
	}
	targetBytes, _ := os.ReadFile(target)

	// Reopen/re-run: complete new state recognized, nothing rewritten.
	again, err := discovery.Migrate(discovery.MigrateConfig{Source: source, Target: target, Catalog: catalog})
	if err != nil {
		t.Fatalf("re-run Migrate: %v", err)
	}
	if again.Operation != discovery.MigrateOperationAlreadyCurrent {
		t.Fatalf("re-run operation = %q, want %q", again.Operation, discovery.MigrateOperationAlreadyCurrent)
	}
	targetAfter, _ := os.ReadFile(target)
	if !bytes.Equal(targetAfter, targetBytes) {
		t.Fatal("idempotent re-run rewrote the target")
	}
}

func TestMigrateInPlaceAtomicReplaceAndReopen(t *testing.T) {
	v1Bytes, _, catalog := migLegacySampleV1(t, 1)
	dir := t.TempDir()
	path := filepath.Join(dir, "inventory.json")
	if err := os.WriteFile(path, v1Bytes, 0o640); err != nil {
		t.Fatal(err)
	}

	report, err := discovery.Migrate(discovery.MigrateConfig{Source: path, Target: path, Catalog: catalog})
	if err != nil {
		t.Fatalf("in-place Migrate: %v", err)
	}
	if report.Operation != discovery.MigrateOperationReplaced {
		t.Fatalf("operation = %q, want %q", report.Operation, discovery.MigrateOperationReplaced)
	}
	inv, err := discovery.ReadMigrated(path)
	if err != nil {
		t.Fatalf("reopened path is not complete v2: %v", err)
	}
	if len(inv.Functions) != 4 || inv.Generation != 1 {
		t.Fatalf("in-place readback bad: gen=%d n=%d", inv.Generation, len(inv.Functions))
	}
	if _, err := discovery.DecodeSnapshot(bytes.NewReader(migMustRead(t, path))); err != nil {
		t.Fatalf("in-place file should be a valid v2 snapshot: %v", err)
	}

	again, err := discovery.Migrate(discovery.MigrateConfig{Source: path, Target: path, Catalog: catalog})
	if err != nil {
		t.Fatalf("reopen in-place Migrate: %v", err)
	}
	if again.Operation != discovery.MigrateOperationAlreadyCurrent {
		t.Fatalf("reopen operation = %q, want already-migrated", again.Operation)
	}
}

func TestMigrateAmbiguousCatalogStops(t *testing.T) {
	v1Bytes, _, baseCatalog := migLegacySampleV1(t, 1)
	dir := t.TempDir()
	source := filepath.Join(dir, "v1.json")
	if err := os.WriteFile(source, v1Bytes, 0o640); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "v2.json")

	// The caller catalog contradicts itself for the vf-a0 node number.
	conflicting := baseCatalog
	conflicting.Add(model.DeviceNode{
		Path: "/dev/topofabric/vf-a0", ContainerPath: "/dev/topofabric/vf-a0",
		Type: "c", Major: 240, Minor: 77, Permissions: "rw",
	})
	_, err := discovery.Migrate(discovery.MigrateConfig{Source: source, Target: target, Catalog: conflicting})
	if err == nil {
		t.Fatal("ambiguous catalog migration succeeded")
	}
	if !errors.Is(err, discovery.ErrAmbiguousNode) {
		t.Fatalf("error %v does not wrap ErrAmbiguousNode", err)
	}
	var amb *discovery.AmbiguousNodeError
	if !errors.As(err, &amb) {
		t.Fatalf("error %v is not *AmbiguousNodeError", err)
	}
	if amb.Path != "/dev/topofabric/vf-a0" || len(amb.Candidates) != 2 {
		t.Fatalf("ambiguity detail wrong: %#v", amb)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target must not be published on ambiguity, stat err=%v", err)
	}
	if sourceAfter := migMustRead(t, source); !bytes.Equal(sourceAfter, v1Bytes) {
		t.Fatal("source changed after ambiguous migration")
	}

	// Identical duplicate catalog entries are not ambiguity.
	idem := discovery.NewNodeCatalog()
	n := model.DeviceNode{Path: "/dev/x", Type: "c", Major: 1, Minor: 1, Permissions: "rw"}
	idem.Add(n)
	idem.Add(n)
	got, err := idem.Resolve("/dev/x")
	if err != nil || !reflect.DeepEqual(got, n) {
		t.Fatalf("identical duplicates must resolve uniquely: %#v %v", got, err)
	}
}

func TestMigrateLoadCatalogDetectsCrossDirectoryAmbiguity(t *testing.T) {
	root := t.TempDir()
	// Two caller node directories both claim /dev/shared with different numbers.
	mkEntry := func(dir, minor string) {
		d := filepath.Join(root, "sys", "bus", "pci", "devices", dir)
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
		payload := `[{"Path":"/dev/shared","ContainerPath":"/dev/shared","Type":"c","Major":240,"Minor":` + minor + `,"Permissions":"rw"}]`
		if err := os.WriteFile(filepath.Join(d, "nodes.json"), []byte(payload), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "dev"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "dev", "shared"), []byte("node"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	mkEntry("0000_00_00.1", "1")
	mkEntry("0000_00_00.2", "2")
	_, err := discovery.LoadNodeCatalog(root)
	if !errors.Is(err, discovery.ErrAmbiguousNode) {
		t.Fatalf("LoadNodeCatalog ambiguity error = %v, want ErrAmbiguousNode", err)
	}
}

func TestMigrateMissingCatalogEntryStops(t *testing.T) {
	v1Bytes, _, _ := migLegacySampleV1(t, 1)
	dir := t.TempDir()
	source := filepath.Join(dir, "v1.json")
	if err := os.WriteFile(source, v1Bytes, 0o640); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "v2.json")

	_, err := discovery.Migrate(discovery.MigrateConfig{
		Source: source, Target: target,
		Catalog: discovery.NewNodeCatalogFromMap(map[string]model.DeviceNode{}),
	})
	if !errors.Is(err, discovery.ErrNodeNotFound) {
		t.Fatalf("missing catalog error = %v, want ErrNodeNotFound", err)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target must not exist after missing catalog entry: %v", err)
	}
}

func TestMigrateInterruptedCommitRecoversOnReopen(t *testing.T) {
	v1Bytes, _, catalog := migLegacySampleV1(t, 1)
	dir := t.TempDir()
	source := filepath.Join(dir, "inventory.json")
	if err := os.WriteFile(source, v1Bytes, 0o640); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "inventory.v2.json")

	// Inject a failure at the commit hook (temp fully written + fsynced,
	// rename not yet performed). The old v1 state must remain complete and
	// the final target must be absent.
	hookCalls := 0
	hook := func(_, _ string) error {
		hookCalls++
		return errors.New("injected interruption at commit")
	}
	_, err := discovery.Migrate(discovery.MigrateConfig{Source: source, Target: target, Catalog: catalog, BeforeRename: hook})
	if err == nil || !strings.Contains(err.Error(), "migration commit aborted") {
		t.Fatalf("expected aborted-commit error, got %v", err)
	}
	if hookCalls != 1 {
		t.Fatalf("hook calls = %d", hookCalls)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target appeared after aborted commit: %v", err)
	}
	if !bytes.Equal(migMustRead(t, source), v1Bytes) {
		t.Fatal("complete old v1 state not preserved after interruption")
	}

	// Simulate a real process crash that left an orphan temp file.
	orphan := filepath.Join(dir, migTempPrefix+"deadbeef.tmp")
	if err := os.WriteFile(orphan, []byte("partial-or-orphan"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Reopen: the migration sweeps the orphan and publishes the complete new
	// state.
	report, err := discovery.Migrate(discovery.MigrateConfig{Source: source, Target: target, Catalog: catalog})
	if err != nil {
		t.Fatalf("recovery Migrate: %v", err)
	}
	if report.Operation != discovery.MigrateOperationCreated {
		t.Fatalf("recovery operation = %q", report.Operation)
	}
	if report.RemovedTempFiles < 1 {
		t.Fatalf("removed temp files = %d, want >= 1", report.RemovedTempFiles)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("orphan temp not swept")
	}
	if temps := migListTemps(t, dir); len(temps) != 0 {
		t.Fatalf("temp files remain after recovery: %v", temps)
	}
	readback, err := discovery.ReadMigrated(target)
	if err != nil {
		t.Fatalf("recovered target unreadable: %v", err)
	}
	if len(readback.Functions) != 4 {
		t.Fatalf("recovered target functions = %d", len(readback.Functions))
	}

	// Explicit Recover on a clean directory is a no-op.
	removed, err := discovery.SweepMigrationTemps(dir)
	if err != nil || removed != 0 {
		t.Fatalf("SweepMigrationTemps clean dir = (%d, %v)", removed, err)
	}
}

func TestMigrateRefusesUnknownExistingTarget(t *testing.T) {
	v1Bytes, _, catalog := migLegacySampleV1(t, 1)
	dir := t.TempDir()
	source := filepath.Join(dir, "v1.json")
	if err := os.WriteFile(source, v1Bytes, 0o640); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "something.json")
	garbage := []byte("{not a v2 snapshot")
	if err := os.WriteFile(target, garbage, 0o640); err != nil {
		t.Fatal(err)
	}
	_, err := discovery.Migrate(discovery.MigrateConfig{Source: source, Target: target, Catalog: catalog})
	if err == nil {
		t.Fatal("garbage target was overwritten")
	}
	if got := migMustRead(t, target); !bytes.Equal(got, garbage) {
		t.Fatalf("unknown target mutated: %s", got)
	}
}

func TestMigrateRejectsNonV1Source(t *testing.T) {
	_, _, catalog := migLegacySampleV1(t, 1)
	dir := t.TempDir()
	source := filepath.Join(dir, "wrong.json")
	if err := os.WriteFile(source, []byte(`{"version":2,"functions":[]}`), 0o640); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "out.json")
	if _, err := discovery.Migrate(discovery.MigrateConfig{Source: source, Target: target, Catalog: catalog}); err == nil {
		t.Fatal("non-v1 source accepted")
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("target written for invalid source")
	}
}

func TestMigrateRequiresCatalogAndPaths(t *testing.T) {
	if _, err := discovery.Migrate(discovery.MigrateConfig{Source: "a", Target: "b"}); err == nil {
		t.Fatal("nil catalog accepted")
	}
	cat := discovery.NewNodeCatalog()
	if _, err := discovery.Migrate(discovery.MigrateConfig{Source: "", Target: "b", Catalog: cat}); err == nil {
		t.Fatal("empty source accepted")
	}
	if _, err := discovery.Migrate(discovery.MigrateConfig{Source: "a", Target: "", Catalog: cat}); err == nil {
		t.Fatal("empty target accepted")
	}
}
