package state

import (
	"errors"
	"fmt"
	"sort"
	"time"
	"topofabric/internal/model"
)

// ReplacementStatus is the durable state machine of a one-for-one device
// replacement. The journal is the source of truth; the snapshot is rebuilt
// from it on reopen.
type ReplacementStatus string

const (
	// ReplacementPrepared: the swap plan (kept set, victim, incoming and the
	// group constraints) is confirmed and journaled. The active manifest and
	// reservations are unchanged; the original generation is still served.
	ReplacementPrepared ReplacementStatus = "prepared"
	// ReplacementPublished: the new-generation manifest has been rendered and
	// atomically published to a replacement-scoped path and its digest is
	// journaled. It is not yet the active manifest.
	ReplacementPublished ReplacementStatus = "published"
	// ReplacementCommitted: the commit event switched the allocation to the new
	// device set, moved the active manifest pointer and released the victim.
	ReplacementCommitted ReplacementStatus = "committed"
)

// ReplacementManifest is the digest-bearing reference to a manifest file
// involved in a replacement. It mirrors ManifestRecord without coupling the
// replacement record to the active-manifest map.
type ReplacementManifest struct {
	Generation  uint64    `json:"generation"`
	Path        string    `json:"path"`
	SHA256      string    `json:"sha256"`
	PublishedAt time.Time `json:"published_at"`
}

// Replacement is the durable record of a device replacement saga for one
// allocation. A single open replacement per allocation is enforced.
type Replacement struct {
	ID           string               `json:"id"`
	AllocationID string               `json:"allocation_id"`
	RequestID    string               `json:"request_id"`
	VictimID     string               `json:"victim_id"`
	KeptIDs      []string             `json:"kept_ids"`
	IncomingID   string               `json:"incoming_id"`
	FunctionIDs  []string             `json:"function_ids"`
	Constraints  model.Request        `json:"constraints"`
	OldManifest  ReplacementManifest  `json:"old_manifest"`
	NewManifest  *ReplacementManifest `json:"new_manifest,omitempty"`

	ObservationGeneration uint64            `json:"observation_generation"`
	ManifestGeneration    uint64            `json:"manifest_generation"`
	Status                ReplacementStatus `json:"status"`
	Attempts              int               `json:"attempts"`
	LastError             string            `json:"last_error,omitempty"`
	CreatedAt             time.Time         `json:"created_at"`
	UpdatedAt             time.Time         `json:"updated_at"`
}

// BeginReplacement durably confirms a swap plan. It validates the plan against
// the current snapshot before appending the journal event. No reservation or
// active manifest changes here: the old allocation and its original manifest
// remain fully in force until CommitReplacement.
func (s *Store) BeginReplacement(r Replacement) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validateReplacementShape(r); err != nil {
		return err
	}
	if _, exists := s.snapshot.Replacements[r.ID]; exists {
		return fmt.Errorf("replacement %s already exists", r.ID)
	}
	a, ok := s.snapshot.Allocations[r.AllocationID]
	if !ok {
		return fmt.Errorf("allocation %s absent", r.AllocationID)
	}
	for _, ex := range s.snapshot.Replacements {
		if ex.AllocationID == r.AllocationID && ex.Status != ReplacementCommitted {
			return fmt.Errorf("allocation %s has open replacement %s", r.AllocationID, ex.ID)
		}
	}
	if !containsString(a.FunctionIDs, r.VictimID) {
		return fmt.Errorf("victim %s is not part of allocation %s", r.VictimID, r.AllocationID)
	}
	if len(r.KeptIDs) != len(a.FunctionIDs)-1 {
		return fmt.Errorf("kept set has %d devices, expected %d", len(r.KeptIDs), len(a.FunctionIDs)-1)
	}
	oldSet := stringSet(a.FunctionIDs)
	for _, id := range r.KeptIDs {
		if !oldSet[id] || id == r.VictimID {
			return fmt.Errorf("kept device %s is not a surviving member of allocation %s", id, r.AllocationID)
		}
	}
	if len(r.FunctionIDs) != len(a.FunctionIDs) {
		return fmt.Errorf("new set has %d devices, allocation has %d", len(r.FunctionIDs), len(a.FunctionIDs))
	}
	newSet := stringSet(r.FunctionIDs)
	if newSet[r.VictimID] {
		return fmt.Errorf("new device set still contains victim %s", r.VictimID)
	}
	if !newSet[r.IncomingID] {
		return fmt.Errorf("new device set does not contain incoming %s", r.IncomingID)
	}
	for _, id := range r.FunctionIDs {
		f, ok := s.snapshot.Inventory.Functions[id]
		if !ok {
			return fmt.Errorf("function %s absent from current inventory", id)
		}
		if f.Health != model.Healthy {
			return fmt.Errorf("new set device %s is %s", id, f.Health)
		}
		if owner := s.snapshot.Reserved[id]; owner != "" && owner != r.AllocationID {
			return fmt.Errorf("function %s reserved by %s", id, owner)
		}
	}
	r.Status = ReplacementPrepared
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	r.UpdatedAt = r.CreatedAt
	e, err := s.journal.Append(eventReplacementStart, r)
	if err != nil {
		return err
	}
	return s.apply(e)
}

