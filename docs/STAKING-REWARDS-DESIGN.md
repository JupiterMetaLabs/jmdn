# Buddy Staking Rewards — Architecture & Implementation Plan

**Goal:** reward buddy nodes that participate in consensus by splitting each block's
coinbase gas share to their operator wallet address, proportional to the wallet's
on-chain balance ("stake"), with a baseline floor so a zero-balance participant
still earns. Penalising stays reputation-based (already implemented). Operators
declare a wallet address in `jmdn.yaml`; the binding is immutable (like peer_id
/ alias). One address may back many nodes; a node cannot change its address.

## What already exists (cross-checked — this is mostly wiring, not new build)

- **Deterministic fee split:** `config.SplitFee(gasFee, coinbase, recipients []FeeRecipient{Addr, Weight})` (`config/gasfee.go`) splits the coinbase share by integer weight, exact-wei, canonical order. It is the SINGLE source of truth, already called on the live apply path (`messaging/BlockProcessing/Processing.go:1500`) AND catch-up reconciliation (`DB_OPs/account_recon.go:118`). **No change needed.**
- **Block field:** `ZKBlock.FeeRecipients []FeeRecipient` (`config/ZKBlock.go:69`) is plumbed end-to-end. The sequencer populates it (`Block/consensus_fields.go`, through `messaging.ProposalFeeRecipients`) for blocks at or above `consensus.reward_split_from_height`; below that height, and always while it is `0` (the default), it stays empty (→ single coinbase credit).
- **Buddy participation per block:** `CertSigner{PeerID, PubKey, Signature}`. Block N rewards the buddies that certified block **N-1**: the YES signers of block N-1's **stored** committee certificate (`messaging.PrevBlockCertSigners`), not a signer list carried in block N. From `consensus.compact_certificate_from_height`, in anchored selection periods, only signers whose signatures verify against the anchored pool count (`strictRewardSigners`), whichever form the certificate is stored in.
- **Reward-address reporting:** `GetBlocksByRewardAddress` + SQL index already exist (`DB_OPs/thebegateway/reader.go:622`) — the schema anticipated per-block reward addresses.
- **Penalising:** `internal/reputation` (Event/Delta/ClassifyRound/DecayScore → `SelectionWeight` → seed `peer.Weights` → committee selection). Faults lower selection weight → dropped from committee. **Keep as-is; no slashing.**
- **Committee identity source:** the seed-authority-signed `CommitteeSnapshot` (peer_id → bls_pub), verified externally. This is where the reward-address binding rides (see seedNode changes).

## What is new
1. A wallet/reward address bound to each node (config + seed, immutable).
2. An authenticated buddy `peer_id → reward_address` map (extend the committee snapshot).
3. A deterministic weight = f(reward-address balance at parent state) with a floor.
4. Sequencer populates `block.FeeRecipients`; every node **validates** it.

---

## Design

### 1. Address binding (config + seed, immutable)
- `jmdn.yaml`: `consensus.reward_address: "0x…"` (a 20-byte hex address). Validated with `common.IsHexAddress` at boot; empty = node does not claim rewards (still participates, just no fee weight).
- Registration: the node sends its `reward_address` to the seed at registration/heartbeat, signed by its identity key (reuse the existing signed peer-record path — the identity signature already covers the payload). The seed stores it and **rejects any later change** to a different address (first-write-wins, exactly like alias/bls_pub uniqueness in `enforceCommitteeKeyBinding`). One address MAY map to many peer_ids; a peer_id maps to exactly one address forever.
- The seed includes `reward_address` in each `CommitteeSnapshotEntry` and re-signs the snapshot (the snapshot is already committee-authenticated) — so the mapping is external, authenticated, and fleet-agreed.

### 2. Reward-map resolution (jmdn, read side)
- Extend jmdn's committee-snapshot mirror (`seednode/committee/contracts.go` `CommitteeEntry`) with `RewardAddress` and include it in the canonical bytes (byte-exact with the seed). Add `RewardAddrByPeer() map[string]common.Address` (like `BLSPubByPeer`).
- The eligibility/committee source already resolves the authenticated snapshot; expose the peer→reward-address map from it.

