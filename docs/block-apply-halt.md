# Block-apply halt

A node stops applying blocks when its state holds part of a block it could not roll back. This page covers what causes that, how to see it, how to prevent it, and how to recover.

## What causes it

A block that fails during apply is rolled back to the state before the block. These failures leave the node unable to do that:

1. **A block fails after one of its contract transactions succeeded**, while applying a later transaction, committing a group, or because its state fingerprint does not match. Contract storage cannot be rolled back, so the node refuses to roll the block back. This also holds when the block is tried again and the transaction was completed by an earlier attempt or before a restart: the node keeps the hashes of the last 16 blocks that committed contract state (sync KV key `contract_state_blocks`).
2. **A rollback write fails** after the block's transaction markers were revoked.
3. **A commit fails part-way and the rollback cannot run** (its reads, the drop of the pending-apply record, or the marker revocation fail). Some of the commit's writes may have landed without a marker.

4. **The node's store diverged** (ThebeDB `ErrDiverged`): a KV commit failed after its SQL commit, so the store's canonical log and its SQL projection disagree, and ThebeDB refuses every later write. See "Store diverged" below.

5. **A recorded contract transaction could not be completed** for two minutes and at least three attempts (see "Not a halt either" below). The record is intact, so a validator does not need a rebuild: see "How to recover", step 4.

In each case, the node's state is neither the state before the block nor the state after it. Applying another block on top would build on state no other node has. So the node stops applying blocks, and its state must be rebuilt (cause 5 on a validator: completed by a restart).

Not a halt on a validator: when storing the block, or computing its fingerprint, fails after every transaction of a block with a successful contract transaction was applied, the node keeps the block applied and marked (its state is the complete post-block state) and returns an error. The block is completed when it arrives again.

Not a halt either: a crash, or a failed write, while a contract transaction is being saved. Everything the transaction writes (contract state, accounts, its marker, event logs, receipt) is first saved as one record in the node's store, under the fixed sync KV key `tx_apply_redo` (a large one is split over `tx_apply_redo_part:<n>`). The next block apply, or the next start, finishes the transaction from that record without executing the contract again. The record is emptied afterwards, so it does not grow with the chain. A start that cannot finish it logs `interrupted tx apply could not be completed; refusing to start` and exits. A binary that predates this record cannot read it and also refuses to start: start the newer binary once, so it finishes the record, before going back to an older one.

On the sequencer the same failure is completed or halted at once. The sequencer withholds a block it could not store, so the block never arrives again: it applies the same certified block up to three more times, which skips the marked transactions and stores it. It does the same after any other failure whose rollback left part of the block in its state. If that still fails, it halts with a reason that starts `producer: block N (...) is applied, wholly or partly, but could not be completed and stored`, and no new round starts on top of it.

**When the sequencer stops in the middle of a block** (a crash, a kill, a power cut), no peer has that block, and a different block proposed at its height would carry a state fingerprint that includes the lost one: every validator would reject it. So the sequencer saves each certified block before its first write, and if its state holds part of that block, its next start finishes that same block: it logs `This node stopped while it was applying a certified block it produced; finishing the same block`, then `Finished the block this node was applying when it stopped`. Peers get the block by catch-up. If its state holds none of the block, the start drops it (`This node stopped before applying the certified block it produced; dropping it, the height is proposed again`): storing it would give this node a block no other node has, while another block may have been certified at that height since. A rollback that completed but whose record could not be cleared is marked so, and the next start drops it too. This holds for plain transfers as well as contract transactions. At that start it can also:

- halt with `producer: this node stopped while it was rolling back block N (...)`, when the block had failed and the stop hit its rollback, so what is left of the block is unknown;
- halt with `producer: block N (...) is applied, wholly or partly, but could not be completed and stored`, when the block fails again;
- refuse to start with `the block this node was producing could not be read`, when the saved block is damaged.

In each of these, rebuild the sequencer as in "How to recover", step 3. The saved block uses fixed sync KV keys (`produced_block`, and `produced_block_part:<n>` in pieces of 512 KB) that the next block overwrites. It does not grow with the chain, but Badger removes overwritten pieces only when it compacts: with 2.66 MB proofs they took up to about 400 MB at a time.

The halt is recorded in the node's store (sync KV key `block_apply_halt`) and in a small halt file, so a restart does not lift it. The halt file (`storage.halt_file`; default `block-apply-halt` next to `thebe.kv_path`) is allocated at boot at a fixed size and overwritten in place, so the record lands even when the disk is full (Likely on ext4 and xfs; not guaranteed on copy-on-write filesystems). Either record is enough. If both writes fail, the node retries on every block; the status endpoint below shows whether it has succeeded. Recovery clears both.

