package control

import (
	"fmt"
	"sort"
	"topofabric/internal/manifest"
	"topofabric/internal/state"
)

type ReopenReport struct {
	Sequence            uint64             `json:"sequence"`
	InventoryGeneration uint64             `json:"inventory_generation"`
	Allocations         []ReopenAllocation `json:"allocations"`
	Errors              []string           `json:"errors,omitempty"`
}
type ReopenAllocation struct {
	ID           string   `json:"id"`
	ManifestPath string   `json:"manifest_path"`
	SHA256       string   `json:"sha256"`
	Valid        bool     `json:"valid"`
	Stale        bool     `json:"stale,omitempty"`
	StaleReason  string   `json:"stale_reason,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
}

func Reopen(dir string) (*state.Store, ReopenReport, error) {
	store, err := state.Open(dir)
	if err != nil {
		return nil, ReopenReport{}, err
	}
	view := store.View()
	report := ReopenReport{Sequence: view.Sequence, InventoryGeneration: view.Inventory.Generation}
	ids := make([]string, 0, len(view.Allocations))
	for id := range view.Allocations {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		record, ok := view.Manifests[id]
		item := ReopenAllocation{ID: id}
		if a := view.Allocations[id]; a.Stale {
			item.Stale = true
			item.StaleReason = a.StaleReason
		}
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