### 3. Weight = deterministic balance snapshot at PARENT state (the hot spot)
- For block N, the weight of each rewarded buddy is derived from its reward address's **balance as of block N-1's committed post-state** — the parent tip every node already has after applying N-1. This is deterministic and non-circular (N-1's post-state is fixed before N is built). **Never** read balances at "wall-clock consensus start" — that is non-deterministic across nodes and forks.
- `FeeRecipient.Weight` is `uint64`; balances are wei (`big.Int`). Scale deterministically, fleet-uniform:
  `weight_i = BaselineWeight + min(WeightCap, balance_i_wei / WeightScaleWei)`
  with constants (e.g. `BaselineWeight=1`, `WeightScaleWei=1e18` i.e. per whole JMDN, `WeightCap` chosen to bound uint64 and whale dominance). `BaselineWeight ≥ 1` guarantees a **zero-balance participant still earns** a share. All three are consensus constants in `config/` (identical network-wide; changing them is a coordinated fork).
- Balance reads on this path MUST be fail-closed (reuse the EVM-A16 sticky-DBError pattern just landed): a read error aborts block build/validation, never silently yields 0.

### 4. Sequencer block build (populate FeeRecipients)
When building block N (sequencer only, from `consensus.reward_split_from_height`, default 0 = off; below that height N carries no split):
1. Take the YES signers of block N-1's stored committee certificate (`PrevBlockCertSigners`, filtered by the verified-signer rule from `compact_certificate_from_height`; see "Reward coverage" below). The build refuses to run unless this node's committed tip is N-1, so the certificate and the balances it reads are those of N-1.
2. Resolve each signer's `reward_address` from the authenticated snapshot. **The address is OPTIONAL: a signer with no bound address is simply OMITTED from `FeeRecipients`.** Its share is therefore redistributed among the signers that DO have an address (this is native `SplitFee` behavior — it splits the coinbase share across whatever recipients are present, by weight). If NO signer in the block has a bound address, `FeeRecipients` stays empty → single coinbase credit (historical fallback).
3. Read each address-having signer's reward-address balance at the parent (N-1) committed state; compute `weight_i` per §3.
4. Aggregate by address (one address backing several signers sums their weights), sort canonically, set `block.FeeRecipients` = the address-having subset only.

### 5. Validation on receive (consensus-safe — non-forgeable)
Every node, on the block-validation path (after the certificate check in `messaging/blockPropagation.go`, and on catch-up sync in `messaging/synced_block_validation.go`), **recomputes the expected `FeeRecipients`** from `(YES signers of block N-1's stored certificate (PrevBlockCertSigners, same verified-signer rule), the anchored reward-address map of N-1's selection period, parent-state balances, the §3 constants)` and rejects the block if it does not match the sequencer's `FeeRecipients` (fail-closed). This closes the redirect attack: a sequencer that points fees at itself, pays anyone outside the certificate's signers or changes a weight is rejected. Two limits remain. First, the signer input is the certificate **as stored on each node**, which no hash covers: a node holding a different quorum-valid certificate for N-1 (for example one a sync peer served) derives a different split and refuses an honest block N. Second, the sequencer chooses which quorum-sized subset of the YES signers goes into N-1's certificate (it keeps the votes that arrived in time), so it can leave up to n minus quorum YES voters unpaid for a block. Both are listed under "Open before activation"; the first is why activation is refused today.

### 6b. Sync consistency — persist the FROZEN split (CONSENSUS-CRITICAL, R6)
The weight is balance-derived, but a syncing node must NEVER recompute it from
current (tip) balances — a reward address's balance changes over time (including
from the rewards themselves), so recomputing against the tip diverges. The split
is therefore FROZEN into the block: `FeeRecipients` carries `(address, weight)`,
and every apply path (live gossip AND ThebeSync catch-up) applies it verbatim via
`SplitFee`. Sync does run the R5 check on blocks at or above
`reward_split_from_height` (`FinalizeSyncedBlockChecks`), against the committed
state when the check runs. That is N-1's state, the same state a live node
checked against, unless a live apply of block N runs at the same time; then the
check reads moving balances, fails closed, and the sync apply of N fails with it
(see "Catch-up threading" below).