## How to see it

- **Log line**, once, with the reason: `BLOCK APPLY HALTED — this node holds a partially applied block and must be resynced`.
- **Every later block** fails to apply with `block apply halted: state holds a partially applied block and must be resynced`.
- **On the sequencer**, consensus rounds are not started: `CONSENSUSERROR.HALTED: not proposing (...)`. Block production stops. The block that caused the halt also raises the existing "Failed to process block locally" alert.
- **Status endpoint**, on the facade port (`ports.facade`, 8545 by default) with the admin token (`security.admin_token`):

  ```
  curl -s -H "Authorization: Bearer $ADMIN_TOKEN" http://<node>:8545/consensus/apply-halt
  ```

  It returns `{"halted": true, "reason": "...", "recorded": true}`. `recorded: false` means the halt is not yet in the node's store (the store was failing when it happened); the node retries on every block, and until it succeeds a restart would lift the halt. Do not restart a halted node in that state.
- **Metric**, on the metrics port when it is enabled (no token, nothing written): `jmdn_block_apply_halted` is `1` while halted, `0` otherwise, and `jmdn_block_apply_halt_known` is `0` while the halt state is unknown (before the halt record is read at boot, or while it cannot be read, when every block is refused). Alert on `jmdn_block_apply_halted == 1`, and on `jmdn_block_apply_halt_known == 0` lasting longer than a node's boot ([metrics.md](metrics.md) has both rules).

The reason gives the block number, the block hash and the error that failed it.

## The most likely cause, and how to prevent it

While `consensus.evm_unstamped_account_revert_height` is `0` (the default), a contract transaction whose execution creates an account without a block-stamped identity fails its whole block. The reason then contains `has no block-carried ART identity`. If an earlier contract transaction in the same block succeeded, the node halts.

Setting the revert height makes that one transaction a status-0 revert instead: gas is charged, nothing else happens, and the block applies. It is a fleet-agreed consensus parameter:

- Set the same value on every node that applies blocks: the sequencer, validators, RPC nodes and exchange nodes.
- Choose a height the chain has not reached yet.
- Restart every node with the new value before the chain reaches that height.

A node still on the old value fails a block that contains such a transaction. If an earlier contract transaction in that block succeeded, it halts, and a restart does not lift that; otherwise it lags until it is restarted with the new value.

### Native value not conserved (a contract destroyed with itself as beneficiary)

The reason contains `contract fold: native value not conserved (delta sum=-N, recorded burn=0)`. A contract transaction destroyed a contract (`SELFDESTRUCT`) naming that contract itself as beneficiary, which removes its balance without crediting any account. While `consensus.contract_value_rules_height` is `0` (the default), settling that transaction's value fails and its whole block fails. If an earlier contract transaction in the same block succeeded, the node halts.

Setting `consensus.contract_value_rules_height` settles that value as removed (as on Ethereum before Cancun), and the block applies. It is fleet-agreed, with the same three rules as the revert height above: the same value on every node that applies blocks, a height not yet reached, and every node restarted with it before the chain reaches it.

Below the height, the sequencer keeps such a transaction out of its proposal. It simulates each contract transaction against the state before the block, so it also holds back, for a later block, any contract transaction that reads what an earlier transaction of the same block writes, calls code created earlier in the block, or comes from a sender with a transaction already held back (it is listed in `refused_txs` with `"retry": true`, and Ordo requeues it; the sequencer counts these in `jmdn_sequencer_txs_refused_total{kind="retry"}`, see [metrics.md](metrics.md)). This hold-back is active for every block while the height is `0`, the default, and the sequencer logs a WARN at start then. A block that still carries such a transaction, from a sequencer without that check, fails at apply on every node, and when an earlier contract transaction in it succeeded (such as the deployment) every node halts. On the apply side, only the height closes this case.

From the height, a contract transaction whose value cannot be settled for any other reason is applied as a status-0 revert instead of failing its block (gas charged, nonce bumped, nothing else). Each such revert is counted in `jmdn_contract_fold_reverts_total{reason}`:

- `value_not_conserved`: the execution created value, or removed more than it recorded. That is an accounting defect in the node, not something the sender did. It is also logged at ERROR (`Contract tx native value NOT CONSERVED`, with the block, the transaction, `delta_sum` and `recorded_burn`). Alert on any increase and report it with that log line.
- `insolvent`: an account would end with a negative balance, normally a sender that cannot pay its value plus gas.
- `other`: any other settlement failure.

