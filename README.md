# TopoFabric

TopoFabric is a small, unprivileged device-allocation control plane for container
runtimes. It discovers a synthetic sysfs/dev tree, derives PF/VF, IOMMU and NUMA
relationships, matches grouped allocation requests, publishes CDI-compatible JSON
specifications atomically, and reads those specifications back against the current
inventory. Health changes advance an observation generation: existing allocations
remain inspectable while queued requests are rematched against healthy functions.

The repository intentionally operates on caller-supplied directories. It never
opens host `/sys` or `/dev`, never creates device nodes, and needs no elevated
permissions.

## Quick start

```sh
go test ./...
go run ./cmd/topofabric demo --root ./testdata/healthy --state ./var
go run ./cmd/topofabric inspect --state ./var
```

`demo` writes a CDI document under the chosen state directory and prints a JSON
receipt. `inspect` reopens the journal and validates all published mappings against
the latest persisted inventory.

## Production packages

- `internal/discovery`: strict synthetic sysfs and device-node discovery
- `internal/topology`: normalized PF/VF, IOMMU and NUMA relationship graph
- `internal/matcher`: deterministic grouped-device constraint solver
- `internal/manifest`: CDI rendering, atomic publication and read-back validation
- `internal/state`: checksummed journal, generations, pending requests and recovery
- `internal/control`: allocation/health orchestration and user-facing receipts

The `testdata/v1` sample is emitted by the legacy fixture writer in
`internal/discovery/legacy.go`; it is not a hand-authored approximation.

## Queued batch reconfiguration and candidate-group reuse

One health observation is one queue reconfiguration: the pending requests are
processed consecutively against the new topology, and every successful
request occupies its functions for the later ones. `matcher.MatchBatch` and
the control drain in `internal/control/service.go` share a
`matcher.ReusingMatcher` for that batch.

- Requests with the same hard constraint signature (`matcher.ConstraintKey`:
  count, vendor/device/driver filters, node alias, same-NUMA / same-IOMMU /
  distinct-PF / include-PF) enumerate their candidate groups once into a
  `matcher.Catalog`; `PreferredNUMA` is ranking only and is deliberately not
  part of the key.
- Each later request still selects over the cached groups with the live
  reservation map applied as an occupancy filter and the same `Score`
  comparator, so its chosen function list and score are item-by-item identical
  to running the old per-request `Matcher.Match` (and the exhaustive
  `Matcher.Reference` oracle) sequentially. The tfbench comparison fails the
  command if the two engines ever diverge.
- No-solution outcomes stay structured: `*matcher.NoMatchError` wraps
  `ErrNoMatch` and carries the per-reason rejection counts (`reserved`,
  `unhealthy`, `vendor`, ..., `group-constraint`), with `ReasonCodes` /
  `PrimaryReason`; batch failures are also recorded per request in
  `BatchResult.Failed`.
- The catalog is bound to a `*topology.Graph` and guarded by
  `matcher.TopologyFingerprint` over every matcher-relevant relation
  (including NUMA and PF membership). A NUMA/PF refresh builds a new graph and
  a new planner/cache (or calls `UseGraph`/`InvalidateCache`); old groups are
  never reused.

Compare actual evaluated combination counts on the task load:

```sh
bash scripts/baseline.sh
# equivalent to:
go run ./cmd/tfbench --pfs 32 --vfs 4 --requests 100 --oracle 6
```

For the deterministic 32 PF × 4 VF = 128 VF, 100-request seed-63 workload
(all requests `Count=2`, same-NUMA + distinct-PF), the report shows:

- frozen independent enumeration without carry reservations: **179,200**
  combination leaves (the original tfbench `considered` number and digest are
  unchanged);
- sequential batch with occupancy, legacy per-request solver: **41,612**
  evaluated combinations (64 requests placed, exactly the 128/2 capacity;
  36 fail with `reserved`);
- reuse engine catalog enumeration: **1,792** combinations built once (one
  constraint key, 1 build, 99 cache hits) — a ~23× reduction of the search
  enumeration the legacy batch repeats;
- cached-group selection scores **41,612** groups under live occupancy,
  exactly matching the legacy walk count, with identical choices and digest.

`go test ./...` covers the pinned comparison, three-way equivalence against
`Reference` over several workload shapes, cache invalidation on NUMA/PF
changes, distinguishable failure reasons, and the control-layer queue drain.
