# MMN External APIs

This guide summarizes APIs registered in the current source. Examples target a local node; replace the host and ports for your deployment.

## 1. Connection Endpoints

| Protocol | Default endpoint | CLI option | Purpose |
| --- | --- | --- | --- |
| JSON-RPC 2.0 over HTTP | `http://localhost:8080/` | `--jsonrpc-addr` | Accounts, transaction submission and lookup, health checks |
| gRPC | `localhost:9001` | `--grpc-addr` | Account/transaction APIs, block queries, event streams |
| HTTP metrics | `http://localhost:8001/metrics` | `--listen-addr` | Prometheus node metrics |

## 2. JSON-RPC: HTTP Integration

Send `POST /` with `Content-Type: application/json`.

| Method | `params` | Main response fields |
| --- | --- | --- |
| `health.check` | Omit | Node status, slot, block height, mempool size, uptime |
| `account.getaccount` | `{"address":"<ADDRESS>"}` | `balance`, `nonce`, `decimals` |
| `account.getcurrentnonce` | `{"address":"<ADDRESS>","tag":"pending"}` | `nonce`; accepts `latest` or `pending` |
| `tx.addtx` | `{"tx_msg":{...},"signature":"..."}` | `ok`, `tx_hash`, `error` |
| `tx.gettxbyhash` | `{"tx_hash":"<TX_HASH>"}` | Transaction details, status, `decimals` |
| `tx.getpendingtransactions` | Omit | `total_count`, `pending_txs` |

```bash
curl http://localhost:8080/ -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"health.check"}'

curl http://localhost:8080/ -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":2,"method":"account.getaccount","params":{"address":"<ADDRESS>"}}'
```

Read data from `result`. Check both the top-level JSON-RPC `error` and application errors in `result.error`/`result.ok`. Rate limiting can return HTTP `429`.

## 3. gRPC: Backend and Indexer Integration

Schemas are in [proto/](proto/). Service names use the `mmn.` prefix.

| Service | RPCs and usage |
| --- | --- |
| `AccountService` | `GetAccount`, `GetCurrentNonce`: parameters correspond to the JSON-RPC table |
| `TxService` | `AddTx`, `GetTxByHash`, `GetPendingTransactions`, and `SubscribeTransactionStatus` (see Section 4) |
| `BlockService` | `GetBlockNumber({})`: latest finalized slot; `GetBlockByNumber({block_numbers:[1,2]})`: persisted blocks for requested slots (finalized empty slots are omitted; future slots `> latest_finalized` return `NotFound`); `GetBlockByRange({from_slot:1,to_slot:10})`: inclusive range, maximum 500 slots (finalized empty slots are silently skipped) |
| `HealthService` | `Check({})`: one health check; `Watch({})`: health stream every five seconds |

Run these `grpcurl` examples from the repository root. Supply schemas explicitly because the server does not register reflection. `-plaintext` targets the local server without TLS.

```bash
grpcurl -plaintext -import-path proto -proto health.proto \
  -d '{}' localhost:9001 mmn.HealthService/Check

grpcurl -plaintext -import-path proto -proto block.proto \
  -d '{"from_slot":1,"to_slot":10}' \
  localhost:9001 mmn.BlockService/GetBlockByRange
```

`GetBlockByNumber` and `GetBlockByRange` omit finalized empty slots (`slot <= latest_finalized`) because empty non-genesis blocks are not persisted to node storage; callers should map returned blocks by `slot` rather than positional index. `GetBlockByRange` reports errors in `errors` only for unfinalized future slots or missing tx data.

## 4. Listening for Transactions from External Systems

Use **`mmn.TxService/SubscribeTransactionStatus`**, a server-streaming gRPC API. Send an empty request and keep the connection open:

```bash
grpcurl -plaintext -import-path proto -proto tx.proto \
  -d '{}' localhost:9001 mmn.TxService/SubscribeTransactionStatus
```

Each `TransactionStatusInfo` message includes `tx_hash`, `status`, `sender`, `recipient`, `amount`, `timestamp`, `text_data`, and `extra_info`; block events also include `block_slot`, `block_hash`, and `confirmations`. Failed events include `error_message`.

| Status | Meaning |
| --- | --- |
| `PENDING` (0) | Added to the mempool |
| `CONFIRMED` (1) | Included in a block |
| `FINALIZED` (2) | Transaction finalized |
| `FAILED` (3) | Transaction failed |

Integration behavior:

- The request has no address/hash filters. Filter messages by `tx_hash`, `sender`, or `recipient` in your consumer.
- User-content transactions (`type=2`) are excluded by the current server filter.
- Events are live only: there is no replay cursor or historical subscription. Slow consumers can lose events when the subscriber buffer fills.
- Reconnect after stream failures, process updates idempotently, and reconcile tracked transactions with `GetTxByHash` or finalized blocks with `GetBlockByRange`.
- JSON-RPC currently has no transaction subscription method. HTTP clients can poll `tx.gettxbyhash`.

Current implementation caveat: heartbeat events contain no transaction, but the event bus and stream handler call `event.Transaction().Hash()` without a nil check. This can panic; do not rely on heartbeat delivery. This finding is based on source inspection, not a live stream test.

## 5. Submitting Transactions

Workflow: fetch nonce → build and sign locally → call `AddTx`/`tx.addtx` → save `tx_hash` → query status or consume the stream.

- `tx_msg` contains `type`, `sender`, `recipient`, `amount`, `timestamp` (Unix seconds), `text_data`, `nonce`, `extra_info`, `zk_proof`, and `zk_pub`.
- Types: `0` ZK transfer, `1` key-signed transfer, `2` user content. Use [client/](client/) and [client/crypto.go](client/crypto.go) for signing conventions.
- `amount` and `balance` are integer strings in the smallest unit; divide by `10^decimals` for display.
- The current nonce implementation returns `latest finalized slot - 1` for both tags. Use the returned value as the CLI does; do not automatically increment it.
- `ok=true` indicates acceptance, not finalization.

The CLI can build and sign a transfer:

```bash
go run . transfer -u localhost:9001 -t '<RECIPIENT>' \
  -a 1000 -f /path/to/private-key.txt
```

Keep private keys on the client; do not include them in API requests.

## 6. Monitoring and Browser Configuration

```bash
curl http://localhost:8001/metrics
```

Configure browser access through `CORS_ALLOWED_ORIGINS`, `CORS_ALLOWED_METHODS`, `CORS_ALLOWED_HEADERS`, and `CORS_MAX_AGE` for JSON-RPC requests from another origin.

Sources: [JSON-RPC handlers](jsonrpc/server.go), [gRPC server](network/server_grpc.go), [transaction schema](proto/tx.proto), [event bus](events/eventbus.go), [event filters](security/validation/constants.go), [port settings](cmd/node.go), and [nonce implementation](service/account_service.go). P2P handles node-to-node communication; external applications use the APIs above.