Every node applies the same reverts, so the counter rises on every node at the same block.

### Other failures

Other failures after a successful contract transaction can still halt a node: a stale nonce, a storage error, a sender that cannot pay even the gas fee, and, below `contract_value_rules_height`, any failure to settle the transaction's value (value not conserved, or a sender that cannot pay its value plus gas). From that height a failure to settle the value reverts that one transaction instead (see above). Those that still halt need their own investigation.

### A full disk

A disk that fills up makes writes fail part-way through a block (the 2026-11-30 mainnet incident). The disk guard refuses to start a block while any watched volume has less than `storage.min_free_mb` free (default 2048 MiB):

- Nothing is written. The node falls behind and catches up once space is freed; it does not halt.
- Watched: the volumes where block data is written: `thebe.kv_path`, `thebe.cdc.log_path` and `thebe.cdc.dlq_path` when CDC is enabled, and `storage.watch_paths`. Add the Postgres data directory to `storage.watch_paths` if it is on another volume. The checkpoint floor file is not watched (it is tiny, and its default `/opt/jmdn` may sit on a small root disk).
- Log: `disk guard: refusing block apply until disk space is freed` (ERROR, repeated each minute while low), then `disk guard: free space recovered` (INFO). The boot log lists what is watched.
- Alerts: "Disk Guard: block apply refused, disk space low", repeated every 15 minutes while low, and "Disk Guard: disk space recovered", where `alerts:` is configured.
- On the sequencer, block production pauses: it does not start a consensus round while the guard trips (`CONSENSUSERROR.DISKLOW`), so the committee never certifies a block it would withhold. If the disk fills during a round, the guard in the apply path withholds the block and consensus retries the height.
- A duplicate of a block that is already applied is still answered "already applied"; the guard runs after that check.
- A watched path whose free space cannot be read (statfs fails) is skipped and logged once (WARN); if no watched path can be read, the guard lets blocks through. That is a deliberate choice: a measuring fault should not stop the node.
- The sequencer still completes a certified block it has already applied (the up-to-three re-applies above) even when the disk is low, because refusing that would halt it.
- `storage.min_free_mb: 0` disables the guard.

### Store diverged

ThebeDB latches the store when a KV commit fails after its SQL commit (a full disk caused it on 2026-11-30). From then on every write returns `ErrDiverged`, and the store must be rebuilt.

- **While running:** block apply, reconciliation and proposing refuse with the reason `the node's store diverged (KV log and SQL projection disagree) and must be rebuilt`, and block apply halts (recorded like any halt).
- **At start:** ThebeDB refuses a store that recorded the divergence, or whose SQL projection is ahead of its KV log. jmdn then logs `FATAL thebedb: the node's store diverged and must be rebuilt` and exits with code 65.
  - The systemd unit written by `Scripts/install_services.sh` has `RestartPreventExitStatus=65`, so systemd leaves the node stopped instead of restarting it every 10 s.
  - A unit installed before that change restarts it in a loop; every attempt refuses again, so nothing is written either way.
- **Do not roll back to an older binary.** A binary that predates this check opens the store and writes to it again. Rebuild the node (step 3 below).
- **The upgrade scripts follow this.** `Scripts/deploy.sh` on systemd and `Scripts/docker-deploy.sh` roll back a release that fails to start, except on exit 65 (or the "store diverged" line jmdn printed after the restart): then they stop the service or container, keep the new release, and exit 65 themselves. On launchd `deploy.sh` detects exit 65 the same way and never rolls back. On OpenRC and FreeBSD rc.d, which keep no jmdn output, it cannot see exit 65, so it never rolls back automatically: a failed start stops the service and prints how to check for this line first.
- **Docker:** Docker has no "do not restart on this exit code" policy, so a jmdn container with `restart: unless-stopped` restarts and exits 65 again in a loop until it is stopped. Nothing is written meanwhile (the store refuses every write), and `docker-deploy.sh` stops it.
- **Existing systemd installs:** a unit installed before v3.0.0-beta.4 lacks `RestartPreventExitStatus=65`. `sudo ./Scripts/install_services.sh --unit-only` rewrites only the unit from the checkout's template (it keeps the installed `User=` and, for a Docker-managed unit, its docker path, backs up the old unit as `jmdn.service.before-unit-only-<UTC time>`, shows the diff, reloads systemd and restarts nothing). It changes nothing if the new unit would start jmdn differently from yours (`ExecStart`, `User`, `WorkingDirectory`, `Environment`, ...); then add these two lines to your unit's `[Service]` section by hand and run `sudo systemctl daemon-reload`: `RestartPreventExitStatus=65`, and `TimeoutStopSec=30` (native) or `TimeoutStopSec=150` (Docker-managed unit). `deploy.sh` runs it before each restart.
- **Check before updating:** `./Scripts/install_services.sh --unit-only --check` (from the checkout you are upgrading to; root not needed) shows what `--unit-only` would do and changes nothing: no file written, no `daemon-reload`, no restart. It renders the new unit the same way (same mode and `User=` rules), prints the diff against your unit and exits `0` if your unit already matches, `10` if `--unit-only` would update it, or `6` if it would refuse because the start lines differ. With `6` it also prints the start-line diff and the lines to carry over into your unit by hand. For example, a unit with `After=network.target postgresql.service` and `Requires=postgresql.service` (no `redis.service`) gets `6`. Exit `7` means the service manager is not systemd, `1` any other error (such as no installed unit).

