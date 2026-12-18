# Metrics

jmdn serves Prometheus metrics on its metrics port. This page covers the endpoint, the node-status metrics, which give a node's state without asking the node anything, the sequencer's proposal-refusal counter, and the consensus round timing.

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

## Committee anchor choices (W2)

From `consensus.vote_rules_v2_from_height` or `consensus.locking_from_height`, whichever comes first, an anchor block carries either the committee snapshot of its timestamp's hour or the previous anchor's snapshot (when the seed node is down). Both leave the sequencer a choice, so both are counted:

| Metric | Type | Labels | Meaning | Updated |
|---|---|---|---|---|
| `jmdn_committee_anchor_recarried_total` | counter | none | Accepted anchor blocks that re-carried the previous snapshot. Two snapshots to pick from roughly doubles the sequencer's pick of committees (at 20 bad of 100: about 14% to 26% per height). | Each accepted anchor block (receive and sync paths). |
| `jmdn_committee_anchor_hour_edge_total` | counter | none | Accepted anchor blocks whose timestamp is less than `consensus.block_timestamp_max_future_seconds` (15 s) after an hour boundary: the timestamp, which the sequencer sets, also picked the hour. | Each accepted anchor block (receive and sync paths). |

Each is also logged (`committee anchor: accepted an anchor that used one of the sequencer's residual snapshot choices`, with `choice`, `height`, `timestamp`, `snapshot_epoch`). Two series per node.

```yaml
- alert: JmdnCommitteeAnchorChoiceUsed
  expr: increase(jmdn_committee_anchor_recarried_total[1h]) > 0 or increase(jmdn_committee_anchor_hour_edge_total[1h]) > 0
```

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

Every path in this build that advances the marker does so only after the block's apply and store succeeded: the live receive path, the sequencer's own commit, ThebeSync catch-up, legacy follow, and tip repair (which advances only over stored blocks whose transactions are all marked applied). The one marker writer that stores blocks without applying them, the retired FastSync DataSync writer (`DB_OPs/Nodeinfo/thebe_data_writer.go`), is not reachable: it runs only from the FastSync library's DataSync pull, which nothing in jmdn calls (FastsyncV2 is registered serve-only, on the sequencer with `fastsync.serve_legacy`). If a marker writer like it were ever used again, `jmdn_block_height` would follow the marker, which is still the tip the node's consensus uses, so a stalled value still means the node is not advancing.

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

## W2 growing committee

From `consensus.committee_growth_from_height` (fleet-agreed, 0 = off), the committee of period p has k(p) = min(N, max_validators + ⌊p/10⌋ × ⌈N/10⌉) members, N the eligible pool of the signed snapshot. Every quorum (certificate, PREPARE, COMMIT, TIMEOUT) is ⌈2k(p)/3⌉ of that committee. Normal blocks finish in periods 0–9 with 7 members; the committee grows only after failed periods (N = 100: 7, 17, 27, … 100; N = 15: 7, 9, 11, 13, 15). The sequencer recruits k(p) members for the round, and each committee member syncs with k(p) members. Below the activation height every round keeps max_validators.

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

## W2 committee seats and stall alerts

| Metric | Type | Labels | Meaning | Updated |
|---|---|---|---|---|
| `jmdn_committee_seats` | gauge | none | Committee size of the sequencer's current round: `max_validators` normally, k(p) after failed periods once `consensus.committee_growth_from_height` is reached. 0 on nodes that are not the sequencer. | At the start of each round on the sequencer. |

One series per node.

```yaml
- alert: JmdnHeightStalled           # urgent: no block for 5 minutes
  expr: changes(jmdn_block_height[5m]) == 0
  for: 5m
- alert: JmdnCommitteeGrowing        # rounds are failing: the committee grew past max_validators (7)
  expr: jmdn_committee_seats > 7
  for: 1m
- alert: JmdnEntropyLastResort       # an epoch seed came from the last-resort path
  expr: increase(jmdn_entropy_last_resort_total[1h]) > 0
```

`jmdn_entropy_last_resort_total` counts epochs finalised from the last-resort seed (`LastResortSeedForEpoch`), the path where the sequencer can choose which signers count. Each use also logs `entropy: epoch seed from the last-resort path` with `epoch` and `signers`.

