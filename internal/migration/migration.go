// Package migration orchestrates the one-shot, crash-safe migration of
// legacy v1 device snapshots into the generation-bearing v2 snapshot format.
//
// The core transform and atomic file protocol live in internal/discovery;
// this package provides the caller-facing entry point that builds the node
// catalog from the caller-supplied node directory and wires the command-line
// interface.
package migration

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"topofabric/internal/discovery"
	"topofabric/internal/model"
)

// Catalog is the caller-supplied node metadata directory.
type Catalog = discovery.NodeCatalog

// Report is the migration receipt.
type Report = discovery.MigrateReport

// Config configures a migration run.
type Config struct {
	// Source is the legacy v1 snapshot path.
	Source string
	// Target is the complete v2 snapshot path to publish.
	Target string
	// Root is the caller node directory containing
	// sys/bus/pci/devices/*/nodes.json. It is used to build the catalog when
	// Catalog is nil.
	Root string
	// Catalog is an explicit node catalog. When nil, one is loaded from Root.
	Catalog *discovery.NodeCatalog
	// Generation is the observation generation for the new snapshot (0 -> 1).
	Generation uint64
	// BeforeRename is the interruption injection/commit hook.
	BeforeRename func(tempPath, finalPath string) error
}

// LoadCatalog builds the ambiguity-checked node catalog from a caller node
// directory.
func LoadCatalog(root string) (*discovery.NodeCatalog, error) {
	return discovery.LoadNodeCatalog(root)
}

// Migrate runs the v1 -> v2 migration. It is safe to call again after an
// interrupted run: an incomplete temp file is swept and a complete target is
// recognized as already migrated.
func Migrate(ctx context.Context, cfg Config) (Report, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return Report{}, err
		}
	}
	catalog := cfg.Catalog
	if catalog == nil {
		if cfg.Root == "" {
			return Report{}, errors.New("migration requires a caller node directory (Root) or an explicit Catalog")
		}
		loaded, err := discovery.LoadNodeCatalog(cfg.Root)
		if err != nil {
			return Report{}, err
		}
		catalog = loaded
	}
	return discovery.Migrate(discovery.MigrateConfig{
		Source:       cfg.Source,
		Target:       cfg.Target,
		Catalog:      catalog,
		Generation:   cfg.Generation,
		BeforeRename: cfg.BeforeRename,
	})
}

// Recover removes temp files left by an interrupted migration in dir and
// returns the number removed.
func Recover(dir string) (int, error) {
	return discovery.SweepMigrationTemps(dir)
}

// Readback reads a migrated v2 snapshot and returns the inventory keyed by the
// original function names.
func Readback(path string) (model.Inventory, error) {
	return discovery.ReadMigrated(path)
}

// RunCLI executes the `topofabric migrate` / `cmd/migrate` flag interface and
// writes the JSON receipt to stdout. In addition to the canonical flags it
// accepts the common aliases --v1 (--input), --out (--output) and --catalog
// (--root, the caller node directory).
func RunCLI(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	input := fs.String("input", "./testdata/v1/inventory.json", "path to the legacy v1 snapshot")
	v1 := fs.String("v1", "", "alias for --input")
	root := fs.String("root", "./testdata/healthy", "caller node directory (sys/bus/pci/devices/*/nodes.json)")
	catalog := fs.String("catalog", "", "alias for --root: caller node catalog directory")
	output := fs.String("output", "", "path for the v2 snapshot (default: <input-dir>/inventory.v2.json)")
	out := fs.String("out", "", "alias for --output")
	inPlace := fs.Bool("in-place", false, "atomically replace the v1 snapshot file with the v2 snapshot")
	generation := fs.Uint64("generation", 1, "observation generation stamped into the v2 snapshot")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	source := *input
	if strings.TrimSpace(*v1) != "" {
		source = *v1
	}
	nodeRoot := *root
	if strings.TrimSpace(*catalog) != "" {
		nodeRoot = *catalog
	}
	target := *output
	if strings.TrimSpace(*out) != "" {
		target = *out
	}
	if *inPlace {
		target = source
	}
	if target == "" {
		target = filepath.Join(filepath.Dir(source), "inventory.v2.json")
	}
	report, err := Migrate(context.Background(), Config{
		Source:     source,
		Target:     target,
		Root:       nodeRoot,
		Generation: *generation,
	})
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(report); err != nil {
		return fmt.Errorf("encode migration report: %w", err)
	}
	return nil
}
