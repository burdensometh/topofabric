package discovery

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"topofabric/internal/model"
)

// Migration of legacy v1 device snapshots into the generation-bearing v2
// snapshot format (see Snapshot / EncodeSnapshot / DecodeSnapshot).
//
// The v1 record only stores device-node paths. The missing node numbers
// (major/minor) and the remaining node metadata may be supplied ONLY by the
// caller's node catalog. Whenever a path cannot be resolved to exactly one
// consistent catalog entry the migration stops with an ambiguity/missing
// error instead of guessing.
//
// The file-level migration is atomic: the complete v2 document is written to
// a temp file in the target directory, fsynced and renamed into place. A
// crash at any earlier point leaves the untouched v1 source (or the previous
// complete target) behind; reopening the migration either finds the complete
// old state or the complete new state. Re-running Migrate is idempotent and
// sweeps temp files left by an interrupted attempt.

var (
	// ErrNodeNotFound marks a legacy node path absent from the caller catalog.
	ErrNodeNotFound = errors.New("node catalog has no entry for node path")
	// ErrAmbiguousNode marks a path that resolves to conflicting catalog data.
	ErrAmbiguousNode = errors.New("node catalog has conflicting entries for node path")
)

// AmbiguousNodeError lists every conflicting catalog candidate for one path.
// It wraps ErrAmbiguousNode so callers can errors.Is/errors.As it.
type AmbiguousNodeError struct {
	Path       string
	Candidates []model.DeviceNode
}

func (e *AmbiguousNodeError) Error() string {
	parts := make([]string, 0, len(e.Candidates))
	for _, c := range e.Candidates {
		parts = append(parts, fmt.Sprintf("%s %s major=%d minor=%d perm=%q container=%q",
			c.Type, c.Path, c.Major, c.Minor, c.Permissions, c.ContainerPath))
	}
	return fmt.Sprintf("%s: %s candidates=[%s]", ErrAmbiguousNode, e.Path, strings.Join(parts, "; "))
}

// Unwrap exposes ErrAmbiguousNode.
func (e *AmbiguousNodeError) Unwrap() error { return ErrAmbiguousNode }

// NodeCatalog is the caller-supplied directory of complete node metadata,
// keyed by absolute host node path. Multiple records for the same path are
// accepted while they are identical (idempotent re-adds) and rejected at
// resolution/validation time when they conflict.
type NodeCatalog struct {
	mu      sync.RWMutex
	entries map[string][]model.DeviceNode
}

// NewNodeCatalog returns an empty catalog.
func NewNodeCatalog() *NodeCatalog {
	return &NodeCatalog{entries: map[string][]model.DeviceNode{}}
}

// NewNodeCatalogFromMap adapts the flat catalog shape accepted by the
// baseline DecodeLegacyV1. A flat map has exactly one candidate per path, so
// it can never be ambiguous.
func NewNodeCatalogFromMap(in map[string]model.DeviceNode) *NodeCatalog {
	c := NewNodeCatalog()
	for path, n := range in {
		c.entries[path] = []model.DeviceNode{n}
	}
	return c
}

// Add records one catalog node. Identical repeats are kept as separate
// candidates but resolve to the same value; conflicting repeats are reported
// by Resolve/Validate rather than silently picked.
func (c *NodeCatalog) Add(n model.DeviceNode) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[n.Path] = append(c.entries[n.Path], n)
}

// Resolve returns the unique consistent metadata for path. It fails with
// ErrNodeNotFound when the path is unknown and with *AmbiguousNodeError
// (wrapping ErrAmbiguousNode) when the catalog contradicts itself.
func (c *NodeCatalog) Resolve(path string) (model.DeviceNode, error) {
	c.mu.RLock()
	candidates := append([]model.DeviceNode(nil), c.entries[path]...)
	c.mu.RUnlock()
	if len(candidates) == 0 {
		return model.DeviceNode{}, fmt.Errorf("%w: %s", ErrNodeNotFound, path)
	}
	chosen := candidates[0]
	for _, n := range candidates[1:] {
		if sameNodeMetadata(chosen, n) {
			continue
		}
		return model.DeviceNode{}, &AmbiguousNodeError{Path: path, Candidates: candidates}
	}
	return chosen, nil
}