## How to recover

1. **Leave the halt in place.** Do not clear it to get the node going again: its state is wrong until it is rebuilt.
2. **Prevent a repeat first.** The transactions of the failed block may be proposed again, and on the old value they would halt the fleet again. Before the sequencer produces blocks again, activate fleet-wide:
   - the revert height (`consensus.evm_unstamped_account_revert_height`), if the reason contains `has no block-carried ART identity`;
   - `consensus.contract_value_rules_height`, if the reason contains `native value not conserved`.
3. **Rebuild the node's state.** Treat it like any node whose state diverged:
   - stop the node;
   - wipe its ThebeDB store (`thebe.kv_path`, which also holds the write outbox `outbox.db`, and its Postgres database in `thebe.sql_dsn`), along with its other storage directories;
   - remove the halt file too (`storage.halt_file`; by default `block-apply-halt` in the directory that holds `thebe.kv_path`, so `./storage/block-apply-halt` with the shipped `kv_path: ./storage/thebe-kv`; the boot log line `block-apply halt file ready` gives the exact path). It lives outside the store so a full disk cannot lose it, which also means the store wipe does not remove it. Left in place, the rebuilt node boots halted, and catch-up sync, which applies blocks, stays stopped. Move it aside rather than deleting it if you want to keep the reason;
   - sync it from a healthy node;
   - on macOS, if `deploy.sh` stopped it, re-enable the launchd job (`sudo launchctl load -w /Library/LaunchDaemons/com.jmdn.jmdn.plist`), or run `deploy.sh` again, which does it.

   The wipe and the halt file's removal together remove the halt record. The same applies to a restore from a snapshot. A sequencer can be rebuilt from a validator: the validators never applied the failed block.
4. **Cause 3 on a validator: a restart may be enough.** If the reason ends with `the rollback could not run (discard apply: ...)`, the pending-apply record could not be dropped: restart the node once its store is healthy. Boot recovery completes an interrupted apply whose record is still there, and logs `thebedb: completed tx apply interrupted by previous shutdown` with the transaction hash. If that hash is the one in the halt reason, the validator's state is consistent again: the failed block is certified, and when it arrives again the node applies the transactions after that one. Clear the halt (next step). If the line does not appear, or this is the sequencer (it will not see the withheld block again), rebuild as in step 3.
   The same applies to cause 5 (the reason starts with `a recorded contract transaction could not be completed`), on a validator: fix the store, restart, look for the same log line with the transaction hash in the reason, then clear the halt. On the sequencer (its reason starts with `producer: block N (...) is partly applied`) rebuild as in step 3: it holds part of a block no peer has, and nothing guarantees that the same block is proposed again.
5. **If the state was repaired another way**, first check that it matches a healthy node. With contracts enabled, the state fingerprint of the next certified block refuses a state that differs. Then lift the halt:

   ```
   curl -s -X POST -H "Authorization: Bearer $ADMIN_TOKEN" http://<node>:8545/consensus/apply-halt/clear
   ```

   The response, and a warning in the log, give the reason that was cleared.

If the sequencer's failed rounds left a height stuck at the vote-period cap, use the existing round-ledger recovery (`POST /consensus/round-ledger/clear`) after the rebuild.

## What the halt does not stop

The halt stops block apply, the storing of any block that was still applying when it happened, and, on the sequencer, starting consensus rounds. Catch-up sync applies blocks, so it is stopped too. Account sync, reconciliation, the write outbox and boot recovery keep writing: before the wipe in step 3 they write on top of the partial state, which is one more reason the wipe is needed; after it they help rebuild the node. Committee voting is not stopped either.
