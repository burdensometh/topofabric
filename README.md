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

## Allocation semantics

A request's `count` is the minimum number of functions it needs. When
`require_same_iommu` is set, the IOMMU group — not the individual function — is
the allocation unit: the receipt covers **every healthy function in the selected
group**, never a `count`-sized subset. Groups are ranked by the summed NUMA
distance to `preferred_numa` (a preference, while `require_same_numa` remains a
hard constraint) and by the existing PF/IOMMU tie-breaks.

Closure expansion is validated over the whole delivered set, so it can never
silently include a function that is:

- already reserved by another allocation (`internal/state` reservations);
- outside `allowed_vendors` / `allowed_devices` / `allowed_drivers`;
- unhealthy, or on a different NUMA node when `require_same_numa` is set.

If no IOMMU group yields a combination satisfying every constraint, `Match`
returns `ErrNoMatch`; the control plane then records the request as pending and
leaves inventory generations, allocations and reservations unchanged (and
publishes no manifest). Health observations advance the generation and rematch
pending requests against the healthy closure. The CLI exposes the mode with
`go run ./cmd/topofabric demo --same-iommu --count 2`.

## Production packages

- `internal/discovery`: strict synthetic sysfs and device-node discovery
- `internal/topology`: normalized PF/VF, IOMMU and NUMA relationship graph
- `internal/matcher`: deterministic grouped-device constraint solver
- `internal/manifest`: CDI rendering, atomic publication and read-back validation
- `internal/state`: checksummed journal, generations, pending requests and recovery
- `internal/control`: allocation/health orchestration and user-facing receipts

The `testdata/v1` sample is emitted by the legacy fixture writer in
`internal/discovery/legacy.go`; it is not a hand-authored approximation.
