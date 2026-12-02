#!/bin/sh
set -eu
go test ./...
go run ./cmd/legacyfixture --root ./testdata/healthy --out ./testdata/v1/inventory.json
go run ./cmd/migrate --input ./testdata/v1/inventory.json --root ./testdata/healthy --output ./testdata/v1/inventory.v2.json
go run ./cmd/tfbench --pfs 32 --vfs 4 --requests 100 --oracle 6
