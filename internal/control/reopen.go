package control

import (
	"fmt"
	"sort"
	"topofabric/internal/manifest"
	"topofabric/internal/state"
)

type ReopenReport struct {
	Sequence            uint64              `json:"sequence"`
	InventoryGeneration uint64              `json:"inventory_generation"`
	Allocations         []ReopenAllocation  `json:"allocations"`
	Replacements        []ReopenReplacement `json:"replacements,omitempty"`
	Errors              []string            `json:"errors,omitempty"`
	Warnings            []string            `json:"warnings,omitempty"`
}
type ReopenAllocation struct {
	ID           string   `json:"id"`
	ManifestPath string   `json:"manifest_path"`
	SHA256       string   `json:"sha256"`
	Valid        bool     `json:"valid"`
	Warnings     []string `json:"warnings,omitempty"`
}
type ReopenReplacement struct {
	ID               string   `json:"id"`
	AllocationID     string   `json:"allocation_id"`
	VictimID         string   `json:"victim_id"`
	KeptIDs          []string `json:"kept_ids"`
	IncomingID       string   `json:"incoming_id"`
	FunctionIDs      []string `json:"function_ids"`
	Status           string   `json:"status"`
	ManifestPath     string   `json:"manifest_path,omitempty"`
	ManifestDigestOK bool     `json:"manifest_digest_ok,omitempty"`
	Resumable        bool     `json:"resumable"`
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

	// Report the replacement saga state so a reopened process can resume a
	// confirmed swap. Digest checks on a staged-but-uncommitted manifest are
	// warnings only: Resume re-publishes or reuses the file as needed.
	replIDs := make([]string, 0, len(view.Replacements))
	for id := range view.Replacements {
		replIDs = append(replIDs, id)
	}
	sort.Strings(replIDs)
	for _, id := range replIDs {
		r := view.Replacements[id]
		item := ReopenReplacement{
			ID:           r.ID,
			AllocationID: r.AllocationID,
			VictimID:     r.VictimID,
			KeptIDs:      append([]string(nil), r.KeptIDs...),
			IncomingID:   r.IncomingID,
			FunctionIDs:  append([]string(nil), r.FunctionIDs...),
			Status:       string(r.Status),
			Resumable:    r.Status != state.ReplacementCommitted,
		}
		if r.NewManifest != nil && r.NewManifest.Path != "" {
			item.ManifestPath = r.NewManifest.Path
			if _, pub, err := manifest.Read(r.NewManifest.Path); err == nil {
				item.ManifestDigestOK = pub.SHA256 == r.NewManifest.SHA256
				if !item.ManifestDigestOK {
					report.Warnings = append(report.Warnings, fmt.Sprintf("replacement %s staged manifest digest differs; resume will republish", r.ID))
				}
			} else if r.Status == state.ReplacementPublished {
				report.Warnings = append(report.Warnings, fmt.Sprintf("replacement %s staged manifest unreadable: %v; resume will republish", r.ID, err))
			}
		}
		report.Replacements = append(report.Replacements, item)
	}
	return store, report, nil
}
