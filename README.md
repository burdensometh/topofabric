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

## Snapshot migration (v1 → v2)

The legacy fixture writer (`cmd/legacyfixture`, `internal/discovery/legacy.go`)
emits the original v1 snapshot: each device carries its name, BDF, PF, IOMMU/NUMA
numbers, health and **node paths only** — no device-node major/minor metadata and
no observation generation. The migration command converts such a snapshot into the
current v2 snapshot format (`version: 2`, a non-zero `generation` observation
generation and complete `model.Function` node metadata):

```sh
go run ./cmd/legacyfixture --root ./testdata/healthy --out ./testdata/v1/inventory.json

# separate, untouched v1 source + new v2 document
go run ./cmd/migrate \
  --input  ./testdata/v1/inventory.json \
  --root   ./testdata/healthy \
  --output ./testdata/v1/inventory.v2.json

# same workflow through the main CLI
go run ./cmd/topofabric migrate --input ./testdata/v1/inventory.json \
  --root ./testdata/healthy --output ./testdata/v1/inventory.v2.json

# or atomically replace the v1 file in place
go run ./cmd/migrate --input ./testdata/v1/inventory.json \
  --root ./testdata/healthy --in-place
```

The JSON receipt lists the original `function_names`; the v2 document is read back
with `discovery.DecodeSnapshot` (or `migration.Readback`), and every migrated
function is keyed by its original v1 `name`, so existing callers can look devices
up by the same function names.

Node numbers absent from v1 records (the `major`/`minor` pairs and the rest of the
node metadata) are filled **only** from the caller-supplied node directory
(`<root>/sys/bus/pci/devices/*/nodes.json`, parsed with the same strict rules and
backing-node checks as the scanner). The migrator never derives device numbers from
indices or names. If a node path has no catalog entry, or the catalog contains
conflicting metadata for one path, migration stops with a typed error
(`discovery.ErrNodeNotFound` / `*discovery.AmbiguousNodeError` wrapping
`discovery.ErrAmbiguousNode`) and publishes nothing.

The commit is crash-safe and reopen-friendly: the complete v2 document is written to
a temp file in the target directory, fsynced and atomically renamed (with the
directory fsynced). In separate-output mode the v1 source is never modified; in
`--in-place` mode the rename swaps the path, so after an interrupted run a reopen
sees either the complete old v1 state or the complete new v2 state — never a partial
mix. Re-running the command is idempotent (`operation: "already-migrated"`) and sweeps
temp files left by a killed attempt; `migration.Recover(dir)` /
`discovery.SweepMigrationTemps(dir)` performs the cleanup explicitly. Library entry
points: `discovery.Migrate` with `discovery.MigrateConfig`,
`discovery.DecodeLegacyV1Catalog`, `discovery.LoadNodeCatalog` and the
ambiguity-aware `discovery.NodeCatalog`; the `internal/migration` package wraps
them for callers and the CLI.

## Production packages

- `internal/discovery`: strict synthetic sysfs and device-node discovery; v1/v2 snapshot codecs and crash-safe v1→v2 migration with ambiguity-checked node catalog
- `internal/topology`: normalized PF/VF, IOMMU and NUMA relationship graph
- `internal/matcher`: deterministic grouped-device constraint solver
- `internal/manifest`: CDI rendering, atomic publication and read-back validation
- `internal/state`: checksummed journal, generations, pending requests and recovery
- `internal/control`: allocation/health orchestration and user-facing receipts
- `internal/migration`: caller-facing migration orchestration and `migrate` CLI wiring

The `testdata/v1` sample is emitted by the legacy fixture writer in
`internal/discovery/legacy.go`; it is not a hand-authored approximation.
