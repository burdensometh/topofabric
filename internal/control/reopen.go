package control

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"topofabric/internal/manifest"
	"topofabric/internal/state"
)

type ReopenReport struct {
	Sequence            uint64             `json:"sequence"`
	InventoryGeneration uint64             `json:"inventory_generation"`
	Allocations         []ReopenAllocation `json:"allocations"`
	RecoveredOrphans    []string           `json:"recovered_orphans,omitempty"`
	Errors              []string           `json:"errors,omitempty"`
}
type ReopenAllocation struct {
	ID           string   `json:"id"`
	ManifestPath string   `json:"manifest_path"`
	SHA256       string   `json:"sha256"`
	Valid        bool     `json:"valid"`
	Warnings     []string `json:"warnings,omitempty"`
}

func Reopen(dir string) (*state.Store, ReopenReport, error) {
	store, err := state.Open(dir)
	if err != nil {
		return nil, ReopenReport{}, err
	}
	// Clean up atomic-publication temp files left by a process killed while
	// publishing a manifest; they are never referenced by a manifest record.
	sweepTempManifests(filepath.Join(dir, "cdi"))
	view := store.View()
	report := ReopenReport{Sequence: view.Sequence, InventoryGeneration: view.Inventory.Generation, RecoveredOrphans: store.RecoveredOrphans()}
	ids := make([]string, 0, len(view.Allocations))
	for id := range view.Allocations {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		record, ok := view.Manifests[id]
		item := ReopenAllocation{ID: id}
		if !ok {
			item.Valid = false
			report.Errors = append(report.Errors, fmt.Sprintf("allocation %s has no manifest record", id))
			report.Allocations = append(report.Allocations, item)
			continue
		}
		item.ManifestPath = record.Path
		spec, pub, err := manifest.Read(record.Path)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("allocation %s manifest: %v", id, err))
			report.Allocations = append(report.Allocations, item)
			continue
		}
		item.SHA256 = pub.SHA256
		if pub.SHA256 != record.SHA256 {
			report.Errors = append(report.Errors, fmt.Sprintf("allocation %s manifest digest changed", id))
			report.Allocations = append(report.Allocations, item)
			continue
		}
		validation := manifest.ValidateReadback(spec, view.Inventory)
		item.Valid = validation.Valid
		item.Warnings = validation.Warnings
		if !validation.Valid {
			report.Errors = append(report.Errors, validation.Errors...)
		}
		report.Allocations = append(report.Allocations, item)
	}
	return store, report, nil
}

// sweepTempManifests removes leftover publisher temporary documents
// (".topofabric-*.tmp") from a manifest directory after a crash. Errors are
// ignored: stale temp files never participate in allocation or readback.
func sweepTempManifests(dir string) {
	matches, err := filepath.Glob(filepath.Join(dir, ".topofabric-*.tmp"))
	if err != nil {
		return
	}
	for _, m := range matches {
		_ = os.Remove(m)
	}
}
