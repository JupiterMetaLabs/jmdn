# Metrics

jmdn serves Prometheus metrics on its metrics port. This page covers the endpoint, the node-status metrics, which give a node's state without asking the node anything, the sequencer's proposal-refusal counter, and the public JSON-RPC request metrics.

## Endpoint

- **Address:** `binds.metrics:ports.metrics`. Defaults: bind `127.0.0.1`, port `0`, which means **disabled**. Enable it with `ports.metrics: 8081` in the config, `-metrics 8081`, or `JMDN_PORTS_METRICS=8081` (Docker: also set `JMDN_BINDS_METRICS` if the scraper is outside the container).
- **Port in use:** the listener is bound at start. If the address cannot be bound (another process holds the port), jmdn logs one ERROR line, `Metrics server cannot listen; /metrics is not served`, with `addr` and the error, does not print the `Metrics available at` line, and runs on without `/metrics`. `sudo ss -ltnp` shows which process holds the port.
- **Path:** `GET /metrics`, and nothing else. The server uses its own mux, so the profiler's `/debug/pprof/*` is never on this port.
- **Auth:** none, plain HTTP. Keep it on `127.0.0.1` (or an internal network) and scrape it from the same host. See [PORTS.md](../PORTS.md), section 9.
- **Cost:** a scrape reads values held in memory. The node-status metrics below make no database query and no RPC call, and take no lock on the block-apply path. Scraping does not write an access log line.

```
curl -s http://127.0.0.1:8081/metrics | grep -E '^jmdn_(block_|build_info|node_is_sequencer|startup_db_lock_failures)|^process_start_time_seconds'
```

The same registry also carries the standard Go runtime (`go_*`) and process (`process_*`) collectors (registered in `metrics/goroutines_metrics.go`).

## Node-status metrics

