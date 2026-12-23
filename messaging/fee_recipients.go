package messaging

// Buddy staking-reward fee distribution — the SINGLE source of truth shared by
// the sequencer's block build (R4) and every node's receive-path validation
// (R5), so the two can never drift. See docs/STAKING-REWARDS-DESIGN.md.
//
// A block's FeeRecipients is a deterministic function of these inputs:
//   - the YES signers of block N-1's committee certificate AS STORED ON THIS
//     NODE (PrevBlockCertSigners; from consensus.compact_certificate_from_height
//     in anchored periods, only those whose signatures verify against the
//     anchored pool). This input is NOT consensus-bound: the certificate is in
//     neither BlockHash nor ConsensusHash, and a node can hold a different
//     quorum-valid subset of the votes than the sequencer (catch-up sync stores
//     whatever certificate a peer serves once it reaches quorum). Such a node
//     derives a different split and refuses the block. This is why activation
//     is not available yet (rewardSplitActivationAvailable,
//     reward_split_wiring.go);
//   - the authenticated peer_id -> reward-address map from the seed-signed
//     committee snapshot (RewardAddrByPeer), anchored on the chain;
//   - each reward address's balance in the committed state when the split is
//     computed. That is block N-1's state when linkage pins the tip at N-1
//     and no apply of block N is in flight. A live recompute that an apply of
//     N overtakes is detected by checkReceivedFeeRecipients; on sync the
//     check fails and so does the sync apply of the block;
//   - the fleet-uniform config.StakeWeight constants.
//
// R5's recompute, which every node runs on the live receive path
// (blockPropagation.go) and on catch-up sync (synced_block_validation.go),
// rejects a block that pays anyone outside those signers or changes a weight,
// so the sequencer cannot point fees at itself. It does choose which
// quorum-sized subset of the YES signers goes into block N-1's certificate
// (it keeps the votes that arrived in time), so it can leave up to n minus
// quorum YES voters unpaid for a block. From
// consensus.header_binding_from_height the split is also covered by the
// ConsensusHash the committee signs (Security/consensus_fields_hash.go).
//
// The split is active per block height, from consensus.reward_split_from_height
// (RewardSplitActive, reward_split_wiring.go). Below it, and always while it is
// 0 (the default, and the only value accepted until activation is available),
// these functions are never invoked on the hot paths and a block must carry no
// FeeRecipients.

import (
	"bytes"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"

	"gossipnode/DB_OPs"
	"gossipnode/config"

	"github.com/ethereum/go-ethereum/common"
)

// ---- Reward-address source (peer_id -> reward-address) -----------------------
//
// A PARALLEL seam to SetCommitteeEligibilitySource: the eligibility source
// exposes peer -> bls_pub for vote authentication; this one exposes peer ->
// reward-address for the fee split, resolved from the SAME authenticated,
// seed-signed committee snapshot (committee.CommitteeSnapshot.RewardAddrByPeer).
// Kept a separate seam so seednode need not know about the fee split and so a
// node can wire one without the other.

var (
	rewardAddrSourceMu sync.RWMutex
	rewardAddrSource   func() (map[string]string, error)
)

// SetRewardAddressSource wires the live reward-address source: peer_id ->
// lowercase reward-address hex, from the authenticated committee snapshot
// (RewardAddrByPeer omits peers with no bound address). Pass nil to clear
// (a block that carries the split, from consensus.reward_split_from_height,
// then fails closed unless its reward addresses come from an anchored
// snapshot). Safe to call concurrently.
// Wire it everywhere the eligibility source is wired, from the SAME verified
// snapshot (see main.go and Sequencer/consensus_statemachine.go).
func SetRewardAddressSource(fn func() (map[string]string, error)) {
	rewardAddrSourceMu.Lock()
	rewardAddrSource = fn
	rewardAddrSourceMu.Unlock()
}

// rewardAddressesForBlock resolves the authenticated peer_id -> reward-address
// map. FAIL CLOSED: if no source is wired or it errors, it returns an error so
// the build (R4) and validate (R5) paths abort rather than compute a wrong or
// half split. Callers gate on RewardSplitActive(height) before reaching here,
// so below consensus.reward_split_from_height an unset source is harmless.
func rewardAddressesForBlock() (map[string]string, error) {
	rewardAddrSourceMu.RLock()
	fn := rewardAddrSource
	rewardAddrSourceMu.RUnlock()

	if fn == nil {
		return nil, fmt.Errorf("reward-address source not configured (fail closed): call messaging.SetRewardAddressSource at startup")
	}
	m, err := fn()
	if err != nil {
		return nil, fmt.Errorf("reward-address source failed: %w", err)
	}
	return m, nil
}