For that to hold, the carried `FeeRecipients` MUST survive storage:
`DB_OPs/backend/block.go` `toBlockRecord` persists it to `extra_data.fee_recipients`
(JSON), and `DB_OPs/thebe_conversions.go` `blockRecordToZKBlock` rehydrates it —
exactly like `account_nonces`/`committee_certificate`. Without this, a
stored/served block returns empty `FeeRecipients` and a node syncing from it (or
restarting) applies NO fee credits → balances diverge from live-applied nodes.
(Done in R6.) Sync-path tamper protection: from
`consensus.header_binding_from_height` `FeeRecipients` is in the `ConsensusHash`
preimage the committee signs (`Security/consensus_fields_hash.go`), checked on
sync by `checkConsensusBinding`, and from `reward_split_from_height` the split is
also recomputed (R5); the P2.5 `StateFingerprint` catches a tampered split after
apply.

### 6. Distribution + persistence + reporting (existing)
- Distribution: unchanged — `SplitFee` on apply (`Processing.go:1500`) and recon (`account_recon.go:118`) consume `block.FeeRecipients`. Crediting a zero-balance address works (merge_account creates/updates), satisfying "0 JMDN still gets reward."
- Persistence: ensure `FeeRecipients` is persisted with the block (it's a `ZKBlock` field → `toBlockRecord`; confirm it lands in a column/ExtraData that `GetBlocksByRewardAddress` reads). The reporting query already exists.

### 7. Penalising (unchanged)
Keep `internal/reputation`: faults → lower reputation → lower `SelectionWeight` → dropped from committee. A buddy that is eligible but does NOT sign simply is not a `CertSigner` in the block, so it earns nothing that block (reward-by-participation) — a natural, fund-safe penalty with no new mechanism.

---

## Determinism & security invariants (must hold or the chain forks / fees are stealable)
1. Balance snapshot = parent (N-1) committed post-state, never wall-clock. (§3)
2. Weight scaling constants are fleet-uniform. (§3)
3. Reward-address map comes only from the authenticated, seed-signed snapshot. (§2)
4. `FeeRecipients` is recomputed and validated on receive; mismatch = reject. (§5)
5. Balance reads on this path are fail-closed. (§3)
6. Aggregation + ordering are canonical (address-sorted), matching `SplitFee`.

## Config (jmdn)
```yaml
consensus:
  reward_address: "0x…"         # this node's operator wallet (immutable once registered)
  reward_split_from_height: 0   # first block that carries the split; 0 = off (default, and the only value accepted today)
```
`reward_split_from_height` is a fleet-agreed activation height: every node that
applies blocks carries the same value, set before the chain reaches it, and it
never changes once reached. Below it a block must carry an empty split; from it
the sequencer builds the split and every node recomputes and checks it on
receive and on sync.

**Activation is not available in this release.** A node refuses to start with
any non-zero value, from the YAML or from
`JMDN_CONSENSUS_REWARD_SPLIT_FROM_HEIGHT` (`messaging.ValidateRewardSplitConfig`),
and the height every path reads stays 0 whatever the configuration says
(`rewardSplitActivationAvailable` in `messaging/reward_split_wiring.go`). See
"Open before activation". Once activation is available, a node will also refuse
to start when the height is set and any of these is missing
(`validateRewardSplitPreconditions`): block linkage enforced
(`consensus.flags.enforce_block_linkage`), header binding active at or below
it, the selection period of the block before it chain-anchored, compact
certificates active at or below that block, committee v2 and thebe. The old
boolean `reward_split_enabled` (env `JMDN_CONSENSUS_REWARD_SPLIT_ENABLED`) was
removed: a node with either still set to true refuses to start, because a
switch that applies to every height cannot be turned on safely on a running
chain (nodes in different states reject each other's blocks, and history built
with an empty split would be re-checked against addresses bound later). Set to
false, or to an empty variable, it is ignored with a warning: off is what this
release does.
Constants (`config/`, consensus-critical, network-uniform): `BaselineWeight`, `WeightScaleWei`, `WeightCap`.

## Phased tasks (jmdn)
- **R1 — config + binding:** `reward_address` config + `IsHexAddress` validation; send it in the signed peer registration/heartbeat to the seed.
- **R2 — snapshot mirror:** extend `CommitteeEntry`/canonical bytes with `RewardAddress`; `RewardAddrByPeer()`. (Byte-exact with seed — coordinate via the interop vector.)
- **R3 — weight fn:** `config` constants + `StakeWeight(balanceWei) uint64` (baseline+scaled+cap), pure & tested.
- **R4 — populate (sequencer):** build `FeeRecipients` from cert signers + parent-state balances, from `reward_split_from_height`. Fail-closed balance reads.
- **R5 — validate (all nodes):** recompute expected `FeeRecipients` on receive; reject mismatch.
- **R6 — persist/report:** confirm `FeeRecipients` persists and `GetBlocksByRewardAddress` returns them; add an explorer/RPC read if wanted.
- **R7 — tests:** deterministic weight vector; validation reject on tampered recipients; zero-balance earns baseline; recon == apply parity.

## seedNode changes (summary — full handover is a separate doc)
- Store `reward_address` per peer; immutable (first-write-wins, reject changes), like alias/bls_pub.
- Add `reward_address` to `CommitteeSnapshotEntry` + canonical committee bytes; re-sign.
- Registration validation: address format; identity signature already covers it.
- Bump the committee-snapshot version if the canonical bytes change (coordinate with jmdn's mirror + a fresh interop vector).

## Open before activation
Any non-zero `reward_split_from_height` is refused at boot until all of these
are done, each as its own reviewed change:
- **Bind the paid signer set into consensus.** The split pays the YES signers of
  block N-1's certificate as stored on each node. `CommitteeCertificate` is in
  neither `BlockHash` nor `ConsensusHash` (`config/ZKBlock.go`), catch-up sync
  stores whatever certificate a peer serves once it reaches quorum, and every
  node receives the individual YES signatures, so any peer can build another
  quorum-valid subset (full list or compact). A node holding a different
  certificate for N-1 derives a different split: it refuses the honest block N
  on sync and on live receive and stays at N-1. If that node is the sequencer
  (after a restart catch-up or a standby takeover), its own split differs from
  the fleet's and the chain halts (next item). Options: block N carries N-1's
  compact signer set (bitmap over N-1's anchored pool plus aggregate
  signature) in its `ConsensusHash` preimage and every node pays from that
  verified field, requiring the signers to be seated in N-1's committee and to
  reach quorum; or pay N-1's seated committee instead of its signers. The
  choice also decides the sequencer's discretion over which YES signers are
  paid (it chooses which quorum-sized subset the certificate holds).
- **A certified wrong split must not be committed on the sequencer.** The
  committee signs the split without checking it, and the sequencer's own commit
  (`ProcessBlockLocally`, `messaging/broadcast.go`) verifies only the
  certificate before it applies and stores the block. A certified block whose
  split the fleet rejects is therefore committed on the sequencer and refused by
  every other node: the chain halts, and recovery needs an operator rollback on
  the sequencer (at a locked height the locking rule re-proposes the same
  block). A voter-side check of the split from the height, or a recompute in
  `ProcessBlockLocally` before apply, is required.
- **Turn the gate off in the same change.** Activation is a code change, not a
  configuration change: the PR that completes the items above sets
  `rewardSplitActivationAvailable` (`messaging/reward_split_wiring.go`), which
  makes `ValidateRewardSplitConfig` check the activation preconditions
  (`validateRewardSplitPreconditions`) instead of refusing every height, and
  lets the configured height reach the build, receive and sync paths. Until
  then those paths always read 0.

## Enablement preconditions (enforced once activation is available / to verify before choosing the height)
- **Block linkage.** The live recompute reads block N-1's stored certificate and
  the state after it, which holds only when linkage admits block N on top of
  N-1. The activation preconditions require
  `consensus.flags.enforce_block_linkage` (`JMDN_ENFORCE_BLOCK_LINKAGE`).
- **Hash binding and recompute (D-40).** From `consensus.header_binding_from_height`
  `FeeRecipients` is in the `ConsensusHash` preimage the committee signs, and the
  activation preconditions require `reward_split_from_height` at or above that height. From
  `reward_split_from_height` R5 (`checkFeeRecipients`) recomputes the split from
  the STORED parent block's certifiers and rejects a mismatch on the gossip
  receive path and on catch-up sync. The former `JMDN_M2B_HASH` boot gate
  checked nothing and was removed.
- **The committee signs the split without checking it.** No check runs on the
  vote path, so a wrong split can still be certified. Every other node then
  rejects the block at admission, but the sequencer has already committed it
  (`ProcessBlockLocally` does not recompute the split): its state diverges,
  the chain halts, and the sequencer needs an operator rollback. A voter-side
  check or a recompute in `ProcessBlockLocally` is required before activation
  (see "Open before activation").
- **Reward coverage follows the parent block's persisted certificate.** The
  signer source is `PrevBlockCertSigners` (the stored parent's
  `CommitteeCertificate`), which exists on every certified block — not
  `block.PrevAggCert`, which is populated only on fold-window blocks. From
  `compact_certificate_from_height`, in anchored periods, only signers verified
  against the anchored pool are paid (`strictRewardSigners`); the activation
  preconditions require the block before `reward_split_from_height` to be at or
  above that height. The stored certificate itself is not consensus-bound (see
  "Open before activation"). A node that cannot read that pool (anchor record missing, or a read
  error) refuses the split instead of paying signers it has not checked: the
  sequencer refuses the proposal, live receive rejects the block
  (`feerecipients_prevcert`) and catch-up sync stops at it, naming the cause.
  Rewards therefore accrue on every certified block; a cert-less
  (legacy-prefix) or genesis parent yields an empty split (single coinbase
  credit).
- **Catch-up threading:** ThebeSync catch-up routes through the same
  `ProcessBlockTransactionsAndStore` → `SplitFee` as live apply, crediting the
  `FeeRecipients` carried by the synced block, so a synced node ends with the
  same balances as one that applied the block live. The recompute reads the
  committed state when it runs: block N-1's, unless an apply of N on the live
  path runs at the same time, in which case the check and the sync apply of
  the block fail (fail closed). On the live path a mismatch while any apply of
  N ran, or after the tip moved, is refused as a local fault and not blamed on
  the sender (`checkReceivedFeeRecipients`). It runs the same
  per-height rule as the receive path: an empty split below
  `reward_split_from_height` (no recompute, so history is never re-checked
  against addresses bound later) and `checkFeeRecipients` from it. Confirm on a
  devnet catch-up across the height before setting it on mainnet.
- **Reward addresses come from the chain.** The activation preconditions
  require the selection period of the block before `reward_split_from_height` to be
  chain-anchored, so every split block reads its reward map from an anchored
  snapshot (`AnchoredRewardAddressesForHeight`), identical on every node
  whenever it applies the block. An address bound at the seed reaches the split
  only once an anchor block carries it, and then for the selection period that
  anchor defines (the next one).

## Risks / open items
- **Canonical-bytes change is a coordinated wire change** (jmdn mirror + seed must match byte-for-byte, and the committee snapshot signature covers the new field). Version-bump + interop vector required.
- **Whale dominance / fairness:** balance-proportional weight favors rich addresses; `WeightCap` + `BaselineWeight` bound it. Revisit if undesired.
- **No-address signers (DECIDED):** the address is optional. A signer with no bound address is omitted from `FeeRecipients`; its share redistributes among the address-having signers (native `SplitFee`). If none have an address, the coinbase gets the whole share. This is deterministic and validated like any other recipient set. A no-address node still participates in consensus and is still subject to reputation-based selection penalties — it just has no fee economics.
- **Balance snapshot cost:** N balance reads per block on build + validate; cache the parent-state reads.
- **Not slashing:** economic penalty is only forgone reward + reputation-driven ejection; no stake is at risk. Acceptable per decision; note for security posture.
