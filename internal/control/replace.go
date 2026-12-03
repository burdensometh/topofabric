package control

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"topofabric/internal/manifest"
	"topofabric/internal/matcher"
	"topofabric/internal/model"
	"topofabric/internal/state"
	"topofabric/internal/topology"
)

// ReplaceRequest asks for one device of an existing allocation to be swapped
// for a healthy replacement. VictimID is the device to remove; the other
// members of the allocation are kept when they remain healthy and satisfy the
// group constraints carried by Request (the same constraint set used at
// allocation time). IncomingID optionally pins the candidate; when empty the
// deterministic swap matcher selects the best eligible device.
type ReplaceRequest struct {
	AllocationID  string        `json:"allocation_id"`
	VictimID      string        `json:"victim_id"`
	IncomingID    string        `json:"incoming_id,omitempty"`
	ReplacementID string        `json:"replacement_id,omitempty"`
	Request       model.Request `json:"request"`
}

// ReplaceReceipt is the outcome of a replacement attempt. On a failed
// publication the durable replacement record remains in the store and a
// repeated Replace (or Resume) continues it instead of creating a second
// manifest lineage.
type ReplaceReceipt struct {
	Operation       string             `json:"operation"`
	Replacement     *state.Replacement `json:"replacement,omitempty"`
	Allocation      *model.Allocation  `json:"allocation,omitempty"`
	ManifestPath    string             `json:"manifest_path,omitempty"`
	OldManifestPath string             `json:"old_manifest_path,omitempty"`
	Resumed         bool               `json:"resumed"`
	Warnings        []string           `json:"warnings,omitempty"`
}

// RecoveryReport summarizes a sweep of all non-terminal replacements.
type RecoveryReport struct {
	Resumed []ReplaceReceipt  `json:"resumed"`
	Failed  []RecoveryFailure `json:"failed,omitempty"`
}

// RecoveryFailure records one replacement that could not be driven to commit.
type RecoveryFailure struct {
	ReplacementID string `json:"replacement_id"`
	Error         string `json:"error"`
}

// Replace runs the idempotent replacement saga for one allocation. A repeated
// call with the same allocation/victim adopts and continues the already
// confirmed replacement (or returns the committed result), so publish failures
// and retries can never produce two active manifests.
func (s *Service) Replace(req ReplaceRequest) (ReplaceReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.replaceLocked(req)
}

// ReplaceDevice is a convenience wrapper for the common shape where the
// constraint request is supplied directly.
func (s *Service) ReplaceDevice(allocationID, victimID string, req model.Request) (ReplaceReceipt, error) {
	return s.Replace(ReplaceRequest{AllocationID: allocationID, VictimID: victimID, Request: req})
}

// SwapDevice is an alias for ReplaceDevice.
func (s *Service) SwapDevice(allocationID, victimID string, req model.Request) (ReplaceReceipt, error) {
	return s.Replace(ReplaceRequest{AllocationID: allocationID, VictimID: victimID, Request: req})
}

// ResumeReplacement drives one durable replacement record to commit from
// whatever stage it was interrupted at.
func (s *Service) ResumeReplacement(replacementID string) (ReplaceReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	view := s.Store.View()
	r, ok := view.Replacements[replacementID]
	if !ok {
		return ReplaceReceipt{}, fmt.Errorf("replacement %s absent", replacementID)
	}
	return s.driveReplacementLocked(r, true)
}

// ResumeReplacements continues every non-terminal replacement, stopping at the
// first failure. Callers that want per-replacement error isolation use Recover.
func (s *Service) ResumeReplacements() ([]ReplaceReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	view := s.Store.View()
	open := view.OpenReplacements()
	out := make([]ReplaceReceipt, 0, len(open))
	for _, r := range open {
		receipt, err := s.driveReplacementLocked(r, true)
		if err != nil {
			return out, fmt.Errorf("resume replacement %s: %w", r.ID, err)
		}
		out = append(out, receipt)
	}
	return out, nil
}

// Recover resumes all open replacements, collecting per-replacement failures so
// one stuck saga does not block the others.
func (s *Service) Recover() RecoveryReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recoverLocked()
}

func (s *Service) recoverLocked() RecoveryReport {
	view := s.Store.View()
	report := RecoveryReport{Resumed: []ReplaceReceipt{}}
	for _, r := range view.OpenReplacements() {
		receipt, err := s.driveReplacementLocked(r, true)
		if err != nil {
			report.Failed = append(report.Failed, RecoveryFailure{ReplacementID: r.ID, Error: err.Error()})
			continue
		}
		report.Resumed = append(report.Resumed, receipt)
	}
	return report
}