// ---- Parent-state balance read (fail-closed) ---------------------------------

// parentStateBalanceOf reads addr's balance from the committed state at the
// time of the read. That is block N-1's state when linkage pins the tip at
// N-1 (the build requires it in ProposalFeeRecipients; live receive in
// checkLinkage) and no apply of block N is in flight. An apply of N that
// overtakes a live recompute is detected by checkReceivedFeeRecipients, and on
// sync it fails the check and the sync apply of the block. Used by BOTH R4
// and R5 via ExpectedFeeRecipients so the two paths read balances the same
// way.
//
// A brand-new address that has never been funded is NOT an error: GetAccount
// reports it as not-found, and a never-funded reward address is a legitimate
// ZERO balance (config.StakeWeight(0) == BaselineWeight, so a zero-balance buddy
// still earns the baseline). Any OTHER read error is returned unchanged (FAIL
// CLOSED — a transient DB failure must never silently become a zero balance).
// This mirrors GetBalanceAtBlock's own not-found handling.
func parentStateBalanceOf(addr common.Address) (*big.Int, error) {
	acct, err := DB_OPs.GetAccount(nil, addr)
	if err != nil {
		if DB_OPs.IsNotFound(err) {
			return new(big.Int), nil // never funded => zero balance => BaselineWeight
		}
		return nil, err // real read error => fail closed
	}
	bal := new(big.Int)
	if s := strings.TrimSpace(acct.Balance); s != "" {
		if _, ok := bal.SetString(s, 10); !ok {
			return nil, fmt.Errorf("parentStateBalanceOf: unparseable balance %q for %s", acct.Balance, addr.Hex())
		}
	}
	return bal, nil
}

// ---- Derivation (pure) -------------------------------------------------------

// DeriveFeeRecipients builds the canonical FeeRecipients for a block from its
// parent certifiers, the authenticated reward-address map, and a balance
// reader. It is a pure, deterministic function of its inputs — the property
// that lets the split be recomputed and validated fleet-wide.
//
// Rules (docs/STAKING-REWARDS-DESIGN.md §4/§5):
//   - a signer whose peer_id has NO bound reward address is OMITTED (its share
//     redistributes among the address-having signers — native SplitFee behavior);
//   - each bound address's weight is config.StakeWeight(parent-state balance);
//   - weights AGGREGATE by address (one address backing several signers sums
//     their weights);
//   - the result is sorted by address bytes (canonical, matching SplitFee's own
//     ordering);
//   - a balance-read error or an unparseable/invalid bound address returns the
//     error (FAIL CLOSED — never treated as zero);
//   - if NO signer has a bound address, an EMPTY slice is returned, so SplitFee
//     falls back to the single coinbase credit (historical behavior).
func DeriveFeeRecipients(
	signers []config.CertSigner,
	rewardByPeer map[string]string,
	balanceOf func(common.Address) (*big.Int, error),
) ([]config.FeeRecipient, error) {
	weightByAddr := make(map[common.Address]uint64)

	for _, s := range signers {
		peer := strings.TrimSpace(s.PeerID)
		if peer == "" {
			continue
		}
		addrHex, ok := rewardByPeer[peer]
		if !ok {
			continue // no bound address => omit; share redistributes
		}
		addrHex = strings.TrimSpace(addrHex)
		if addrHex == "" {
			continue // treat an empty binding exactly like an absent one
		}
		if !common.IsHexAddress(addrHex) {
			return nil, fmt.Errorf("DeriveFeeRecipients: peer %s has invalid bound reward address %q", peer, addrHex)
		}
		addr := common.HexToAddress(addrHex)

		bal, err := balanceOf(addr)
		if err != nil {
			return nil, fmt.Errorf("DeriveFeeRecipients: balance read for %s (peer %s) failed: %w", addr.Hex(), peer, err)
		}
		// StakeWeight is deterministic; two signers backed by the same address
		// read the same balance and their weights sum here.
		weightByAddr[addr] += config.StakeWeight(bal)
	}

	if len(weightByAddr) == 0 {
		// No address-having signer: empty recipients => single coinbase credit.
		return []config.FeeRecipient{}, nil
	}

	out := make([]config.FeeRecipient, 0, len(weightByAddr))
	for addr, w := range weightByAddr {
		out = append(out, config.FeeRecipient{Addr: addr, Weight: w})
	}
	sort.Slice(out, func(i, j int) bool {
		return bytes.Compare(out[i].Addr.Bytes(), out[j].Addr.Bytes()) < 0
	})
	return out, nil
}