// Validate checks every catalog path for conflicting candidates.
func (c *NodeCatalog) Validate() error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	paths := make([]string, 0, len(c.entries))
	for p := range c.entries {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		candidates := c.entries[p]
		chosen := candidates[0]
		for _, n := range candidates[1:] {
			if !sameNodeMetadata(chosen, n) {
				return &AmbiguousNodeError{Path: p, Candidates: append([]model.DeviceNode(nil), candidates...)}
			}
		}
	}
	return nil
}

// Paths returns all catalog paths in sorted order.
func (c *NodeCatalog) Paths() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]string, 0, len(c.entries))
	for p := range c.entries {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Len returns the number of distinct catalog paths.
func (c *NodeCatalog) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.entries)
}

// Map collapses the catalog to the flat map used by DecodeLegacyV1. It
// refuses to collapse an ambiguous catalog.
func (c *NodeCatalog) Map() (map[string]model.DeviceNode, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(map[string]model.DeviceNode, len(c.entries))
	for p, candidates := range c.entries {
		out[p] = candidates[0]
	}
	return out, nil
}

func sameNodeMetadata(a, b model.DeviceNode) bool {
	return a.Type == b.Type &&
		a.Major == b.Major &&
		a.Minor == b.Minor &&
		a.Permissions == b.Permissions &&
		a.ContainerPath == b.ContainerPath
}

// LoadNodeCatalog builds a catalog from a caller-supplied node directory
// rooted at root. It understands the same synthetic layout as Scanner:
//
//	<root>/sys/bus/pci/devices/<device-dir>/nodes.json
//
// and applies the same strict parsing and backing-node checks. Every device
// number in the resulting catalog is therefore read from the caller's node
// metadata; this function never derives or guesses major/minor values.
func LoadNodeCatalog(root string) (*NodeCatalog, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("node catalog root required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	devicesRoot := filepath.Join(abs, "sys", "bus", "pci", "devices")
	entries, err := os.ReadDir(devicesRoot)
	if err != nil {
		return nil, fmt.Errorf("read caller node directory %s: %w", devicesRoot, err)
	}
	catalog := NewNodeCatalog()
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(devicesRoot, entry.Name())
		nodes, err := readNodes(filepath.Join(dir, "nodes.json"), abs)
		if err != nil {
			return nil, fmt.Errorf("node catalog entry %s: %w", entry.Name(), err)
		}
		for _, n := range nodes {
			catalog.Add(n)
		}
	}
	if catalog.Len() == 0 {
		return nil, errors.New("caller node catalog contains no nodes")
	}
	if err := catalog.Validate(); err != nil {
		return nil, err
	}
	return catalog, nil
}

// DecodeLegacyV1Catalog decodes a v1 snapshot and enriches every path-only
// node list with complete metadata from catalog. generation is the
// observation generation stamped onto the migrated inventory (zero defaults
// to 1, matching the implicit generation of the pre-generation format).
// Missing or ambiguous catalog data aborts with an error; no value is
// inferred.
func DecodeLegacyV1Catalog(r io.Reader, catalog *NodeCatalog, generation uint64) (model.Inventory, error) {
	if catalog == nil {
		return model.Inventory{}, errors.New("node catalog required to migrate v1 snapshot")
	}
	snap, err := decodeLegacySnapshot(r)
	if err != nil {
		return model.Inventory{}, err
	}
	if generation == 0 {
		generation = 1
	}
	return buildLegacyInventory(snap, catalog, generation, time.Time{})
}

func decodeLegacySnapshot(r io.Reader) (LegacySnapshotV1, error) {
	var snap LegacySnapshotV1
	dec := json.NewDecoder(io.LimitReader(r, 16<<20))
	if err := dec.Decode(&snap); err != nil {
		return LegacySnapshotV1{}, fmt.Errorf("decode v1 snapshot: %w", err)
	}
	if snap.Version != 1 {
		return LegacySnapshotV1{}, fmt.Errorf("not a v1 snapshot (version %d)", snap.Version)
	}
	return snap, nil
}

