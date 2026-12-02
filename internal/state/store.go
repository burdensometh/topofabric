package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
)

type ManifestRecord struct {
	AllocationID string    `json:"allocation_id"`
	Generation   uint64    `json:"generation"`
	Path         string    `json:"path"`
	SHA256       string    `json:"sha256"`
	PublishedAt  time.Time `json:"published_at"`
}
type Snapshot struct {
	Inventory   model.Inventory             `json:"inventory"`
	Allocations map[string]model.Allocation `json:"allocations"`
	Pending     map[string]model.Pending    `json:"pending"`
	Reserved    map[string]string           `json:"reserved"`
	Manifests   map[string]ManifestRecord   `json:"manifests"`
	Sequence    uint64                      `json:"sequence"`
}
type Store struct {
	mu        sync.RWMutex
	journal   *Journal
	snapshot  Snapshot
	dir       string
	recovered []string
}

func Open(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("state directory required")
	}
	j, events, err := OpenJournal(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		return nil, err
	}
	s := &Store{journal: j, snapshot: emptySnapshot(), dir: dir}
	for _, e := range events {
		if err := s.apply(e); err != nil {
			j.Close()
			return nil, fmt.Errorf("replay event %d: %w", e.Sequence, err)
		}
	}
	// Crash recovery: reservations are derived from committed allocation
	// events. Any reserved function whose owning allocation is absent is an
	// orphan left by a process that died in the reservation/event window;
	// drop it so a reopened store never carries an ownerless reservation.
	s.mu.Lock()
	s.recovered = s.reconcileOrphansLocked()
	s.mu.Unlock()
	return s, nil
}
func emptySnapshot() Snapshot {
	return Snapshot{Allocations: map[string]model.Allocation{}, Pending: map[string]model.Pending{}, Reserved: map[string]string{}, Manifests: map[string]ManifestRecord{}}
}
func (s *Store) Close() error      { return s.journal.Close() }
func (s *Store) Journal() *Journal { return s.journal }

// Dir returns the state directory this store was opened from.
func (s *Store) Dir() string { return s.dir }

// RecoveredOrphans returns the function IDs whose reservations were reclaimed
// during the last Open/Refresh reconciliation because their owning
// allocation event was missing.
func (s *Store) RecoveredOrphans() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]string(nil), s.recovered...)
}

// Refresh re-reads the journal and applies events appended by other processes
// since this store opened (or last refreshed). It also re-anchors the
// journal's sequence/checksum chain so subsequent appends chain after the
// newest durable event. Callers that coordinate cross-process mutations hold
// the state-directory FileLock.
func (s *Store) Refresh() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	events, validBytes, err := readEvents(s.journal.path)
	if err != nil {
		return err
	}
	if info, statErr := os.Stat(s.journal.path); statErr == nil && info.Size() != validBytes {
		// A crashed writer can leave a partial final line. Drop the torn tail
		// so the next append starts at a clean event boundary.
		if f, openErr := os.OpenFile(s.journal.path, os.O_RDWR, 0o640); openErr == nil {
			_ = f.Truncate(validBytes)
			_ = f.Close()
		}
	}
	for _, e := range events {
		if e.Sequence > s.snapshot.Sequence {
			if err := s.apply(e); err != nil {
				return err
			}
		}
	}
	if n := len(events); n > 0 {
		last := events[n-1]
		s.journal.mu.Lock()
		s.journal.sequence = last.Sequence
		s.journal.checksum = last.Checksum
		s.journal.mu.Unlock()
	}
	s.recovered = s.reconcileOrphansLocked()
	return nil
}

// reconcileOrphansLocked removes Reserved entries whose owner ID is not a
// known allocation. The caller must hold s.mu (write).
func (s *Store) reconcileOrphansLocked() []string {
	orphans := []string{}
	for fid, owner := range s.snapshot.Reserved {
		if _, ok := s.snapshot.Allocations[owner]; !ok {
			delete(s.snapshot.Reserved, fid)
			orphans = append(orphans, fid)
		}
	}
	sort.Strings(orphans)
	s.recovered = append([]string(nil), orphans...)
	return orphans
}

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