// FeeRecipientsEqual reports canonical equality: same length and, after both are
// sorted by address bytes, every (Addr, Weight) matches. Used by R5 so a block's
// FeeRecipients ordering cannot let a mismatched split slip through.
func FeeRecipientsEqual(a, b []config.FeeRecipient) bool {
	if len(a) != len(b) {
		return false
	}
	as := make([]config.FeeRecipient, len(a))
	copy(as, a)
	bs := make([]config.FeeRecipient, len(b))
	copy(bs, b)
	sort.Slice(as, func(i, j int) bool {
		return bytes.Compare(as[i].Addr.Bytes(), as[j].Addr.Bytes()) < 0
	})
	sort.Slice(bs, func(i, j int) bool {
		return bytes.Compare(bs[i].Addr.Bytes(), bs[j].Addr.Bytes()) < 0
	})
	for i := range as {
		if as[i].Addr != bs[i].Addr || as[i].Weight != bs[i].Weight {
			return false
		}
	}
	return true
}

// ExpectedFeeRecipients is the SINGLE entry point both the sequencer (R4, build)
// and the receive-path validator (R5) call, so build and validate cannot drift.
// It resolves the authenticated reward-address map and derives the canonical
// recipients from the given signers using the shared parent-state balance
// reader. Callers MUST have checked RewardSplitActive(height) first. FAIL CLOSED
// on a missing reward source, a balance-read error, or an invalid bound address.
func ExpectedFeeRecipients(height uint64, signers []config.CertSigner) ([]config.FeeRecipient, error) {
	rewardMap, err := rewardAddressesForHeight(height)
	if err != nil {
		return nil, err
	}
	return DeriveFeeRecipients(signers, rewardMap, parentBalanceFn)
}

// Seams over the split's inputs, for tests. Production: the stored
// certificate of the previous block, the current committed balances, and the
// data-complete committed tip (the read the ingress and vote gates use).
var (
	prevCertSignersFn = PrevBlockCertSigners
	parentBalanceFn   = parentStateBalanceOf
	splitTipFn        = DB_OPs.GetLatestDataCompleteBlock
	// blockApplyStateFn reads the in-memory apply tracker; live receive uses
	// it to tell an overtaken recompute from a wrong split.
	blockApplyStateFn = DB_OPs.BlockApplyState
)

// SetFeeRecipientInputsForTest replaces the previous-block certifier reader,
// the parent-state balance reader and the committed-tip reader the split is
// built from, for other packages' tests, and returns a function that restores
// them. Not for production use.
func SetFeeRecipientInputsForTest(
	signers func(prevNumber uint64) ([]config.CertSigner, error),
	balanceOf func(common.Address) (*big.Int, error),
	tip func() (uint64, error),
) (restore func()) {
	prevSigners, prevBalance, prevTip := prevCertSignersFn, parentBalanceFn, splitTipFn
	prevCertSignersFn, parentBalanceFn, splitTipFn = signers, balanceOf, tip
	return func() { prevCertSignersFn, parentBalanceFn, splitTipFn = prevSigners, prevBalance, prevTip }
}

// ProposalFeeRecipients is the FeeRecipients the sequencer stamps on block
// height (R4): none below consensus.reward_split_from_height, and from it the
// split checkFeeRecipients recomputes, from the same inputs through the same
// functions, so what is built is what every node accepts. FAIL CLOSED: any
// error aborts the proposal rather than proposing a wrong or half split.
//
// From the height the proposal is refused unless this node's committed tip is
// exactly height-1. The split reads the stored certificate of height-1 and the
// balances after it; with that block missing, PrevBlockCertSigners reports no
// certifiers and the split would come out empty (or weighted by older
// balances), a block every node that has height-1 rejects. Receive and sync
// check against the same parent state: the receive path admits a block only
// on top of height-1 (checkLinkage) and sync applies in order. Below the height
// nothing is read, as before.
func ProposalFeeRecipients(height uint64) ([]config.FeeRecipient, error) {
	if !RewardSplitActive(height) {
		return nil, nil
	}
	tip, err := splitTipFn()
	if err != nil {
		return nil, fmt.Errorf("block %d carries the reward split: cannot read the committed tip (fail closed): %w", height, err)
	}
	if tip != height-1 {
		return nil, fmt.Errorf("block %d carries the reward split, which is derived from block %d, but this node's committed tip is %d: refusing to propose until block %d is committed", height, height-1, tip, height-1)
	}
	signers, err := prevCertSignersFn(height - 1)
	if err != nil {
		return nil, fmt.Errorf("reading prev-block certifiers for block %d: %w", height, err)
	}
	recipients, err := ExpectedFeeRecipients(height, signers)
	if err != nil {
		return nil, fmt.Errorf("deriving fee recipients for block %d: %w", height, err)
	}
	return recipients, nil
}