func buildLegacyInventory(snap LegacySnapshotV1, catalog *NodeCatalog, generation uint64, observedAt time.Time) (model.Inventory, error) {
	if generation == 0 {
		generation = 1
	}
	if observedAt.IsZero() {
		observedAt = time.Unix(snap.CreatedUnix, 0).UTC()
	} else {
		observedAt = observedAt.UTC()
	}
	inv := model.Inventory{
		Generation: observedGeneration(generation),
		ObservedAt: observedAt,
		Functions:  map[string]model.Function{},
		Aliases:    map[string]string{},
	}
	for _, d := range snap.Devices {
		if strings.TrimSpace(d.Name) == "" {
			return model.Inventory{}, errors.New("legacy device has empty name")
		}
		nodes := make([]model.DeviceNode, 0, len(d.DevNodes))
		for _, path := range d.DevNodes {
			n, err := catalog.Resolve(path)
			if err != nil {
				return model.Inventory{}, fmt.Errorf("legacy device %s (%s): %w", d.Name, d.BDF, err)
			}
			nodes = append(nodes, n)
		}
		health := model.Unhealthy
		if d.OK {
			health = model.Healthy
		}
		// The v1 record carries no function metadata beyond identity,
		// topology numbers and node paths. Fields it does not record stay
		// zero/empty rather than being fabricated.
		inv.Functions[d.Name] = model.Function{
			ID:         d.Name,
			PCIAddress: d.BDF,
			PF:         d.PF,
			VFIndex:    -1,
			IOMMUGroup: d.Group,
			NUMANode:   d.NUMA,
			Nodes:      nodes,
			Aliases:    map[string]string{},
			Health:     health,
			Generation: generation,
		}
	}
	if len(inv.Functions) == 0 {
		return model.Inventory{}, errors.New("v1 snapshot contains no devices")
	}
	if err := inv.Validate(); err != nil {
		return model.Inventory{}, err
	}
	return inv, nil
}

func observedGeneration(g uint64) uint64 {
	if g == 0 {
		return 1
	}
	return g
}

// ReadMigrated reads a v2 snapshot and returns the inventory keyed by the
// original function IDs. This is the name-preserving readback path used after
// migration.
func ReadMigrated(path string) (model.Inventory, error) {
	f, err := os.Open(path)
	if err != nil {
		return model.Inventory{}, err
	}
	defer f.Close()
	return DecodeSnapshot(f)
}

// MigrateConfig configures a file-level v1 -> v2 migration.
type MigrateConfig struct {
	// Source is the existing v1 snapshot path. It is never modified except
	// when Target equals Source (in-place replacement via atomic rename).
	Source string
	// Target is the complete v2 snapshot path to publish. A missing parent
	// directory is created.
	Target string
	// Catalog supplies the complete node metadata missing from v1 records.
	Catalog *NodeCatalog
	// Generation is the observation generation stamped into the v2 snapshot.
	// Zero defaults to 1.
	Generation uint64
	// ObservedAt overrides the v1 created_unix timestamp when non-zero.
	ObservedAt time.Time
	// BeforeRename is the crash-injection/commit hook invoked after the new
	// document is fully written and fsynced to a temp file and immediately
	// before the atomic rename. Returning an error aborts the commit and
	// leaves the final target untouched.
	BeforeRename func(tempPath, finalPath string) error
}

// MigrateReport is the machine-readable migration receipt.
type MigrateReport struct {
	Operation        string    `json:"operation"`
	Source           string    `json:"source"`
	Target           string    `json:"target"`
	SourceVersion    int       `json:"source_version"`
	TargetVersion    int       `json:"target_version"`
	Generation       uint64    `json:"observation_generation"`
	ObservedAt       time.Time `json:"observed_at"`
	FunctionNames    []string  `json:"function_names"`
	NodeCount        int       `json:"node_count"`
	SHA256           string    `json:"sha256,omitempty"`
	Bytes            int64     `json:"bytes,omitempty"`
	RemovedTempFiles int       `json:"removed_temp_files,omitempty"`
}

const (
	// MigrateOperationCreated means a new v2 file was published.
	MigrateOperationCreated = "migrated"
	// MigrateOperationReplaced means the source path itself was atomically
	// replaced by the v2 document (in-place migration).
	MigrateOperationReplaced = "replaced-in-place"
	// MigrateOperationAlreadyCurrent means the target already held a complete,
	// name-compatible v2 snapshot; nothing was written.
	MigrateOperationAlreadyCurrent = "already-migrated"

	migrateTempPrefix = ".topofabric-migrate-"
	migrateTempSuffix = ".tmp"
)