func (s *Service) replaceLocked(req ReplaceRequest) (ReplaceReceipt, error) {
	if strings.TrimSpace(req.AllocationID) == "" {
		return ReplaceReceipt{}, errors.New("allocation_id is required")
	}
	if strings.TrimSpace(req.VictimID) == "" {
		return ReplaceReceipt{}, errors.New("victim_id is required")
	}
	view := s.Store.View()
	alloc, ok := view.Allocations[req.AllocationID]
	if !ok {
		return ReplaceReceipt{}, fmt.Errorf("allocation %s absent", req.AllocationID)
	}
	if view.Inventory.Generation == 0 {
		return ReplaceReceipt{}, errors.New("no inventory observed")
	}

	// Adopt an already-durable lineage for this allocation/victim (or the
	// explicitly named replacement). This is the retry/resume path: the same
	// replacement id and staging manifest are reused.
	var existing *state.Replacement
	if strings.TrimSpace(req.ReplacementID) != "" {
		if r, ok := view.Replacements[req.ReplacementID]; ok {
			existing = &r
		}
	}
	if existing == nil {
		for _, r := range view.Replacements {
			if r.AllocationID == req.AllocationID && r.VictimID == req.VictimID {
				r := r
				existing = &r
				break
			}
		}
	}
	if existing != nil {
		if existing.Status == state.ReplacementCommitted {
			return s.committedReceipt(*existing), nil
		}
		return s.driveReplacementLocked(*existing, true)
	}

	for _, r := range view.Replacements {
		if r.AllocationID == req.AllocationID && r.Status != state.ReplacementCommitted {
			return ReplaceReceipt{}, fmt.Errorf("allocation %s already has open replacement %s", req.AllocationID, r.ID)
		}
	}
	if !containsID(alloc.FunctionIDs, req.VictimID) {
		return ReplaceReceipt{}, fmt.Errorf("function %s is not part of allocation %s", req.VictimID, alloc.ID)
	}

	constraints := req.Request
	if constraints.Count <= 0 {
		if alloc.Constraints != nil && alloc.Constraints.Count > 0 {
			constraints = *alloc.Constraints
		} else {
			constraints = model.Request{ID: alloc.RequestID, Count: len(alloc.FunctionIDs)}
		}
	}
	if strings.TrimSpace(constraints.ID) == "" {
		constraints.ID = alloc.RequestID
	}
	if err := constraints.Validate(); err != nil {
		return ReplaceReceipt{}, err
	}
	if constraints.Count != len(alloc.FunctionIDs) {
		return ReplaceReceipt{}, fmt.Errorf("one-for-one replacement keeps group size %d but request count is %d", len(alloc.FunctionIDs), constraints.Count)
	}

	inv := view.Inventory
	kept := make([]string, 0, len(alloc.FunctionIDs)-1)
	for _, id := range alloc.FunctionIDs {
		if id != req.VictimID {
			kept = append(kept, id)
		}
	}
	// Deterministic order for the persisted kept set.
	sort.Strings(kept)
	for _, id := range kept {
		f, ok := inv.Functions[id]
		if !ok {
			return ReplaceReceipt{}, fmt.Errorf("kept device %s absent from current inventory", id)
		}
		if f.Health != model.Healthy {
			return ReplaceReceipt{}, fmt.Errorf("kept device %s is %s and cannot be retained", id, f.Health)
		}
	}

	graph, err := topology.Build(inv)
	if err != nil {
		return ReplaceReceipt{}, err
	}
	m := matcher.Matcher{Graph: graph, Reserved: view.Reserved}
	current := append([]string(nil), alloc.FunctionIDs...)
	var swap matcher.SwapResult
	if strings.TrimSpace(req.IncomingID) != "" {
		swap, err = m.CheckSwap(constraints, kept, current, req.IncomingID)
	} else {
		swap, err = m.MatchSwap(constraints, kept, current)
	}
	if err != nil {
		return ReplaceReceipt{}, err
	}

	replID := fmt.Sprintf("repl-%s-%s", alloc.ID, req.VictimID)
	now := s.now()
	r := state.Replacement{
		ID:                    replID,
		AllocationID:          alloc.ID,
		RequestID:             alloc.RequestID,
		VictimID:              req.VictimID,
		KeptIDs:               kept,
		IncomingID:            swap.Incoming,
		FunctionIDs:           append([]string(nil), swap.FunctionIDs...),
		Constraints:           constraints,
		ObservationGeneration: inv.Generation,
		ManifestGeneration:    nextManifestGeneration(alloc),
		Status:                state.ReplacementPrepared,
		Attempts:              1,
		CreatedAt:             now,
		UpdatedAt:             now,
	}
	if old, ok := view.Manifests[alloc.ID]; ok {
		r.OldManifest = state.ReplacementManifest{
			Generation:  old.Generation,
			Path:        old.Path,
			SHA256:      old.SHA256,
			PublishedAt: old.PublishedAt,
		}
	}
	if err := s.Store.BeginReplacement(r); err != nil {
		return ReplaceReceipt{}, err
	}
	return s.driveReplacementLocked(r, false)
}