| Metric | Type | Labels | Meaning | Updated |
|---|---|---|---|---|
| `jmdn_block_height` | gauge | none | The node's committed tip: the highest block it has applied, or the `latest_block` committed-tip marker, whichever is higher. It only rises within a process. See [What `jmdn_block_height` counts](#what-jmdn_block_height-counts). | When a block apply succeeds (applied, stored and marked: the `Block processed successfully` path of `BlockProcessing`, which every live, catch-up and follow path goes through), and whenever the committed-tip marker `latest_block` advances (`DB_OPs.UpdateLatestBlockMonotonic`, which every apply path calls after its apply and store; it also covers tip repair). Seeded once at boot from the stored tip (the `latest_block` marker or the applied anchor, whichever is higher: two sync-KV reads, no SQL). `0` until a block is known. |
| `jmdn_block_apply_duration_seconds` | histogram | `phase` | Wall time of successful block applies, per phase and in total. | Once per successful block apply, beside the `Block apply phases` log line. Failed or refused applies, and blocks skipped as already applied, are not observed. |
| `jmdn_block_apply_halted` | gauge | none | `1` while block apply is halted on this node (it holds a partially applied block and must be rebuilt, see [block-apply-halt.md](block-apply-halt.md)), `0` otherwise. Same state as `GET /consensus/apply-halt` whenever that endpoint answers. The endpoint loads the halt record on first use and returns an error while it cannot read it; in that window a node that halted in this process shows `1` on both gauges. **`0` does not mean "not halted" on its own:** read it with `jmdn_block_apply_halt_known`. | On every halt transition: a halt, the halt record of an earlier run loaded at boot, and `POST /consensus/apply-halt/clear`. |
| `jmdn_block_apply_halt_known` | gauge | none | `1` when `jmdn_block_apply_halted` is the node's known halt state. `0` while the halt state is unknown: from process start until the halt record is first read (the metrics server starts before the boot read, so the first scrapes of a starting node read `0`), and whenever a read of the halt record fails while the node is not halted in this process. While the record cannot be read, block apply refuses every block (fails closed) and `GET /consensus/apply-halt` returns an error, yet `jmdn_block_apply_halted` reads `0`. | Set to `1` when the halt record is read, on a halt and on a successful clear (the record is then erased; it is read again at the next status check); set to `0` when a read of the record fails and the node is not halted in this process. Updated together with `jmdn_block_apply_halted`, from the reads block apply already makes: no extra I/O. |
| `jmdn_build_info` | gauge (always `1`) | `version`, `commit`, `go_version` | The running build, as `jmdn --version` prints it. `version` is the git tag, else `dev-<commit>`, else `unknown`; `commit` is the git commit or `unknown`. | Set at start. |
| `jmdn_node_is_sequencer` | gauge | none | `1` if this node holds the registered sequencer sign key, `0` otherwise. The same signal as the existing `reputation_node_is_sequencer` (both read `seednode.IsSequencer`). The key is registered by `Sequencer.WireCommitteeSources`, which runs (a) whenever this node's block-generation server starts consensus for a block (`Sequencer.NewConsensus`, from the HTTP handler in `Block/Server.go` and the gRPC `ProcessBlock` in `Block/grpc_server.go`), and (b) at startup on a node with `fastsync.enable_catchup: false` that has no `consensus.seed_authority_bls_pub` or no `network.seednode`. So it reads `1` on **any** node whose block-generation server (`ports.blockgen`) has started consensus for a block, sequencer or not, and a sequencer with a pinned seed authority reads `0` until it proposes its first block after a start. | Read at scrape time (an in-memory flag). |
| `jmdn_startup_db_lock_failures` | gauge | none | ThebeDB startup attempts in a row that failed on a table lock in this process: the startup schema migration timed out (30 s `lock_timeout`) or deadlocked on a lock another session holds on a jmdn table, or found an index build running on one. jmdn retries without a cap and logs each retry with the sessions holding the lock, at WARN, then at ERROR from the 5th failure in a row on. `0` when there was none, and back to `0` once ThebeDB opens. The metrics server starts before this step, so a node stuck there is visible. See [DB-TASK-POOLS.md, Rollout](audit/DB-TASK-POOLS.md#rollout). | On each failed attempt (before its backoff) and once when ThebeDB opens. No database query. |

The process start time is `process_start_time_seconds` from the process collector; jmdn adds no metric of its own for it.

### What `jmdn_block_height` counts

`jmdn_block_height` is the node's **committed tip**: the highest block it has applied in this process, or the `latest_block` marker, whichever is higher. It follows the marker as well as the applies because the marker is the tip the node's consensus builds on (a live block is admitted at marker + 1), and because some blocks are committed without a live apply in this process: tip repair (blocks applied in an earlier run whose marker write failed) and the boot seed.

Every path in this build that advances the marker does so only after the block's apply and store succeeded: the live receive path, the sequencer's own commit, ThebeSync catch-up, and tip repair (which advances only over stored blocks whose transactions are all marked applied).

### `phase` values

`phase` takes exactly these values, all created at start (so a series is present at `0` before the first block):

| `phase` | Covers |
|---|---|
| `marker_check` | block-processed marker read |
| `prep` | disk guard, ART ordinal floor |
| `snapshot` | rollback snapshot of every affected account |
| `prefilter` | `tx_processed` marker batch lookup |
| `txs` | per-transaction apply loop, including the group commits it triggers |
| `group_commit` | commit of the last open group |
| `fingerprint` | post-apply state fingerprint (contract execution on) |
| `store` | `StoreZKBlock` (block, snapshot, proof, transaction rows) |
| `block_marker` | block-processed marker and processing-marker cleanup |
| `total` | the whole apply: the `duration_ms` of the `Block apply phases` line, from the start of the apply (after the block-apply lock is taken) to its return, including the applied-anchor update after the last phase |

A phase that did not run on a block is not observed for that block: `fingerprint` only with contract execution on, `store` only on paths that store the block during apply. So a phase's `_count` is the number of successful applies in which it ran, and `total` counts every successful apply.

Buckets (seconds): `0.001, 0.005, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 15, 20, 30, 45, 60, 90, 120`. A sub-millisecond phase lands in the first bucket.

### Series count

About 220 series per node for these metrics: the histogram is 10 `phase` values × 21 series (18 buckets, `+Inf`, `_sum`, `_count`) = 210, plus one each for the six gauges. None grows with peers, transactions or blocks.

### Example queries

```
# Blocks behind the highest node scraped
scalar(max(jmdn_block_height)) - jmdn_block_height

# Node not advancing
delta(jmdn_block_height[5m]) == 0

# p90 apply time, and which phase dominates
histogram_quantile(0.9, sum by (le) (rate(jmdn_block_apply_duration_seconds_bucket{phase="total"}[15m])))
sum by (phase) (rate(jmdn_block_apply_duration_seconds_sum{phase!="total"}[15m]))

# Halted, or halt state unknown (block apply then refuses every block).
# Alert on both: halted == 1 alone misses a node whose halt record cannot be
# read.
jmdn_block_apply_halted == 1 or jmdn_block_apply_halt_known == 0

# Startup stuck behind another session's lock on a jmdn table (jmdn keeps
# retrying; its log names the sessions holding the lock)
jmdn_startup_db_lock_failures >= 5
```

Alert rules for the halt and a stuck start. A halt is urgent; an unknown state is only urgent if it lasts, because a starting node serves `/metrics` before it reads the halt record (the boot read comes after opening ThebeDB and recovery, which can take minutes on a large node). Measure that gap on your nodes (the time from the start of the process to the first scrape with `jmdn_block_apply_halt_known == 1`) and keep the second `for` above it. A start stuck behind another session's lock needs no `for`: the gauge reaches 5 only after about 2 to 5 minutes of failed attempts.

```yaml
- alert: JmdnBlockApplyHalted
  expr: jmdn_block_apply_halted == 1
  for: 1m
- alert: JmdnBlockApplyHaltStateUnknown
  expr: jmdn_block_apply_halt_known == 0
  for: 10m
- alert: JmdnStartupStuckOnDBLock
  expr: jmdn_startup_db_lock_failures >= 5
```

## Sequencer proposal refusals

| Metric | Type | Labels | Meaning | Updated |
|---|---|---|---|---|
| `jmdn_sequencer_txs_refused_total` | counter | `kind` | Transactions the sequencer kept out of a proposal: the `refused_txs` of a `422 tx_refused` answer from `/api/process-block`, or the hashes of a gRPC `FailedPrecondition` `tx_refused: … tx_retry: …`. `kind="retry"`: held back for a later block (`"retry": true`); Ordo requeues it. `kind="refused"`: dropped for good (a transaction that breaks the gas rules from `consensus.tx_gas_rules_height`, or, below `consensus.contract_value_rules_height`, a contract transaction that destroys a contract with itself as beneficiary). | Once per refused proposal attempt, in `stampProposalAccountNonces` (the one proposal step both ingresses run), with each distinct transaction counted once (as `refused` if it is refused for good, else as `retry`). A transaction held back again in a later attempt is counted again. In memory only: no database access and no log line. Only proposal ingress (`ports.blockgen`, `ports.blockgrpc`) increments it, so it stays `0` on other nodes. |

Both `kind` series exist from start (2 series), so `rate()` reads `0` before the first refusal.

`retry` rises while the same-block hold-back is active: below `consensus.contract_value_rules_height`, and for every block while that height is `0` (the default; the sequencer then logs one WARN at start, `consensus.contract_value_rules_height is 0: the sequencer's same-block hold-back is active for every block`). The hold-back holds back a contract transaction that reads state an earlier transaction of the same block writes or calls code created earlier in the block, and every later transaction of its sender ([block-apply-halt.md](block-apply-halt.md)). There is no switch to turn it off: it keeps a block that would halt block apply on every node out of the proposal. Setting `contract_value_rules_height` fleet-wide ends it from that height.

```
# Transactions held back / refused per minute on the sequencer
sum by (kind) (rate(jmdn_sequencer_txs_refused_total[5m])) * 60
```

## JSON-RPC request metrics

| Metric | Type | Labels | Meaning | Updated |
|---|---|---|---|---|
| `jmdn_rpc_requests_total` | counter | `method`, `outcome` | Public JSON-RPC calls answered by the facade (`ports.facade` HTTP and `ports.ws` WebSocket). Each member of a batch is one call. `method` is one of the methods the facade dispatches (the `case` list of `Handlers.handle` in `gETH/Facade/rpc/handlers.go`, the same list as `knownRPCMethods` in `gETH/Facade/rpc/request_metrics.go`); any other name, unknown or misspelled, is `other`. `outcome` comes from the JSON-RPC error code of the answer: `ok` (no error), `reverted` (code `3`, an EVM revert), `client_error` (`-32700`, `-32600`, `-32601`, `-32602`, `-32001`, `-32005`), `server_error` (`-32603`), `error` (`-32000` and any other code: a service error such as a rejected transaction). | Once per call, in `Handlers.Handle`, next to the access log line; a call whose handler panicked is counted as `server_error` (the HTTP server answers it `-32603`). Not counted, as they never reach the dispatcher and write no access line: a request refused before dispatch (an unparsable body, an empty or too large batch, the rate limit), batch members left unrun at the batch deadline, and WebSocket `eth_subscribe` / `eth_unsubscribe`. In memory only. |
| `jmdn_rpc_request_duration_seconds` | histogram | `method` | Time the facade spent answering one call, same `method` values. | Once per call, beside the counter. |

Buckets (seconds): `0.001, 0.005, 0.01, 0.025, 0.1, 0.5, 1, 5`.

Series appear on first use, so a node that serves no RPC has none. At most 31 `method` values (30 methods and `other`): the counter has at most 31 × 5 = 155 series, the histogram 31 × 11 (8 buckets, `+Inf`, `_sum`, `_count`) = 341; in practice only the methods clients call appear.

```
# Calls per minute by method
sum by (method) (rate(jmdn_rpc_requests_total[5m])) * 60

# Share of calls that did not answer ok, by method
sum by (method) (rate(jmdn_rpc_requests_total{outcome!="ok"}[5m])) / sum by (method) (rate(jmdn_rpc_requests_total[5m]))

# p90 answer time by method
histogram_quantile(0.9, sum by (method, le) (rate(jmdn_rpc_request_duration_seconds_bucket[5m])))
```