// RecordReplacementPublished persists the staged new-manifest reference and
// advances the saga to the published state. The allocation's active manifest
// record is intentionally untouched.
func (s *Store) RecordReplacementPublished(r Replacement) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.snapshot.Replacements[r.ID]
	if !ok {
		return fmt.Errorf("replacement %s absent", r.ID)
	}
	if existing.Status == ReplacementCommitted {
		return nil
	}
	if r.NewManifest == nil || r.NewManifest.Path == "" || r.NewManifest.SHA256 == "" {
		return errors.New("published replacement requires manifest path and digest")
	}
	r.Status = ReplacementPublished
	if r.CreatedAt.IsZero() {
		r.CreatedAt = existing.CreatedAt
	}
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = time.Now().UTC()
	}
	e, err := s.journal.Append(eventReplacementPublished, r)
	if err != nil {
		return err
	}
	return s.apply(e)
}

// CommitReplacement appends the single linearization event that switches the
// allocation to the new device set. The snapshot transition (and the identical
// transition during journal replay) atomically updates the allocation, the
// reservation map and the active manifest pointer; the victim reservation is
// deleted only here.
func (s *Store) CommitReplacement(r Replacement) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.snapshot.Replacements[r.ID]
	if !ok {
		return fmt.Errorf("replacement %s absent", r.ID)
	}
	if existing.Status == ReplacementCommitted {
		return nil
	}
	a, ok := s.snapshot.Allocations[r.AllocationID]
	if !ok {
		return fmt.Errorf("allocation %s absent", r.AllocationID)
	}
	if r.NewManifest == nil || r.NewManifest.Path == "" || r.NewManifest.SHA256 == "" {
		return errors.New("committing replacement requires a published new manifest")
	}
	if len(r.FunctionIDs) != len(a.FunctionIDs) {
		return fmt.Errorf("replacement changes group size from %d to %d", len(a.FunctionIDs), len(r.FunctionIDs))
	}
	for _, id := range r.FunctionIDs {
		if _, ok := s.snapshot.Inventory.Functions[id]; !ok {
			return fmt.Errorf("function %s absent from current inventory", id)
		}
		if owner := s.snapshot.Reserved[id]; owner != "" && owner != r.AllocationID {
			return fmt.Errorf("function %s reserved by %s at commit", id, owner)
		}
	}
	r.Status = ReplacementCommitted
	if r.CreatedAt.IsZero() {
		r.CreatedAt = existing.CreatedAt
	}
	r.UpdatedAt = time.Now().UTC()
	e, err := s.journal.Append(eventReplacementCommitted, r)
	if err != nil {
		return err
	}
	return s.apply(e)
}