At start a node refuses to run when `consensus.seed_v2_from_height` is set and `consensus.locking_from_height` differs from it, or `consensus.vote_rules_v2_from_height` or `consensus.period_cap_raise_from_height` is unset or above it. It also refuses `consensus.vote_rules_v2_from_height` with `consensus.flags.validator_voter_set` off. It warns when locking is on without seed v2, or when `consensus.committee_growth_from_height` is set to a different height.

## Consensus round timing

How long each step of a consensus round takes, so the fixed waits (the sequencer's 15 s wait, the members' CRDT sync window (20 s; 30 s before W3), the 45 s result read) can be measured before they are changed. Measurement only: nothing here changes how consensus behaves.

| Metric | Type | Labels | Meaning | Updated |
|---|---|---|---|---|
| `jmdn_consensus_step_seconds` | histogram | `step` | Sequencer: time from the vote trigger going out to each step of the round. `step="setup"` is from the round start (`Consensus.Start`) to the trigger going out. See [`step` values](#step-values). | Once per step per round, when the step happens. A round that fails early observes only the steps it reached. |
| `jmdn_consensus_round_seconds` | histogram | `outcome`, `reason` | Sequencer: the whole round, from its start to its end: certified, applied and broadcast (`outcome="certified"`, `reason="none"`), or given up (`outcome="failed"`). See [`reason` values](#reason-values). | Once per round, at its end. |
| `jmdn_consensus_vote_arrival_seconds` | histogram | none | Sequencer: time from the vote trigger going out until a validator's vote is stored in the sequencer's own vote set (`IngestValidatorVote`, either receive path). The first vote of each validator only. | Once per validator and round, while the round runs. Other nodes never observe it. |
| `jmdn_consensus_votes_at_wait_end` | histogram | none | Sequencer: distinct validators whose vote was stored when the fixed wait before result collection ended. | Once per round. |
| `jmdn_consensus_result_seconds` | histogram | `outcome` | Sequencer: time from asking a committee member for its result to the read returning. `ok`: a result was parsed. `refused`: the member answered without a usable result. `error`: the stream could not be opened, written or read. `timeout`: no answer within the 45 s read timeout. `cancelled`: the read was cancelled because the answers already collected passed the certificate check (`consensus.result_quorum_grace`). | Once per committee member and round. |
| `jmdn_locking_phase_seconds` | histogram | `phase`, `role` | Locking rule (`consensus.locking_from_height`). `role="sequencer"`: one phase's fan-out to the committee (`commit`, `timeout`, `body`). `role="member"`: handling one `prepare`, `commit` or `timeout` request, accepted or refused. `phase="other"` only for an unknown wire phase. | Once per fan-out, and once per request on a member. |
| `jmdn_locking_refusals_total` | counter | `phase`, `reason` | Committee member: locking requests refused. `reason` is the ledger's refusal (`conflict`, `timed_out`, `locked`, `unjustified`, `height_committed`, `ledger_unavailable`, `locked_above_period`) or a check before the ledger (`period_cap`, `not_locking_height`, `verifier_unavailable`, `bad_certificate`, `no_local_block`, `proposal_mismatch`, `sign_failed`, `fields_changed`: a re-proposal of the block the timeout certificate carries changed a consensus field other than the period), a check of the request itself (`no_sequencer_pin`: no known sequencer to accept it from; `not_sequencer`: it did not come from the sequencer; `wrong_rule`: its phase does not match the rule active at its height; `bad_request`: unknown phase), else `other`. | Once per refused request, including requests refused before any phase handling and `body` requests. A refused PREPARE is answered as an unsigned dissent and still counted. |
| `jmdn_consensus_period_changes_total` | counter | `via` | Sequencer: a height moved to a later period. `via="tc"`: with a timeout certificate (locking rule). `via="hint"`: on refusal hints after a failed round (below the locking height). | Once per period change. |
| `jmdn_crdt_sync_all_reported_seconds` | histogram | none | Committee member: time from opening the CRDT sync window until every committee member had reported. Without the early exit the window still stays open its full cap (`consensus.crdt_sync_max_wait`, 20 s); the gap between this and the cap is what closing it early saves. | Once per window in which every member reported. |
| `jmdn_crdt_sync_window_seconds` | histogram | `end` | Committee member: how long the CRDT sync window stayed open, `end="early"` (the early-exit rule held, `consensus.crdt_sync_early_exit`) or `end="cap"` (`consensus.crdt_sync_max_wait`). Observed only when `crdt_sync_vote_reshare` or `crdt_sync_early_exit` is on; otherwise the window is always the cap. | Once per window. |
| `jmdn_crdt_sync_reshares_total` | counter | `direction` | Committee member: vote re-share messages (`consensus.crdt_sync_vote_reshare`, and summary updates with `crdt_sync_early_exit`): `sent`, `received` (merged), `dropped` (the receive queue was full; the summaries then differ, so no window closes early on a lost re-share). | Per message. |
| `jmdn_crdt_sync_late_vote_seconds` | histogram | none | Committee member: time from opening the CRDT sync window for a block to a validator's vote for it arriving at this member directly, for votes that arrive after the window opened (re-shared copies from other members are not counted). Its p95 plus a margin is the value for `consensus.crdt_sync_voter_wait`. | Once per late vote. |
| `jmdn_crdt_sync_windows_total` | counter | `result` | Committee member: CRDT sync windows closed, `complete` (every member had reported) or `members_missing`. | Once per window, when it closes. |

All durations use the buckets of `jmdn_block_apply_duration_seconds` (0.001 s to 120 s). `jmdn_consensus_votes_at_wait_end` uses `0, 1, 2, 3, 4, 5, 7, 10, 13, 20, 31, 50, 100, 200, 500`. Every series exists from start, and no label takes a height, peer or block value.

### Round-timing settings (W3)

All local, all defaulting to today's behaviour except `crdt_sync_max_wait` (20 s, was 30 s) (`config/settings`, `jmdn_default.yaml`):

| Setting | Default | Effect |
|---|---|---|
| `consensus.vote_collection_wait` | `15s` | The most the sequencer waits between the vote trigger and asking for results. With `vote_collection_early` it moves on as soon as every expected vote has arrived; otherwise it goes ahead at this limit with the votes that came. |
| `consensus.vote_collection_early` | `true` | End the sequencer's wait as soon as a vote from every expected voter (the tally's voter set, without the sequencer) has arrived; `vote_collection_wait` stays the limit when a vote never comes. Logs `Vote wait ended early`. |
| `consensus.result_quorum_grace` | `0s` | `> 0`: the sequencer stops collecting results once the answers so far pass the round's own certificate check (the prepare certificate at locked heights), waits this grace, then cancels the open reads. Members whose read was cancelled are not classified by reputation (they were cut short, not absent). `0`: wait for every answer or its 45 s timeout. |
| `consensus.crdt_sync_vote_reshare` | `false` | Members re-publish changed vote CRDT keys every 200 ms and merge each other's re-shares. |
| `consensus.crdt_sync_early_exit` | `false` | Members close the sync window once every member reported, every voter's vote is in (or `crdt_sync_voter_wait` passed) and every member's vote summary matches, then `crdt_sync_grace`. A member without a summary (older node) never matches, so the window runs to the cap. |
| `consensus.crdt_sync_max_wait` | `20s` | Most a window stays open. Was a fixed 30 s before W3; this is the one default that changes behaviour. |
| `consensus.crdt_sync_final_exchange` | `1s` | With re-share on, at the cap: publish the full vote state once more and keep merging this long. |
| `consensus.crdt_sync_voter_wait` | `20s` | After this, missing voters count as absent for the early-exit rule. Set it from `jmdn_crdt_sync_late_vote_seconds` (p95 plus a margin). |
| `consensus.crdt_sync_grace` | `300ms` | Wait between the early-exit rule holding and the window closing. |

A committee member logs one `CRDT sync window closed` line per window when either switch is on: `stopped_early`, `elapsed`, `members_synced`, `votes_in`, `voter_wait_expired`, `summaries_match`, `deltas_sent`, `deltas_received`, `deltas_dropped`, `summary_hash`. A validator that refuses to vote because the block does not extend its tip logs `vote refused` with `reason` (`behind_tip`, `already_committed`, `parent_mismatch`), `height` and `local_tip`.

The apply itself is split into phases by `jmdn_block_apply_duration_seconds`; the round only marks `apply_start` and `apply_end`.

### `step` values

| `step` | Recorded when |
|---|---|
| `setup` | the vote trigger started going out (measured from the round start). Every other step, and vote arrival, is measured from this moment, so votes from fast voters that arrive while the trigger is still going to slow ones are counted |
| `trigger_sent` | the trigger send to every voter returned (the send waits for the slowest voter) |
| `wait_end` | the sequencer's fixed wait before collecting results ended |
| `first_result` | the first committee result with outcome `ok` arrived |
| `last_result` | every committee result read had returned |
| `commits_collected` | locked heights: the COMMIT round finished |
| `cert_verified` | the certificate / quorum check finished, whatever its result |
| `apply_start`, `apply_end` | the local apply of the certified block started, and returned successfully |
| `broadcast_end` | the block, or the rejection notice, had been broadcast |

### `reason` values

`setup_failed` (round setup failed before the trigger), `trigger_failed`, `collect_failed`, `shutdown`, `no_results` (no committee result), `no_prepare_certificate` (locked height: the PREPARE round formed no certificate), `invalid_signatures`, `committee_source_invalid`, `no_quorum` (valid results below 2f+1), `apply_failed` (certified, but the local apply failed).

### The `round timing` log line

The per-round detail is in one `round timing` log line on the sequencer, written when the round ends, instead of in labels: `height`, `period`, `block_hash`, `outcome`, `reason`, `total_ms`, one `<step>_ms` field per recorded step, `votes`, `votes_at_wait_end`, `vote_p50_ms`, `vote_p95_ms`, `vote_max_ms`, `vote_ms` (`peer:ms` per validator, in arrival order), `results_<outcome>` counts and `result_ms` (`peer:outcome:ms` per committee member). Join a round's steps on `height` and `period`. Rounds are found by block hash: below `consensus.header_binding_from_height` a retry at a new period keeps the block hash, and is timed as a new round with its own vote counts.

At start, the `Starting JMDN node` log line carries the build (`version`: tag, branch, commit), `avc_version`, the effective consensus flags (`consensus_flags`, the same line printed to stdout), the activation heights (including `period_cap_raise_from_height`), whether a sequencer pin is set (`sequencer_pinned`), and `max_validators`.

### Series count

986 series per node: the five labelled histograms have 10, 11, 5, 10 and 2 label sets, 21 series each (18 buckets, `+Inf`, `_sum`, `_count`): 798; the four unlabelled histograms 21 + 21 + 21 + 18 = 81; the counters 100 + 2 + 2 + 3 = 107.

```
# Median time from trigger to each step, last hour
histogram_quantile(0.5, sum by (step, le) (rate(jmdn_consensus_step_seconds_bucket[1h])))

# Failed rounds per hour, by reason
sum by (reason) (increase(jmdn_consensus_round_seconds_count{outcome="failed"}[1h]))

# p95 vote arrival after the trigger
histogram_quantile(0.95, sum by (le) (rate(jmdn_consensus_vote_arrival_seconds_bucket[1h])))
```

## W2 vote rules

From `consensus.vote_rules_v2_from_height` (fleet-agreed, 0 = off), a committee member accepts a block only when YES votes reach ⌈2N/3⌉ of the whole eligible pool N (the fleet-agreed voter set, not the votes that arrived), rejects only when NO votes reach ⌈2N/3⌉, and otherwise makes no decision, so the round fails. A validator with YES votes for two different blocks at the same height and period is excluded from every count; both signed votes are logged (`Double vote: YES for two different blocks…`, with both signatures). Votes for different blocks at different periods both count.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `jmdn_vote_decisions_total` | counter | `decision` | Committee member decisions under the 2/3 rule: `accept`, `reject`, `none` (no 2/3 either way). |
| `jmdn_vote_double_votes_total` | counter | none | Validators excluded for YES votes on two different blocks at one (height, period). |

Each decision also logs `Vote decision (2/3 of pool)` with `yes`, `no`, `need` and `pool`.