// driveReplacementLocked advances a durable replacement through publish and
// commit. It is safe to call repeatedly after crashes or failed publishes: the
// same replacement identity and staging path are reused, and the commit event
// is the single switch point. The resumed flag marks calls that adopt an
// already-durable saga from a retry or reopened process.
func (s *Service) driveReplacementLocked(r state.Replacement, resumed bool) (ReplaceReceipt, error) {
	view := s.Store.View()
	cur, ok := view.Replacements[r.ID]
	if !ok {
		return ReplaceReceipt{}, fmt.Errorf("replacement %s absent from store", r.ID)
	}
	r = cur
	if r.Status == state.ReplacementCommitted {
		return s.committedReceipt(r), nil
	}
	alloc, ok := view.Allocations[r.AllocationID]
	if !ok {
		return ReplaceReceipt{Replacement: &r}, fmt.Errorf("allocation %s absent", r.AllocationID)
	}
	inv := view.Inventory
	if inv.Generation == 0 {
		return ReplaceReceipt{Replacement: &r}, errors.New("no inventory observed")
	}

	// Re-validate the confirmed plan against the latest state. On resume the
	// inventory may have advanced; the chosen identities are kept but the
	// rendered manifest pins the current observation generation.
	graph, err := topology.Build(inv)
	if err != nil {
		return ReplaceReceipt{Replacement: &r}, err
	}
	m := matcher.Matcher{Graph: graph, Reserved: view.Reserved}
	current := append([]string(nil), alloc.FunctionIDs...)
	swap, err := m.CheckSwap(r.Constraints, r.KeptIDs, current, r.IncomingID)
	if err != nil {
		r.LastError = err.Error()
		return ReplaceReceipt{Replacement: &r}, err
	}
	r.FunctionIDs = append([]string(nil), swap.FunctionIDs...)
	r.ObservationGeneration = inv.Generation
	r.UpdatedAt = s.now()

	specAlloc := alloc
	specAlloc.FunctionIDs = append([]string(nil), r.FunctionIDs...)
	specAlloc.ObservationGeneration = r.ObservationGeneration
	specAlloc.ManifestGeneration = r.ManifestGeneration
	specAlloc.Stale = false
	specAlloc.StaleReason = ""
	spec, err := manifest.Render(inv, specAlloc)
	if err != nil {
		return ReplaceReceipt{Replacement: &r}, err
	}
	validation := manifest.ValidateReadback(spec, inv)
	if !validation.Valid {
		return ReplaceReceipt{Replacement: &r}, fmt.Errorf("new manifest fails readback validation: %s", strings.Join(validation.Errors, "; "))
	}

	// Publish to the replacement-scoped path (stable per replacement id). The
	// publisher's temp-file + atomic rename means a failed attempt never
	// touches the old active manifest and leaves no final new file.
	pub, err := s.Publisher.Publish(r.ID, spec)
	if err != nil {
		r.Attempts++
		r.LastError = err.Error()
		return ReplaceReceipt{
			Operation:       "replace-pending",
			Replacement:     &r,
			OldManifestPath: r.OldManifest.Path,
		}, fmt.Errorf("publish replacement %s: %w", r.ID, err)
	}
	nm := state.ReplacementManifest{
		Generation:  r.ManifestGeneration,
		Path:        pub.Path,
		SHA256:      pub.SHA256,
		PublishedAt: s.now(),
	}
	r.NewManifest = &nm
	r.Status = state.ReplacementPublished
	r.Attempts++
	r.LastError = ""
	if err := s.Store.RecordReplacementPublished(r); err != nil {
		return ReplaceReceipt{Replacement: &r, OldManifestPath: r.OldManifest.Path}, err
	}

	// The commit event is the linearization point: allocation set,
	// reservations and the active manifest pointer switch together.
	r.Status = state.ReplacementCommitted
	r.UpdatedAt = s.now()
	if err := s.Store.CommitReplacement(r); err != nil {
		return ReplaceReceipt{Replacement: &r, OldManifestPath: r.OldManifest.Path}, err
	}
	committed := s.Store.View().Replacements[r.ID]
	receipt := s.committedReceipt(committed)
	receipt.Resumed = resumed
	receipt.Warnings = append([]string(nil), validation.Warnings...)
	return receipt, nil
}

func (s *Service) committedReceipt(r state.Replacement) ReplaceReceipt {
	view := s.Store.View()
	alloc := view.Allocations[r.AllocationID]
	record := view.Manifests[r.AllocationID]
	rr := r
	return ReplaceReceipt{
		Operation:       "replaced",
		Replacement:     &rr,
		Allocation:      &alloc,
		ManifestPath:    record.Path,
		OldManifestPath: r.OldManifest.Path,
	}
}

func nextManifestGeneration(alloc model.Allocation) uint64 {
	if alloc.ManifestGeneration > 0 {
		return alloc.ManifestGeneration + 1
	}
	return alloc.ObservationGeneration + 2
}

func containsID(ids []string, want string) bool {
	for _, id := range ids {
		if id == want {
			return true
		}
	}
	return false
}
