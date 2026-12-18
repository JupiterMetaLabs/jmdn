# Block finality

**Status:** phases 1–2 merged (#295). Phase 3 (the locking rule) is implemented and wired (sequencer, buddy vote-result handler, certificate verifiers), off by default (`consensus.locking_from_height: 0`). Devnet tests (§4.4) and the activation height are still to do.
**Code:** jmdn `main` (first written against `38bd828d` on the `v3base` branch, which has since been retired).

## 1. What a certificate guarantees today

A certificate proves that 2f+1 members of the committee seated for a block's (height, period) signed that exact block. It is the list of block-bound result signatures, or their compact aggregate (`messaging/cert_compact.go`).

That one block at a height is certified relies on more than the members today:
- **Members' signing ledger** (`internal/roundlock/roundlock.go`) enforces two rules per height:
  - R1: one block per (height, period);
  - R2: never a lower period.
- **Nothing else constrains a later period** of the same height. A period change is decided by the sequencer (`messaging/proposer_period.go`), with no evidence that the earlier period failed.
- **So uniqueness also rests on the pinned sequencer following the protocol.**

Phase 3 (§4) makes it rest on the committee alone.

## 2. What "finalized" promises (phases 1–2)

`eth_getBlockByNumber("finalized")`, `eth_getLogs` with `toBlock: "finalized"`, and the same for `"safe"`, return the **highest block H on this node** for which:
1. H's stored certificate verifies **strictly** (`messaging.VerifyFinalityCertificate`):
   - against the committee seated for H's (height, period) from the **chain-anchored** pool;
   - with 2f+1 over that committee;
   - with no trusted-sequencer relaxation and no legacy or pool-wide fallback.
2. The stored block at H+1 also verifies strictly and has `PrevHash == H.BlockHash`.

If no such block is within 64 blocks of the tip, the call is an **error**, never the head. A finalized answer is cached per tip and a verified certificate per (height, BlockHash), so polling costs one computation per new block. A "nothing finalized" answer is reused for at most a second, so a committee source or anchor that becomes available is picked up without waiting for a new block. If the committee period is not anchored, nothing is finalized. The answer fails closed.

**What it does not promise, until phase 3 ships:** that no other certified block exists at H. Until then, uniqueness also rests on the sequencer (§1). A certified child does not change that, because committee members sign a child of whichever block reached them first.

So, until phase 3, `finalized` is not protection against a sequencer that deviates from the protocol. It does protect against everything else this node can check: uncertified blocks, unanchored committees, a broken parent link, and logs of blocks that were never stored.

`jmdt_getCertifiedBlock(height)` returns everything needed to check H independently:
- BlockHash, ConsensusHash, PrevHash, height, period and slot;
- the selection period, entropy epoch and seated committee (peer IDs and BLS keys);
- the exact vote message the +1 signatures sign;
- the stored certificate and its signers;
- the verification outcome and the `finalized` flag.

## 3. Logs and receipts (phase 1)

- **The problem:** logs are indexed and fanned out during apply (`contract_apply.go:384`), before the block is stored. A rollback doesn't remove them.
- **`eth_getLogs`:** now returns a log only if the block stored at its height has the log's BlockHash. If the block can't be read, the query fails.
- **`eth_subscribe("logs")`:** holds a log until its block is stored (up to 10 s), and drops it if a different block, or no block, ends up stored there.
- **Receipts were already safe.** `eth_getTransactionReceipt` resolves through the stored transaction row, which exists only once its block is stored. A contract receipt row has a foreign key to `blocks`, so it can't land without its block.

## 4. Phase 3: the locking rule (implemented, off by default)

### 4.1 Why the simple timeout certificate is not enough

The rule removed in #196 was modelled as "Fix B" in the one-height TLA+ model:
- a member signs "timed out at p" only if it signed nothing at p;
- period p+1 needs 2f+1 such timeouts.

It is safe (runs E and D2), but **it can stall a height for good.** With 7 seats, Q = 5 and one silent Byzantine member, three honest members signing A and three timing out leaves both quorums out of reach. A member that has signed can never time out, and one that has timed out can never sign.

Letting members that signed also time out, reporting what they signed, doesn't work with single signatures. A Byzantine reporter can claim a competing value at the same period, and nothing in the timeout set shows which value could have been certified.

### 4.2 The rule: two phases, with a prepare certificate as the lock

This is PBFT / Tendermint locking with quorum certificates, adapted to a committee that changes per period. C[p] is the committee seated for (h, p), and Q = 2f+1 of |C[p]| = 3f+1.

1. **PREPARE.** The sequencer proposes X at (h, p). Each member of C[p] that accepts it signs `PREPARE(h, p, X)`, subject to rule 4. Q prepares make **PQC(h, p, X)**.
2. **COMMIT.** The sequencer sends PQC(h, p, X) to C[p]. A member that verifies it **locks on (p, X)**, persists the lock (consensus lock store, `locking:` prefix) before signing, and signs `COMMIT(h, p, X)`. Q commits are the **block certificate**, the same object followers verify today but in a new commit domain.
3. **TIMEOUT.** A member of C[p] signs `TIMEOUT(h, p, highPQC)` at period 0 at any time, and at p > 0 **only after it holds a verified TC(h, p−1)**. highPQC is the higher of its own lock and that TC's highPQC, or none. Q timeouts make **TC(h, p)**, and highPQC(TC) is the highest PQC among them. After timing out at p, a member signs nothing more at p.
   - *Why the TC(p−1) requirement:* without it, a sequencer can skip a period. It asks members of C[p] who never saw period p−1's lock for TIMEOUT at p, gets a TC(p) with no PQC, and then proposes another block at p+1. Committees change per period, so that TC need not meet the committers of p−1. The TLA+ model `JMDNLocking.tla` (shared separately) found this with one Byzantine member: counterexample L0. With the requirement, every TC after a commit carries that commit's PQC forward (HotStuff's highQC rule).
4. **New period.** Periods start at 0. A proposal at (h, p' > 0) must carry TC(h, p'−1).
   - If highPQC(TC) = PQC(h, q, X), the proposal must be X.
   - With no PQC in the TC, it may be any block.
   - A member of C[p'] signs PREPARE(h, p', Y) only if the TC verifies against C[p'−1], the value rule holds, and either it holds no lock at h, or its lock is (q, Y), or the TC's highPQC is from a period above its lock.

**Safety, with f = ⌊(|C[p]|−1)/3⌋ Byzantine members per committee.** Suppose X is certified at (h, p).
- Q members of C[p] committed, so at least f+1 honest members of C[p] hold PQC(h, p, X) and are locked on it.
- Two PQCs at the same (h, p) for different values are impossible: two Q-sets in C[p] share at least f+1 members, at least one of them honest, and an honest member prepares one value per round (R1).
- Any TC(h, p) is Q members of C[p], so it shares at least f+1 members with the committers, at least one of them honest, whose highPQC is at period p or higher. So highPQC(TC(h, p)) is PQC(h, p, X), the only PQC at p.
- The proposal at p+1 must therefore be X, and the same holds by induction for every later period.
- Members of C[p+1] that were never in C[p] are bound because they **verify the TC against C[p]** before preparing or timing out, and report its highPQC when they time out. The lock lives in the chain of timeout certificates, not only in members' memory, which is what makes it work across committee rotation.
- **Model check (2026-11-30, `JMDNLocking.tla`):** pool of 5, committees of 4 with different seats per period, 3 periods, a Byzantine sequencer plus one Byzantine member in every committee. Exhaustive for every run with up to 10 honest signatures: no two blocks certified (1,302,023 states). The rule without the TC(p−1) requirement fails within the same bound. An unbounded search reached 61.7 M states without a violation but did not finish. A machine-checked proof is still to do.

**Liveness.** With 2f+1 honest, responsive members per committee after GST, every period either commits or produces a TC. Timeouts carry no "signed nothing" precondition, so the §4.1 deadlock can't occur. The cost is one extra round-trip per block (prepare → commit).

### 4.3 Wire changes and upgrade plan

**Upgrade: a flag day at an activation height, not a rolling upgrade.** A certificate is valid only if the committee signs the same commit domain and every voter applies the same lock rule. During a rolling upgrade, old members would keep signing under R1/R2 alone, and the guarantee needs every honest member. The activation height `consensus.locking_from_height` is fleet-agreed, set in yaml, and follows the existing `header_binding_from_height` pattern. Below it the current protocol runs unchanged. From it:

| Item | Change |
|---|---|
| Vote-result stream (`config.SubmitMessageProtocol`) | Unchanged protocol ID. At a locked height every request carries `phase`: `prepare` (the vote-result flow, with `tc` = TC(h, p−1) for p > 0), `commit` (with `pqc`), `timeout` (with `period` and, for p > 0, `tc`), or `body` (returns the member's copy of a proposal, for a sequencer that must propose a locked block it does not hold). A request without `phase` is refused at a locked height and a phased one below it. |
| Answers | The usual result envelope plus `phase`; `commit` returns the COMMIT signature in `bls`, `timeout` returns the signed timeout in `timeout`, `body` returns the block in `block`. |
| BLS signing domains | New `zkprepare:v4` and `zkcommit:v4` messages next to `zkvote:v3`. The certificate verifier selects the domain by height. |
| Ledger store | Lock record (period, block, PQC) per height in the durable consensus lock store, under its own `locking:` prefix. |

Block and transaction hashing don't change.

**Implementation notes (`internal/locking`, wired from `consensus.locking_from_height`):**
- PREPARE signs the period explicitly (`zkprepare:v4:chain=…:h=…:p=…:<hash>:ch=…`). A prepare certificate travels without its block, so its period must not be a rewritable label: the committee it is checked against, the lock and the highest-certificate choice all read it. COMMIT is derivable from the block (`zkcommit:v4:chain=…:h=…:<hash>:ch=…`), like the v3 vote.
- A validator's per-block vote is signed in a tally-only domain (`zktally:v4`) at a locked height, so a set of votes can never read as a v3 certificate on a node that does not know the locking height.
- Hashes are compared case-insensitively everywhere.
- A member commits only on a proposal it received itself, at the period and consensus hash the certificate names.
- Locked-height requests are accepted only from the known sequencer (config pin or seed snapshot).
- The sequencer keeps the body of any block that gathered a PQC and proposes it again when the latest TC names it, reporting the submitted block to Ordo as not landed.

### 4.4 Tests phase 3 must add

- **Equivocation (devnet, 4 validators):** a patched sequencer proposes a second block at a higher period after the first reached quorum. Honest members refuse to prepare B without a TC whose highPQC allows it, and at most one certificate exists at h.
- **Restart:** a member restarts between committing A and receiving B, reloads its lock from the store, and still refuses B.
- **Timeout path:** a round with no prepare quorum yields TC(h, p) with no PQC, and B at p+1 is certified.
- **Liveness:** the 7-seat split from §4.1 completes at p+1.

## 5. Changes in phases 1–2 that affect clients

| Surface | Change |
|---|---|
| `eth_getBlockByNumber` | `"finalized"` and `"safe"` return the certified-with-certified-child block, or an error. They no longer return the head. |
| `eth_getLogs` | `toBlock`/`fromBlock` `"finalized"`/`"safe"` resolve the same way. Logs of blocks not stored at their height are no longer returned. |
| `eth_subscribe("logs")` | A log is delivered only once its block is stored (checked every 100 ms, in arrival order), and dropped if a different block is stored at its height or none is within 10 s. The subscription keeps draining while it waits, so a busy block loses nothing. A subscription is closed if its client takes nothing for 10 s while a log is ready, or if it would hold more than 65,536 logs; a WebSocket write that blocks for 10 s closes the connection. When the node ends a subscription it closes the connection with close code 1013 ("try again later"), so the client reconnects and resubscribes. |
| `eth_call`, `eth_getCode`, `eth_getStorageAt` | Refuse `"finalized"` and `"safe"`: they serve the latest state only, so they cannot keep the promise those tags make. `eth_getCode` and `eth_getStorageAt` also refuse any block number below the tip ("state at block N is not available") instead of answering with the latest state; `eth_call` still answers every block number from the latest state. |
| `eth_getTransactionCount` | Accepts `"finalized"`, `"safe"`, `"earliest"` and block numbers: the sender's nonce as of that block (the highest nonce it sent at or below it, plus one). A block above the tip is an error. |
| `eth_getBalance` | Accepts `"finalized"` and `"safe"`: the balance at the finalized height, rebuilt from history. If the node cannot read its tip it returns an error, never the current balance. |
| `eth_feeHistory` | Accepts `"finalized"` and `"safe"` as the newest block: fee history up to the finalized height. |
| `jmdt_getCertifiedBlock` | New method. |
| P2P protocol IDs, message formats | **None changed.** |

## 6. Seed v2 input pi (W2)

From `consensus.seed_v2_from_height` (fleet-agreed, the same height as `locking_from_height`; 0 = off) every proposal carries `committee_pi`:

```
pi(h, d) = BLS_sign(sk_seq, SHA256(len:"jmdt/committee-vrf/v1" || u64:chain_id || u64:h || u64:d))
d        = floor(p / 10)   (consensus.seed_v2_draw = "band", the default)
         = p               (consensus.seed_v2_draw = "period")
```

`sk_seq` is the sequencer's BLS key; its public key is pinned in `consensus.sequencer_bls_pub` (hex). A node refuses to start with `seed_v2_from_height` set and no valid key, and only a node whose own BLS key is the pinned key signs pi.

- **Unique.** For one key and message there is exactly one valid canonical BLS signature, so the sequencer cannot choose among several pi values, and no one without its key can compute pi in advance.
- **Not in the ConsensusHash.** pi verifies itself against the pinned key, so it needs no hash binding. A re-proposal at a new period carries that period's pi and keeps its other fields.
- **Where it is carried.** In the block (`committee_pi`, persisted with it), in every prepare certificate (`pi`, the pi of the certificate's period) and in every timeout certificate (`pi`). No signed message changes: members sign the same PREPARE, COMMIT and TIMEOUT bytes.
- **Checks.** At or above the height, a received or synced block without a valid pi for its height and period is rejected (`committee_pi_invalid`), and a certificate carrying a bad pi is refused before its committee is built. Below the height a block carrying pi is rejected.
- **Key on every node.** `consensus.sequencer_bls_pub` must be the same on every node; each node prints `seed v2: seed_v2_from_height=… seed_v2_draw=… sequencer_bls_pub_sha256=…` at start so the fleet can be compared (all three must match). A node with a different key only cuts itself out (it cannot rebuild committees); it cannot cause a second final block. **Changing the key** is a coordinated config change, like `locking_from_height`: the setting holds one key (there is no by-height key schedule), so the whole fleet stops, every node gets the new key, and all restart together; heights already committed keep their pi in the stored block, but a node that must re-verify an old block's pi needs the key it was signed with, so plan the change with a fresh activation height and keep the old key on record.
- **Store.** Each node keeps the verified pi of the last 64 heights by (height, draw). The seed v2 committee draw reads it, and fails closed for a draw whose pi the node has not seen.
- **Committee draw.** At or above the height the committee of (h, p) is drawn with `seed = SHA256(len:"jmdt/committee-seed/v2" || len:E(e) || len:pi || u64:h || u64:d)` over the anchored pool, k(p) seats. There is no parent hash, so building the parent block gives no control over the next committee, and the locking verifier needs no stored parent. With the band draw, periods 0–9 of a height share one committee, 10–19 the next, and so on. Below the height the v1 seed (with the parent hash) is unchanged. The `committee: buddy committee selected` log line carries `seed_version` (`v1` or `v2`).
