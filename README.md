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

## PF attachment

A request may set `include_pf` to inject each selected VF's physical control
function alongside it. Attached PFs do not count toward `request.count`: the
count always refers to VFs, while the closure published in the CDI manifest is
the union of requested VFs and distinct attached PFs.

An attached PF is admitted only when it is present, healthy, and not already
reserved by another isolation domain; a reservation can never be bypassed by
pulling a PF in as an attachment. PF device nodes pass through the same
container-path collision and permission checks as VF nodes. Allocations record
`requested_function_ids` and `attached_pf_function_ids` separately, read-back
validation labels every device with its `topofabric.io/role` (`vf` or `pf`),
and releasing an allocation returns its VFs and PFs together.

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
