package matcher

import (
	"fmt"
	"sort"

	"topofabric/internal/model"
)

// matchIOMMU solves requests that require IOMMU isolation.
//
// The IOMMU group is the allocation unit. A valid delivery is the COMPLETE set
// of healthy functions in one group; Request.Count is a minimum size (the
// group must hold at least Count healthy functions), never an exact delivery
// size. Returning only a Count-sized subset would split an isolation group and
// is therefore forbidden.
//
// A candidate group is accepted only when the whole expanded delivery keeps
// every request guarantee:
//   - no member is occupied by another allocation (Reserved exclusion);
//   - every member stays inside the allowed vendor/device/driver categories;
//   - a NodeAlias, when given, resolves to a member of the group;
//   - hard pairwise topology constraints (RequireSameNUMA,
//     RequireDistinctPF) hold over the delivered set;
//   - the optional IncludePF closure is re-checked for the same rules so
//     expansion can never silently add an occupied or out-of-category PF.
//
// PreferredNUMA is a soft preference: candidates are ranked by the summed NUMA
// distance of the full delivery (see score/less). When no group yields a valid
// delivery the caller returns ErrNoMatch; the control plane then queues the
// request without mutating inventory or reservations.
func (m Matcher) matchIOMMU(req model.Request) (Result, error) {
	groups := m.Graph.IOMMUGroups()
	rejected := map[string]int{}
	best := Result{Rejected: rejected}
	found := false
	for _, group := range groups {
		best.Considered++
		delivery, reason, ok := m.iommuGroupDelivery(group, req)
		if !ok {
			rejected[reason]++
			continue
		}
		score := m.score(delivery, req)
		if !found || less(score, best.Score) {
			found = true
			best.FunctionIDs = append([]string(nil), delivery...)
			best.Score = score
		}
	}
	if !found {
		return Result{}, fmt.Errorf("%w: iommu groups=%d rejected=%v", ErrNoMatch, len(groups), rejected)
	}
	best.Rejected = rejected
	return best, nil
}

// iommuGroupDelivery builds the full healthy delivery for one IOMMU group and
// validates every constraint over the expanded set. On failure it returns a
// stable reject reason using the same vocabulary as Matcher.filter.
func (m Matcher) iommuGroupDelivery(group int, req model.Request) ([]string, string, bool) {
	healthy := m.Graph.HealthyIOMMUGroup(group)
	if len(healthy) < req.Count {
		return nil, "count", false
	}
	if reason := m.validateDeliveryMembers(healthy, req); reason != "" {
		return nil, reason, false
	}
	if req.RequireSameNUMA {
		node := m.Graph.Functions[healthy[0]].NUMANode
		for _, id := range healthy[1:] {
			if m.Graph.Functions[id].NUMANode != node {
				return nil, "numa", false
			}
		}
	}
	if req.RequireDistinctPF {
		seenPF := map[string]bool{}
		for _, id := range healthy {
			pf := m.Graph.Functions[id].PF
			if seenPF[pf] {
				return nil, "distinct-pf", false
			}
			seenPF[pf] = true
		}
	}
	delivery := append([]string(nil), healthy...)
	if req.IncludePF {
		closed, err := m.Graph.Closure(delivery, true)
		if err != nil {
			return nil, "closure", false
		}
		added := make([]string, 0, len(closed)-len(delivery))
		base := map[string]bool{}
		for _, id := range delivery {
			base[id] = true
		}
		for _, id := range closed {
			if !base[id] {
				added = append(added, id)
			}
		}
		if reason := m.validateDeliveryMembers(added, req); reason != "" {
			return nil, reason, false
		}
		delivery = closed
	}
	sort.Strings(delivery)
	return delivery, "", true
}

// validateDeliveryMembers enforces the per-function hard rules that closure
// expansion must never bypass: healthy state, ownership exclusion and the
// allowed device categories. NodeAlias is an anchor constraint: at least one
// delivered member must carry the alias.
func (m Matcher) validateDeliveryMembers(ids []string, req model.Request) string {
	aliasAnchored := req.NodeAlias == ""
	for _, id := range ids {
		f, ok := m.Graph.Functions[id]
		if !ok {
			return "unknown-function"
		}
		if f.Health != model.Healthy {
			return "unhealthy"
		}
		if owner := m.Reserved[id]; owner != "" && owner != req.ID {
			return "reserved"
		}
		if !member(f.Vendor, req.AllowedVendors) {
			return "vendor"
		}
		if !member(f.Device, req.AllowedDevices) {
			return "device"
		}
		if !member(f.Driver, req.AllowedDrivers) {
			return "driver"
		}
		if req.NodeAlias != "" {
			if _, ok := f.Aliases[req.NodeAlias]; ok {
				aliasAnchored = true
			}
		}
	}
	if !aliasAnchored {
		return "alias"
	}
	return ""
}

// referenceIOMMU is the exhaustive oracle for IOMMU-isolated requests. It
// walks every IOMMU group as the atomic allocation unit and applies the same
// full-closure rules directly; it is intentionally written as a separate loop
// so the group solver above cannot hide a pruning mistake.
func (m Matcher) referenceIOMMU(req model.Request) (Result, error) {
	best := Result{Rejected: map[string]int{}}
	found := false
	for _, group := range m.Graph.IOMMUGroups() {
		best.Considered++
		members := m.Graph.HealthyIOMMUGroup(group)
		if len(members) < req.Count {
			continue
		}
		valid := true
		anchor := req.NodeAlias == ""
		sameNUMA := true
		distinctPF := true
		numa := m.Graph.Functions[members[0]].NUMANode
		pfs := map[string]bool{}
		for _, id := range members {
			f := m.Graph.Functions[id]
			if f.Health != model.Healthy {
				valid = false
				break
			}
			if owner := m.Reserved[id]; owner != "" && owner != req.ID {
				valid = false
				break
			}
			if !member(f.Vendor, req.AllowedVendors) || !member(f.Device, req.AllowedDevices) || !member(f.Driver, req.AllowedDrivers) {
				valid = false
				break
			}
			if req.NodeAlias != "" {
				if _, ok := f.Aliases[req.NodeAlias]; ok {
					anchor = true
				}
			}
			if req.RequireSameNUMA && f.NUMANode != numa {
				sameNUMA = false
			}
			if req.RequireDistinctPF {
				if pfs[f.PF] {
					distinctPF = false
				}
				pfs[f.PF] = true
			}
		}
		if !valid || !anchor || !sameNUMA || !distinctPF {
			continue
		}
		delivery := append([]string(nil), members...)
		if req.IncludePF {
			closed, err := m.Graph.Closure(delivery, true)
			if err != nil {
				continue
			}
			base := map[string]bool{}
			for _, id := range delivery {
				base[id] = true
			}
			for _, id := range closed {
				if base[id] {
					continue
				}
				f := m.Graph.Functions[id]
				if f.Health != model.Healthy || (m.Reserved[id] != "" && m.Reserved[id] != req.ID) ||
					!member(f.Vendor, req.AllowedVendors) || !member(f.Device, req.AllowedDevices) || !member(f.Driver, req.AllowedDrivers) {
					valid = false
					break
				}
			}
			if !valid {
				continue
			}
			delivery = closed
		}
		sort.Strings(delivery)
		score := m.score(delivery, req)
		if !found || less(score, best.Score) {
			found = true
			best.FunctionIDs = append([]string(nil), delivery...)
			best.Score = score
		}
	}
	if !found {
		return Result{}, ErrNoMatch
	}
	return best, nil
}
