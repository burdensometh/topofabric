package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"time"
	"topofabric/internal/model"
)

const (
	eventInventory       = "inventory.observed"
	eventAllocation      = "allocation.committed"
	eventAllocationStale = "allocation.stale"
	eventReleased        = "allocation.released"
	eventQueued          = "request.queued"
	eventDequeued        = "request.dequeued"
	eventManifest        = "manifest.published"

	eventReplacementStart     = "replacement.started"
	eventReplacementPublished = "replacement.published"
	eventReplacementCommitted = "replacement.committed"
)

type ManifestRecord struct {
	AllocationID string    `json:"allocation_id"`
	Generation   uint64    `json:"generation"`
	Path         string    `json:"path"`
	SHA256       string    `json:"sha256"`
	PublishedAt  time.Time `json:"published_at"`
}
type Snapshot struct {
	Inventory    model.Inventory             `json:"inventory"`
	Allocations  map[string]model.Allocation `json:"allocations"`
	Pending      map[string]model.Pending    `json:"pending"`
	Reserved     map[string]string           `json:"reserved"`
	Manifests    map[string]ManifestRecord   `json:"manifests"`
	Replacements map[string]Replacement      `json:"replacements"`
	Sequence     uint64                      `json:"sequence"`
}
type Store struct {
	mu       sync.RWMutex
	journal  *Journal
	snapshot Snapshot
}

func Open(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("state directory required")
	}
	j, events, err := OpenJournal(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		return nil, err
	}
	s := &Store{journal: j, snapshot: emptySnapshot()}
	for _, e := range events {
		if err := s.apply(e); err != nil {
			j.Close()
			return nil, fmt.Errorf("replay event %d: %w", e.Sequence, err)
		}
	}
	return s, nil
}
func emptySnapshot() Snapshot {
	return Snapshot{Allocations: map[string]model.Allocation{}, Pending: map[string]model.Pending{}, Reserved: map[string]string{}, Manifests: map[string]ManifestRecord{}, Replacements: map[string]Replacement{}}
}
func (s *Store) Close() error      { return s.journal.Close() }
func (s *Store) Journal() *Journal { return s.journal }

func (s *Store) Observe(inv model.Inventory) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := inv.Validate(); err != nil {
		return err
	}
	if s.snapshot.Inventory.Generation > 0 && inv.Generation <= s.snapshot.Inventory.Generation {
		return fmt.Errorf("generation %d does not advance %d", inv.Generation, s.snapshot.Inventory.Generation)
	}
	e, err := s.journal.Append(eventInventory, inv)
	if err != nil {
		return err
	}
	return s.apply(e)
}
func (s *Store) CommitAllocation(a model.Allocation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.ID == "" || a.RequestID == "" || len(a.FunctionIDs) == 0 {
		return errors.New("incomplete allocation")
	}
	if _, exists := s.snapshot.Allocations[a.ID]; exists {
		return fmt.Errorf("allocation %s already exists", a.ID)
	}
	for _, id := range a.FunctionIDs {
		if owner := s.snapshot.Reserved[id]; owner != "" {
			return fmt.Errorf("function %s reserved by %s", id, owner)
		}
		if _, ok := s.snapshot.Inventory.Functions[id]; !ok {
			return fmt.Errorf("function %s absent", id)
		}
	}
	e, err := s.journal.Append(eventAllocation, a)
	if err != nil {
		return err
	}
	return s.apply(e)
}
func (s *Store) MarkStale(id, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.snapshot.Allocations[id]; !ok {
		return fmt.Errorf("allocation %s absent", id)
	}
	e, err := s.journal.Append(eventAllocationStale, map[string]string{"id": id, "reason": reason})
	if err != nil {
		return err
	}
	return s.apply(e)
}
func (s *Store) Release(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.snapshot.Allocations[id]; !ok {
		return fmt.Errorf("allocation %s absent", id)
	}
	e, err := s.journal.Append(eventReleased, map[string]string{"id": id})
	if err != nil {
		return err
	}
	return s.apply(e)
}
func (s *Store) Queue(p model.Pending) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := p.Request.Validate(); err != nil {
		return err
	}
	if _, ok := s.snapshot.Pending[p.Request.ID]; ok {
		return fmt.Errorf("request %s already queued", p.Request.ID)
	}
	e, err := s.journal.Append(eventQueued, p)
	if err != nil {
		return err
	}
	return s.apply(e)
}
func (s *Store) Dequeue(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.snapshot.Pending[id]; !ok {
		return fmt.Errorf("request %s not queued", id)
	}
	e, err := s.journal.Append(eventDequeued, map[string]string{"id": id})
	if err != nil {
		return err
	}
	return s.apply(e)
}
func (s *Store) RecordManifest(r ManifestRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.snapshot.Allocations[r.AllocationID]; !ok {
		return fmt.Errorf("allocation %s absent", r.AllocationID)
	}
	e, err := s.journal.Append(eventManifest, r)
	if err != nil {
		return err
	}
	return s.apply(e)
}
func (s *Store) View() Snapshot { s.mu.RLock(); defer s.mu.RUnlock(); return cloneSnapshot(s.snapshot) }

