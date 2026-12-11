# Metrics

jmdn serves Prometheus metrics on its metrics port. This page covers the endpoint and the node-status metrics, which give a node's state without asking the node anything.

## Endpoint

- **Address:** `binds.metrics:ports.metrics`. Defaults: bind `127.0.0.1`, port `0`, which means **disabled**. Enable it with `ports.metrics: 8081` in the config, `-metrics 8081`, or `JMDN_PORTS_METRICS=8081` (Docker: also set `JMDN_BINDS_METRICS` if the scraper is outside the container).
- **Path:** `GET /metrics`, and nothing else. The server uses its own mux, so the profiler's `/debug/pprof/*` is never on this port.
- **Auth:** none, plain HTTP. Keep it on `127.0.0.1` (or an internal network) and scrape it from the same host. See [PORTS.md](../PORTS.md), section 9.
- **Cost:** a scrape reads values held in memory. The node-status metrics below make no database query and no RPC call, and take no lock on the block-apply path. Scraping does not write an access log line.

```
curl -s http://127.0.0.1:8081/metrics | grep -E '^jmdn_(block_|build_info|node_is_sequencer)|^process_start_time_seconds'
```

The same registry also carries the standard Go runtime (`go_*`) and process (`process_*`) collectors (registered in `metrics/goroutines_metrics.go`).

## Node-status metrics

| Metric | Type | Labels | Meaning | Updated |
|---|---|---|---|---|
| `jmdn_block_height` | gauge | none | Highest block number this node has applied. It only rises within a process. | When a block apply succeeds (applied, stored and marked: the `Block processed successfully` path of `BlockProcessing`, which every live, catch-up and follow path goes through), and whenever the committed-tip marker `latest_block` advances (`DB_OPs.UpdateLatestBlockMonotonic`: also covers FastSync session end, DataSync batches and tip repair). Seeded once at boot from the stored tip (the `latest_block` marker or the applied anchor, whichever is higher: two sync-KV reads, no SQL). `0` until a block is known. |
| `jmdn_block_apply_duration_seconds` | histogram | `phase` | Wall time of successful block applies, per phase and in total. | Once per successful block apply, beside the `Block apply phases` log line. Failed or refused applies, and blocks skipped as already applied, are not observed. |
| `jmdn_block_apply_halted` | gauge | none | `1` while block apply is halted on this node (it holds a partially applied block and must be rebuilt, see [block-apply-halt.md](block-apply-halt.md)), `0` otherwise. Same state as `GET /consensus/apply-halt`. | On every halt transition: a halt, the halt record of an earlier run loaded at boot, and `POST /consensus/apply-halt/clear`. |
| `jmdn_build_info` | gauge (always `1`) | `version`, `commit`, `go_version` | The running build, as `jmdn --version` prints it. `version` is the git tag, else `dev-<commit>`, else `unknown`; `commit` is the git commit or `unknown`. | Set at start. |
| `jmdn_node_is_sequencer` | gauge | none | `1` if this node holds the registered sequencer sign key (it runs as the sequencer), `0` otherwise. | Read at scrape time (an in-memory flag). |

The process start time is `process_start_time_seconds` from the process collector; jmdn adds no metric of its own for it.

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

About 220 series per node for these metrics: the histogram is 10 `phase` values × 21 series (18 buckets, `+Inf`, `_sum`, `_count`) = 210, plus one each for the four gauges. None grows with peers, transactions or blocks.

### Example queries

```
# Blocks behind the highest node scraped
scalar(max(jmdn_block_height)) - jmdn_block_height

# Node not advancing
delta(jmdn_block_height[5m]) == 0

# p90 apply time, and which phase dominates
histogram_quantile(0.9, sum by (le) (rate(jmdn_block_apply_duration_seconds_bucket{phase="total"}[15m])))
sum by (phase) (rate(jmdn_block_apply_duration_seconds_sum{phase!="total"}[15m]))

# Halted
jmdn_block_apply_halted == 1
```