// Migrate performs the atomic, reopen-safe v1 -> v2 migration described by
// cfg. It returns a receipt carrying the original function names so the
// caller can immediately verify name-preserving readback.
func Migrate(cfg MigrateConfig) (MigrateReport, error) {
	if strings.TrimSpace(cfg.Source) == "" {
		return MigrateReport{}, errors.New("source v1 snapshot path required")
	}
	if strings.TrimSpace(cfg.Target) == "" {
		return MigrateReport{}, errors.New("target snapshot path required")
	}
	if cfg.Catalog == nil {
		return MigrateReport{}, errors.New("caller node catalog required")
	}
	generation := cfg.Generation
	if generation == 0 {
		generation = 1
	}

	sourceBytes, err := os.ReadFile(cfg.Source)
	if err != nil {
		return MigrateReport{}, fmt.Errorf("read v1 source %s: %w", cfg.Source, err)
	}

	// Reopen of an in-place migration: the source path itself now holds the
	// complete v2 state. Report the migration as already complete instead of
	// trying to decode the new format as v1.
	if existingInv, decErr := DecodeSnapshot(bytes.NewReader(sourceBytes)); decErr == nil {
		if samePath(cfg.Source, cfg.Target) {
			return alreadyCurrentReport(cfg, existingInv, sourceBytes), nil
		}
		return MigrateReport{}, fmt.Errorf("source %s is already a v2 snapshot; Migrate expects a v1 source (use ReadMigrated to read it)", cfg.Source)
	}

	snap, err := decodeLegacySnapshot(bytes.NewReader(sourceBytes))
	if err != nil {
		return MigrateReport{}, err
	}
	inv, err := buildLegacyInventory(snap, cfg.Catalog, generation, cfg.ObservedAt)
	if err != nil {
		return MigrateReport{}, err
	}
	var encoded bytes.Buffer
	if err := EncodeSnapshot(&encoded, inv); err != nil {
		return MigrateReport{}, fmt.Errorf("encode v2 snapshot: %w", err)
	}
	v2Bytes := encoded.Bytes()

	names := model.SortedFunctionIDs(inv.Functions)
	nodeCount := 0
	for _, f := range inv.Functions {
		nodeCount += len(f.Nodes)
	}
	report := MigrateReport{
		Source:        cfg.Source,
		Target:        cfg.Target,
		SourceVersion: snap.Version,
		TargetVersion: 2,
		Generation:    inv.Generation,
		ObservedAt:    inv.ObservedAt,
		FunctionNames: names,
		NodeCount:     nodeCount,
	}

	// Reopen path 1: the target already contains a complete v2 snapshot with
	// the same original function names. The migration is complete; do not
	// rewrite it.
	if existing, readErr := os.ReadFile(cfg.Target); readErr == nil {
		existingInv, decErr := DecodeSnapshot(bytes.NewReader(existing))
		if decErr == nil {
			if sameFunctionNames(existingInv, names) {
				report.Operation = MigrateOperationAlreadyCurrent
				report.Generation = existingInv.Generation
				report.ObservedAt = existingInv.ObservedAt
				sum := sha256.Sum256(existing)
				report.SHA256 = hex.EncodeToString(sum[:])
				report.Bytes = int64(len(existing))
				return report, nil
			}
			return report, fmt.Errorf("target %s is a complete v2 snapshot with a different function set; refusing to overwrite", cfg.Target)
		}
		// Target exists but is not a valid v2 document. In in-place mode it is
		// exactly the untouched v1 source we already decoded, so atomic
		// replacement is the intended commit. Any other pre-existing content
		// is an unknown state and must not be clobbered.
		if !samePath(cfg.Source, cfg.Target) {
			return report, fmt.Errorf("target %s exists but is not a valid v2 snapshot; refusing to overwrite", cfg.Target)
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return report, fmt.Errorf("inspect target %s: %w", cfg.Target, readErr)
	}

	targetDir := filepath.Dir(cfg.Target)
	removed, err := SweepMigrationTemps(targetDir)
	if err != nil {
		return report, err
	}
	report.RemovedTempFiles = removed

	sum, size, err := atomicPublish(targetDir, filepath.Base(cfg.Target), v2Bytes, cfg.BeforeRename)
	if err != nil {
		return report, err
	}
	report.SHA256 = sum
	report.Bytes = size
	if samePath(cfg.Source, cfg.Target) {
		report.Operation = MigrateOperationReplaced
	} else {
		report.Operation = MigrateOperationCreated
	}

	// Commit-time readback through the new format: every original function
	// name must resolve. This turns the readback guarantee into a checked
	// post-condition of the commit.
	readback, err := ReadMigrated(cfg.Target)
	if err != nil {
		return report, fmt.Errorf("post-commit readback %s: %w", cfg.Target, err)
	}
	for _, name := range names {
		if _, ok := readback.Functions[name]; !ok {
			return report, fmt.Errorf("post-commit readback missing original function name %q", name)
		}
	}
	return report, nil
}

// SweepMigrationTemps removes temp files left by migrations interrupted before
// their atomic rename. It only touches the migration's own temp prefix.
// Calling it on reopen makes the recovery explicit; Migrate also sweeps
// automatically before publishing.
func SweepMigrationTemps(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("read migration temp directory %s: %w", dir, err)
	}
	removed := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, migrateTempPrefix) || !strings.HasSuffix(name, migrateTempSuffix) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, fmt.Errorf("remove stale migration temp %s: %w", name, err)
		}
		removed++
	}
	if removed > 0 {
		_ = syncDirectory(dir)
	}
	return removed, nil
}