// applyReplacementCommitted is the replay/transition logic for the commit
// event. It must be deterministic and side-effect free beyond the snapshot.
func (s *Store) applyReplacementCommitted(r Replacement) error {
	a, ok := s.snapshot.Allocations[r.AllocationID]
	if !ok {
		return fmt.Errorf("replacement %s commits missing allocation %s", r.ID, r.AllocationID)
	}
	newSet := stringSet(r.FunctionIDs)
	// Release every device this allocation held that is not in the new set
	// (exactly the victim in a one-for-one swap). This is the only point at
	// which the old device becomes available again.
	for fid, owner := range s.snapshot.Reserved {
		if owner == r.AllocationID && !newSet[fid] {
			delete(s.snapshot.Reserved, fid)
		}
	}
	// Claim the incoming set under the same allocation owner. Any conflicting
	// owner is a hard error rather than an overwrite.
	for _, fid := range r.FunctionIDs {
		if owner := s.snapshot.Reserved[fid]; owner != "" && owner != r.AllocationID {
			return fmt.Errorf("function %s reserved by %s at replacement commit", fid, owner)
		}
		s.snapshot.Reserved[fid] = r.AllocationID
	}
	a.FunctionIDs = append([]string(nil), r.FunctionIDs...)
	a.ObservationGeneration = r.ObservationGeneration
	a.ManifestGeneration = r.ManifestGeneration
	a.Stale = false
	a.StaleReason = ""
	// Rebuild the alias->node resolution for the new set from the current
	// inventory so the allocation record never retains the victim's aliases.
	nodes := map[string]string{}
	for _, id := range r.FunctionIDs {
		if f, ok := s.snapshot.Inventory.Functions[id]; ok {
			for alias, path := range f.Aliases {
				nodes[alias] = path
			}
		}
	}
	a.ResolvedNodes = nodes
	s.snapshot.Allocations[a.ID] = a

	// Switch the single active manifest record to the new-generation spec. The
	// old manifest file remains on disk at its original path as the original
	// generation artifact; the journaled OldManifest reference preserves its
	// digest. From here on Reopen/Inspect/new launches see only the new set.
	s.snapshot.Manifests[r.AllocationID] = ManifestRecord{
		AllocationID: r.AllocationID,
		Generation:   r.ManifestGeneration,
		Path:         r.NewManifest.Path,
		SHA256:       r.NewManifest.SHA256,
		PublishedAt:  r.NewManifest.PublishedAt,
	}
	r.Status = ReplacementCommitted
	r.KeptIDs = append([]string(nil), r.KeptIDs...)
	r.FunctionIDs = append([]string(nil), r.FunctionIDs...)
	nm := *r.NewManifest
	r.NewManifest = &nm
	s.snapshot.Replacements[r.ID] = r
	return nil
}

// OpenReplacements returns non-terminal replacements sorted by ID.
func (s Snapshot) OpenReplacements() []Replacement {
	out := make([]Replacement, 0)
	for _, r := range s.Replacements {
		if r.Status != ReplacementCommitted {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func validateReplacementShape(r Replacement) error {
	if r.ID == "" {
		return errors.New("replacement id required")
	}
	if r.AllocationID == "" {
		return errors.New("allocation id required")
	}
	if r.VictimID == "" {
		return errors.New("victim id required")
	}
	if r.IncomingID == "" {
		return errors.New("incoming id required")
	}
	if len(r.KeptIDs) == 0 {
		return errors.New("kept devices required")
	}
	if len(r.FunctionIDs) == 0 {
		return errors.New("new function set required")
	}
	if err := r.Constraints.Validate(); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, id := range append(append([]string(nil), r.KeptIDs...), r.IncomingID) {
		if id == "" {
			return errors.New("empty function id in replacement")
		}
		if seen[id] {
			return fmt.Errorf("replacement repeats function %s", id)
		}
		seen[id] = true
	}
	return nil
}

func containsString(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

func stringSet(xs []string) map[string]bool {
	out := make(map[string]bool, len(xs))
	for _, x := range xs {
		out[x] = true
	}
	return out
}