// rewardAddressesForHeight is the reward-address map for the split carried by
// block height, which pays the certifiers of block height-1. W1: once that
// block's selection period is chain-anchored, the addresses come from the same
// anchored snapshot its committee was drawn from - so the builder (R4) and every
// validator (R5) derive the identical split no matter when they ask the seed.
// Otherwise the pre-W1 live source.
func rewardAddressesForHeight(height uint64) (map[string]string, error) {
	if height > 0 {
		if m, handled, err := AnchoredRewardAddressesForHeight(height - 1); handled {
			if err != nil {
				return nil, fmt.Errorf("reward-address source: %w", err)
			}
			return m, nil
		}
	}
	return rewardAddressesForBlock()
}

// prevBlockHeaderFn reads a committed block's header row (with its stored
// certificate); a seam so tests can supply the parent block.
var prevBlockHeaderFn = DB_OPs.GetZKBlockHeaderByNumber

// PrevBlockCertSigners returns the YES-voters of block prevNumber's committee
// certificate as a CertSigner list — the buddies who certified the PREVIOUS
// block, which the reward split pays. Sourced from that block's PERSISTED
// CommitteeCertificate (P-cert), which exists on every certified block — NOT
// block.PrevAggCert, which is populated only inside the entropy fold window and
// only when JMDN_AVC_AGG_CERT is on. The stored certificate is advisory: no
// hash covers it (config/ZKBlock.go, cert_compact.go), and two nodes can hold
// different quorum-valid certificates for the same block, from which R4
// (build) and R5 (validate) derive different recipients. Binding the paid
// signer set into consensus is the open activation item; until then no node
// can activate the split (rewardSplitActivationAvailable).
//
// A genesis parent (prevNumber == 0), a not-yet-persisted parent, or a cert-less
// (legacy-prefix) parent yields an EMPTY signer set — no split for that block,
// not an error. A real DB read error or a malformed certificate fails closed,
// and so does, from consensus.compact_certificate_from_height, an anchored pool
// the signers cannot be checked against (certSignersFromStored).
// From consensus.reward_split_from_height the build refuses to run unless the
// parent is committed (ProposalFeeRecipients), so a not-yet-persisted parent
// cannot turn into an empty split there.
func PrevBlockCertSigners(prevNumber uint64) ([]config.CertSigner, error) {
	if prevNumber == 0 {
		return nil, nil
	}
	// Header-only: the certificate lives on the blocks row (ExtraData); the
	// proof and transactions are not needed here.
	blk, err := prevBlockHeaderFn(prevNumber)
	if err != nil {
		if DB_OPs.IsNotFound(err) {
			return nil, nil // parent not persisted yet => no certifiers to reward
		}
		return nil, fmt.Errorf("PrevBlockCertSigners(%d): %w", prevNumber, err)
	}
	cert := strings.TrimSpace(blk.CommitteeCertificate)
	if cert == "" {
		return nil, nil // legacy/cert-less parent => nobody to reward
	}
	// Who is paid follows the reward rule on certSignersFromStored (strict
	// from consensus.compact_certificate_from_height in anchored periods,
	// whichever form the certificate is stored in). Build and validate agree
	// only while both nodes store the same certificate for prevNumber, which
	// nothing enforces yet (see the doc comment above).
	out, err := certSignersFromStored(cert, blk)
	if err != nil {
		return nil, fmt.Errorf("PrevBlockCertSigners(%d): %w", prevNumber, err)
	}
	return out, nil
}

