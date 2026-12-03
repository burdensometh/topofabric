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

## Device replacement

When one of the two devices in a grouped allocation needs replacement,
`topofabric replace` performs a durable, crash-safe one-for-one swap:

```sh
go run ./cmd/topofabric demo --root ./testdata/healthy --state ./var
go run ./cmd/topofabric replace --state ./var \
  --allocation alloc-demo-g1 --victim vf-a0
go run ./cmd/topofabric inspect --state ./var
```

The surviving peer (`vf-b0`) is kept only while it is still healthy and satisfies
the original group constraints (`--same-numa`, `--distinct-pf`,
`--same-iommu`, vendor/device/driver/alias filters). The incoming device is
chosen by the same deterministic constraint solver as a fresh allocation
(`--incoming` pins an explicit candidate); devices reserved by other allocations
are never eligible, and the complete new group must pass the same NUMA/PF/IOMMU
closure checks.

The replacement is a three-event saga in the checksummed journal
(`replacement.started`, `replacement.published`, `replacement.committed`):

1. **Confirmed plan** — the kept set, victim, incoming and constraints are
   journaled. Reservations and the active manifest are unchanged; the original
   CDI document stays at its path and remains readable at its original
   observation generation.
2. **New manifest staged** — the new-generation spec is rendered against the
   current inventory and atomically published to a replacement-scoped path
   (`cdi/repl-<allocation>-<victim>.json`); the old active manifest record is
   untouched. A failed rename or publish leaves no final new file.
3. **Commit** — the `replacement.committed` event is the single linearization
   point: the allocation switches to the new device set, the active manifest
   record points at the new spec, the victim's reservation is released (only
   then), and the incoming is reserved under the same allocation. The old
   manifest file is retained as the original-generation artifact.

Retrying the same `replace` (same allocation/victim) adopts the existing saga
instead of creating a second lineage, so a publish failure or retry can never
leave two active manifests. After a process restart, `topofabric resume`
continues every non-terminal replacement from its persisted stage (reusing a
staged manifest whose digest still matches, otherwise republishing), and
`inspect` lists `replacements` with their status and resumability. The Go API
offers the same flow via `control.Service.Replace`, `ResumeReplacement`,
`ResumeReplacements` and `Recover`.

## Production packages

- `internal/discovery`: strict synthetic sysfs and device-node discovery
- `internal/topology`: normalized PF/VF, IOMMU and NUMA relationship graph
- `internal/matcher`: deterministic grouped-device constraint solver
- `internal/manifest`: CDI rendering, atomic publication and read-back validation
- `internal/state`: checksummed journal, generations, pending requests, replacement sagas and recovery
- `internal/control`: allocation/health/replacement orchestration and user-facing receipts

The `testdata/v1` sample is emitted by the legacy fixture writer in
`internal/discovery/legacy.go`; it is not a hand-authored approximation.