// atomicPublish durably writes data to a temp file in dir and atomically
// renames it to finalName. The BeforeRename hook runs after fsync and before
// the rename (the interruption injection point).
func atomicPublish(dir, finalName string, data []byte, beforeRename func(tempPath, finalPath string) error) (string, int64, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", 0, fmt.Errorf("create target directory %s: %w", dir, err)
	}
	finalPath := filepath.Join(dir, finalName)
	tmp, err := os.CreateTemp(dir, migrateTempPrefix+"*"+migrateTempSuffix)
	if err != nil {
		return "", 0, fmt.Errorf("create migration temp file: %w", err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()

	hasher := sha256.New()
	if _, err := io.MultiWriter(tmp, hasher).Write(data); err != nil {
		_ = tmp.Close()
		return "", 0, fmt.Errorf("write migration temp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", 0, fmt.Errorf("fsync migration temp: %w", err)
	}
	info, err := tmp.Stat()
	if err != nil {
		_ = tmp.Close()
		return "", 0, fmt.Errorf("stat migration temp: %w", err)
	}
	if err := tmp.Chmod(0o640); err != nil {
		_ = tmp.Close()
		return "", 0, fmt.Errorf("chmod migration temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", 0, fmt.Errorf("close migration temp: %w", err)
	}

	if beforeRename != nil {
		if err := beforeRename(tmpName, finalPath); err != nil {
			return "", 0, fmt.Errorf("migration commit aborted before rename: %w", err)
		}
	}
	if err := os.Rename(tmpName, finalPath); err != nil {
		return "", 0, fmt.Errorf("atomic rename migration %s -> %s: %w", tmpName, finalPath, err)
	}
	if err := syncDirectory(dir); err != nil {
		return "", 0, fmt.Errorf("fsync migration directory: %w", err)
	}
	committed = true
	return hex.EncodeToString(hasher.Sum(nil)), info.Size(), nil
}

func syncDirectory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func alreadyCurrentReport(cfg MigrateConfig, inv model.Inventory, raw []byte) MigrateReport {
	names := model.SortedFunctionIDs(inv.Functions)
	nodeCount := 0
	for _, f := range inv.Functions {
		nodeCount += len(f.Nodes)
	}
	sum := sha256.Sum256(raw)
	return MigrateReport{
		Operation:     MigrateOperationAlreadyCurrent,
		Source:        cfg.Source,
		Target:        cfg.Target,
		SourceVersion: 2,
		TargetVersion: 2,
		Generation:    inv.Generation,
		ObservedAt:    inv.ObservedAt,
		FunctionNames: names,
		NodeCount:     nodeCount,
		SHA256:        hex.EncodeToString(sum[:]),
		Bytes:         int64(len(raw)),
	}
}

func sameFunctionNames(inv model.Inventory, names []string) bool {
	if len(inv.Functions) != len(names) {
		return false
	}
	for _, name := range names {
		if _, ok := inv.Functions[name]; !ok {
			return false
		}
	}
	return true
}

func samePath(a, b string) bool {
	ai, errA := os.Stat(a)
	bi, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(ai, bi)
	}
	absA, err := filepath.Abs(a)
	if err != nil {
		return a == b
	}
	absB, err := filepath.Abs(b)
	if err != nil {
		return a == b
	}
	return filepath.Clean(absA) == filepath.Clean(absB)
}