func (s *Store) apply(e Event) error {
	s.snapshot.Sequence = e.Sequence
	switch e.Type {
	case eventInventory:
		var v model.Inventory
		if err := json.Unmarshal(e.Payload, &v); err != nil {
			return err
		}
		s.snapshot.Inventory = model.CloneInventory(v)
		for id, a := range s.snapshot.Allocations {
			for _, fid := range a.FunctionIDs {
				f, ok := v.Functions[fid]
				if !ok || f.Health != model.Healthy {
					a.Stale = true
					a.StaleReason = "function missing or unhealthy in generation"
					s.snapshot.Allocations[id] = a
					break
				}
			}
		}
	case eventAllocation:
		var a model.Allocation
		if err := json.Unmarshal(e.Payload, &a); err != nil {
			return err
		}
		a.FunctionIDs = append([]string(nil), a.FunctionIDs...)
		s.snapshot.Allocations[a.ID] = a
		for _, id := range a.FunctionIDs {
			s.snapshot.Reserved[id] = a.ID
		}
		delete(s.snapshot.Pending, a.RequestID)
	case eventAllocationStale:
		var v map[string]string
		if err := json.Unmarshal(e.Payload, &v); err != nil {
			return err
		}
		a := s.snapshot.Allocations[v["id"]]
		a.Stale = true
		a.StaleReason = v["reason"]
		s.snapshot.Allocations[a.ID] = a
	case eventReleased:
		var v map[string]string
		if err := json.Unmarshal(e.Payload, &v); err != nil {
			return err
		}
		id := v["id"]
		delete(s.snapshot.Allocations, id)
		delete(s.snapshot.Manifests, id)
		for fid, owner := range s.snapshot.Reserved {
			if owner == id {
				delete(s.snapshot.Reserved, fid)
			}
		}
	case eventQueued:
		var p model.Pending
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return err
		}
		s.snapshot.Pending[p.Request.ID] = p
	case eventDequeued:
		var v map[string]string
		if err := json.Unmarshal(e.Payload, &v); err != nil {
			return err
		}
		delete(s.snapshot.Pending, v["id"])
	case eventManifest:
		var r ManifestRecord
		if err := json.Unmarshal(e.Payload, &r); err != nil {
			return err
		}
		s.snapshot.Manifests[r.AllocationID] = r
	case eventReplacementStart, eventReplacementPublished:
		var r Replacement
		if err := json.Unmarshal(e.Payload, &r); err != nil {
			return err
		}
		r.KeptIDs = append([]string(nil), r.KeptIDs...)
		r.FunctionIDs = append([]string(nil), r.FunctionIDs...)
		if r.NewManifest != nil {
			nm := *r.NewManifest
			r.NewManifest = &nm
		}
		s.snapshot.Replacements[r.ID] = r
	case eventReplacementCommitted:
		var r Replacement
		if err := json.Unmarshal(e.Payload, &r); err != nil {
			return err
		}
		if err := s.applyReplacementCommitted(r); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown event type %s", e.Type)
	}
	return nil
}

func cloneSnapshot(in Snapshot) Snapshot {
	out := in
	out.Inventory = model.CloneInventory(in.Inventory)
	out.Allocations = map[string]model.Allocation{}
	for k, v := range in.Allocations {
		v.FunctionIDs = append([]string(nil), v.FunctionIDs...)
		v.ResolvedNodes = cloneStringMap(v.ResolvedNodes)
		if v.Constraints != nil {
			c := *v.Constraints
			if c.PreferredNUMA != nil {
				n := *c.PreferredNUMA
				c.PreferredNUMA = &n
			}
			v.Constraints = &c
		}
		out.Allocations[k] = v
	}
	out.Pending = map[string]model.Pending{}
	for k, v := range in.Pending {
		out.Pending[k] = v
	}
	out.Reserved = cloneStringMap(in.Reserved)
	out.Manifests = map[string]ManifestRecord{}
	for k, v := range in.Manifests {
		out.Manifests[k] = v
	}
	out.Replacements = map[string]Replacement{}
	for k, v := range in.Replacements {
		v.KeptIDs = append([]string(nil), v.KeptIDs...)
		v.FunctionIDs = append([]string(nil), v.FunctionIDs...)
		if v.NewManifest != nil {
			nm := *v.NewManifest
			v.NewManifest = &nm
		}
		out.Replacements[k] = v
	}
	return out
}
func cloneStringMap(in map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range in {
		out[k] = v
	}
	return out
}
func (s Snapshot) PendingIDs() []string {
	out := make([]string, 0, len(s.Pending))
	for id := range s.Pending {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}
