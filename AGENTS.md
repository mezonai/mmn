# Repository Guidelines

## Project Structure & Module Organization

MMN is a Go blockchain node. `main.go` launches the Cobra CLI in `cmd/`. Core logic lives in `block/`, `transaction/`, `mempool/`, `consensus/`, `poh/`, and `ledger/`. Networking uses `p2p/`, `network/` (gRPC), and `jsonrpc/`; persistence is split between `db/` and `store/`. API schemas and generated bindings live in `proto/`. Tests sit beside source files; `client_test/stress-test/` contains load tools and report templates. `config/` holds genesis configuration, while `monitoring/` contains dashboards and service configuration.

## Build, Test, and Development Commands

Use the Go toolchain specified in `go.mod` (Go 1.24.0, toolchain 1.24.5).

- `go mod download`: fetch dependencies.
- `go build -o bin/mmn .`: build the CLI from the root entry point.
- `go run . bootnode --bootstrap-p2p-port 9000`: start a bootstrap peer.
- `go run . init --data-dir ./node-data/node1 --genesis config/genesis.yml --database leveldb`: initialize local node storage. Follow `README.md` for node startup and peer addresses.
- `go run . prune-empty-blocks --data-dir ./node-data/node1 --database leveldb --dry-run`: scan and report (or prune without `--dry-run`) historical empty non-genesis blocks offline (stop the node first; compacts DB by default via `--compact=true`).
- `DB_VENDOR=leveldb docker compose up -d --build`: build and run the container stack with LevelDB.
- `go test ./...`: run all Go tests; client integration tests require a local node.
- `golangci-lint run`: run lint checks from `.golangci.yaml`.
- `make protogen`: regenerate protobuf bindings; requires `protoc`, `protoc-gen-go`, and `protoc-gen-go-grpc`.

RocksDB builds require `-tags rocksdb`, CGO, and native libraries; use `Dockerfile` for the dependency and linker setup.

## Storage & Sync Invariants

- Empty non-genesis blocks (`slot > 0` with zero transactions) still participate in PoH and voting via an in-memory bounded cache in `store/blockstore.go`, but are **not persisted** to DB (`blk:<slot>` and `blk_finalized:<slot>` are skipped).
- PoH seed continuity across restarts and P2P sync relies on `blk_meta:latest_finalized_hash` (32 bytes, overwritten in place) and `LatestSlotResponse.LatestSlotHash`. Always use `LastEntryInfoAtSlot` instead of assuming `Block(latestFinalized)` exists on disk.
- `GetBatch` and `IterateBlocks` read DB-only (persisted blocks). P2P sync (`p2p/block.go`, `p2p/block_ordering.go`) streams and applies sparse blocks in ascending slot order without fabricating empty blocks.

## Coding Style & Naming Conventions

Format Go changes with `gofmt` and use tabs for indentation. Follow existing lowercase package names, snake_case filenames, and Go exported/unexported identifier conventions. Edit `.proto` schemas and regenerate bindings instead of editing `*.pb.go` manually. Run the configured golangci-lint v2 checks before submitting.

## Testing Guidelines

Use Go's `testing` package, `*_test.go` files, and `TestXxx` functions. Cover main logic and important edge cases; no numeric coverage threshold is configured. Run focused tests with `go test ./mempool ./events ./security/validation`. Client tests target `localhost:9001`; use a disposable development node. See the stress-test README for load testing.

## Commit & Pull Request Guidelines

History commonly uses issue-prefixed summaries such as `#518: Send sender and receiver address for mezon` or `mmn#512: Fix ...`. Keep summaries concise and action-oriented. Follow `.github/pull_request_template.md`: link the ticket and design diagram, explain behavior and validation, identify environment changes, and obtain one peer approval before senior review. Never commit secrets or hardcode configuration; use `.env.example` as the configuration reference.
