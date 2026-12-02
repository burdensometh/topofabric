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
- `internal/manifest`: CDI rendering, atomic publication and read-back validation.
  Read-back resolves devices through their persistent PCI identity rather than
  the CDI display name: a rename keeps the association and still reports the
  original allocation and current health, while a PCI address reused by a
  function observed in a newer generation is an identity conflict and never a
  silent takeover of the old allocation.
- `internal/state`: checksummed journal, generations, pending requests and recovery
- `internal/control`: allocation/health orchestration and user-facing receipts

The `testdata/v1` sample is emitted by the legacy fixture writer in
`internal/discovery/legacy.go`; it is not a hand-authored approximation.