// checkFeeRecipients recomputes a received block's expected FeeRecipients from
// the PREVIOUS block's persisted committee certificate (PrevBlockCertSigners)
// and rejects any mismatch, including an empty split where one is expected.
// Called AFTER certificate verification, only when RewardSplitActive(b.
// BlockNumber): directly by FinalizeSyncedBlockChecks (catch-up sync), and
// through checkReceivedFeeRecipients by validateRemoteBlock (live receive).
// FAIL CLOSED: a derive error is a rejection, not a pass.
//
// feerecipients_prevcert and feerecipients_underivable are local faults
// (rejectLocal): their inputs are this node's own committed state (block N-1's
// stored certificate, balances) and chain-anchored data (the anchored pool and
// reward map), never the received block's content, so failing to read them
// says nothing about the sender. The block is still refused; the sender is not
// timed out for it. feerecipients_mismatch is a fault of the block.
func checkFeeRecipients(b *config.ZKBlock) *blockRejection {
	signers, serr := prevCertSignersFn(b.BlockNumber - 1)
	if serr != nil {
		return rejectLocal("feerecipients_prevcert",
			"block %s: cannot read previous block's certifiers (fail closed): %v", b.BlockHash.Hex(), serr)
	}
	expected, err := ExpectedFeeRecipients(b.BlockNumber, signers)
	if err != nil {
		return rejectLocal("feerecipients_underivable",
			"block %s: cannot derive expected fee recipients (fail closed): %v", b.BlockHash.Hex(), err)
	}
	if !FeeRecipientsEqual(b.FeeRecipients, expected) {
		return reject("feerecipients_mismatch",
			"block %s: FeeRecipients do not match the recomputed split (redirect attempt?)", b.BlockHash.Hex())
	}
	return nil
}

// checkReceivedFeeRecipients is checkFeeRecipients on the live receive path,
// where a mismatch is blamed on the sender only if this node's own inputs did
// not move under the recompute. Every block arrives twice (gossip and direct)
// and is deduplicated only once it is admitted, and catch-up sync can apply
// the same height at the same time, so an apply of block N can change the
// balances the split is weighted by while a copy of N is recomputed. A
// mismatch is therefore a local rejection (same reason label, sender not
// timed out) when:
//   - an apply of height N was running when the recompute started, is running
//     now, or started in between (DB_OPs.BlockApplyState: every apply, live or
//     sync, registers there before it moves a balance);
//   - another copy of this block has since been admitted (its dedup entry is
//     set; its apply starts only after that);
//   - the committed tip is no longer N-1, or cannot be re-read.
//
// Otherwise it is the block's fault, as before. All of this runs only on a
// mismatch, apart from the apply-tracker read (memory only). Catch-up sync
// (FinalizeSyncedBlockChecks) has no sender to blame and keeps
// checkFeeRecipients: there a mismatch fails the sync apply of the block.
func checkReceivedFeeRecipients(b *config.ZKBlock) *blockRejection {
	runningBefore, startedBefore := blockApplyStateFn(b.BlockNumber)
	rej := checkFeeRecipients(b)
	if rej == nil || rej.localFault {
		return rej
	}
	if runningAfter, startedAfter := blockApplyStateFn(b.BlockNumber); runningBefore || runningAfter || startedAfter != startedBefore {
		return rejectLocal(rej.reason,
			"block %s: FeeRecipients do not match the recomputed split, but an apply of block %d ran during the check and may have moved the balances; not a fault of the sender", b.BlockHash.Hex(), b.BlockNumber)
	}
	if isMessageProcessed(zkBlockDedupID(b)) {
		return rejectLocal(rej.reason,
			"block %s: FeeRecipients do not match the recomputed split, but another copy of this block was admitted meanwhile and its apply may have moved the balances; not a fault of the sender", b.BlockHash.Hex())
	}
	tip, err := splitTipFn()
	if err != nil {
		return rejectLocal(rej.reason,
			"block %s: FeeRecipients do not match the recomputed split, and the committed tip cannot be re-read to rule out a stale recompute: %v", b.BlockHash.Hex(), err)
	}
	if tip != b.BlockNumber-1 {
		return rejectLocal(rej.reason,
			"block %s: FeeRecipients do not match the recomputed split, but this node's committed tip moved to %d during the check (the split is derived on top of block %d); not a fault of the sender", b.BlockHash.Hex(), tip, b.BlockNumber-1)
	}
	return rej
}

// checkNoFeeRecipients rejects a block below consensus.reward_split_from_height
// that carries a split; an empty split is accepted there without any recompute,
// so history is never re-checked against reward addresses bound later. From
// the height it passes: the split is checked by checkFeeRecipients after the
// certificate. Stateless, so it runs early in validateBlockContents (live
// receive and catch-up sync).
func checkNoFeeRecipients(b *config.ZKBlock) *blockRejection {
	if !RewardSplitActive(b.BlockNumber) && len(b.FeeRecipients) > 0 {
		return reject("feerecipients_unsupported",
			"block %s at height %d carries FeeRecipients below consensus.reward_split_from_height (%d; 0 = off); refusing to admit",
			b.BlockHash.Hex(), b.BlockNumber, rewardSplitFromHeightFn())
	}
	return nil
}
