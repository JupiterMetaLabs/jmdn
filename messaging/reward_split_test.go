package messaging

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"gossipnode/DB_OPs"
	"gossipnode/Security"
	"gossipnode/config"
	"gossipnode/config/settings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// splitEnv drives the reward-split inputs for one test: the activation height,
// the certifiers of the previous block, the live reward-address source (the
// unit-test settings have no committee anchoring, so that is the map read) and
// the parent-state balances, and the committed tip the build checks. It counts
// certifier and tip reads so a test can show that nothing was read. tip < 0
// means "the parent of the height being built" (the normal case).
type splitEnv struct {
	signers     []config.CertSigner
	signersErr  error
	balances    map[common.Address]*big.Int
	balanceErr  error
	signerReads int
	tip         int64
	tipErr      error
	tipReads    int
	lastPrev    uint64
	// buildingTip is the tip reported while tip < 0: set by build() to the
	// parent of the height it builds.
	buildingTip uint64
	// onBalanceRead, when set, runs at every balance read: a test uses it to
	// change this node's state in the middle of a recompute.
	onBalanceRead func()
}

// build is ProposalFeeRecipients(height) on a node whose committed tip is the
// parent of height (unless env.tip pins another value).
func (env *splitEnv) build(height uint64) ([]config.FeeRecipient, error) {
	env.buildingTip = height - 1
	return ProposalFeeRecipients(height)
}

func withRewardSplit(t *testing.T, from uint64, rewardByPeer map[string]string) *splitEnv {
	t.Helper()
	env := &splitEnv{
		signers:  []config.CertSigner{{PeerID: "peerA"}, {PeerID: "peerB"}},
		balances: map[common.Address]*big.Int{common.HexToAddress(addrA): wei(5)},
		tip:      -1,
	}
	t.Cleanup(SetRewardSplitFromHeightForTest(from))
	t.Cleanup(SetFeeRecipientInputsForTest(
		func(prev uint64) ([]config.CertSigner, error) {
			env.signerReads++
			env.lastPrev = prev
			return env.signers, env.signersErr
		},
		func(a common.Address) (*big.Int, error) {
			if env.onBalanceRead != nil {
				env.onBalanceRead()
			}
			if env.balanceErr != nil {
				return nil, env.balanceErr
			}
			if b, ok := env.balances[a]; ok {
				return b, nil
			}
			return new(big.Int), nil
		},
		func() (uint64, error) {
			env.tipReads++
			if env.tip >= 0 {
				return uint64(env.tip), env.tipErr
			}
			return env.buildingTip, env.tipErr
		},
	))
	rewardAddrSourceMu.RLock()
	prevSource := rewardAddrSource
	rewardAddrSourceMu.RUnlock()
	t.Cleanup(func() { SetRewardAddressSource(prevSource) })
	if rewardByPeer == nil {
		SetRewardAddressSource(nil)
	} else {
		SetRewardAddressSource(func() (map[string]string, error) { return rewardByPeer, nil })
	}
	return env
}

// boundAB binds peerA and peerB, the certifiers withRewardSplit returns.
var boundAB = map[string]string{"peerA": addrA, "peerB": addrB}

// splitBlock is a well-formed block at height num carrying fr, with a
// ConsensusHash over its fields, so validateRemoteBlock gets past every check
// before the FeeRecipients rule.
func splitBlock(t *testing.T, key *ecdsa.PrivateKey, num uint64, fr []config.FeeRecipient) *config.ZKBlock {
	t.Helper()
	txs := []config.Transaction{signedTx(t, key, 0)}
	b := &config.ZKBlock{
		BlockHash:     RecomputeBlockHashFromTxs(txs),
		TxnsRoot:      RecomputeTxnsRoot(txs),
		BlockNumber:   num,
		Transactions:  txs,
		FeeRecipients: fr,
	}
	b.ConsensusHash = Security.RecomputeBlockHashWithConsensusFields(b)
	return b
}

func receive(t *testing.T, b *config.ZKBlock) *blockRejection {
	t.Helper()
	resetEquivocation()
	return validateRemoteBlock(context.Background(), config.BlockMessage{Block: b, Data: blockBoundCert(t, b, "peerA", "peerB", "peerC")})
}

// syncApplyChecks runs the two FeeRecipients-bearing steps of thebesync's
// apply in its order (contents first, then the post-certificate checks).
func syncApplyChecks(t *testing.T, b *config.ZKBlock) error {
	t.Helper()
	resetEquivocation()
	if err := ValidateSyncedBlockContents(context.Background(), b); err != nil {
		return err
	}
	return FinalizeSyncedBlockChecks(b)
}

func genKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func expectedAB(t *testing.T, env *splitEnv, height uint64) []config.FeeRecipient {
	t.Helper()
	fr, err := env.build(height)
	if err != nil {
		t.Fatalf("ProposalFeeRecipients(%d): %v", height, err)
	}
	if len(fr) != 2 {
		t.Fatalf("fixture must give a two-recipient split, got %+v", fr)
	}
	return fr
}

func TestRewardSplitActive_Boundary(t *testing.T) {
	t.Cleanup(SetRewardSplitFromHeightForTest(0))
	for _, h := range []uint64{0, 1, 100, ^uint64(0)} {
		if RewardSplitActive(h) {
			t.Fatalf("height 0 (off) must never activate, active at %d", h)
		}
	}
	restore := SetRewardSplitFromHeightForTest(100)
	defer restore()
	for h, want := range map[uint64]bool{0: false, 1: false, 99: false, 100: true, 101: true, ^uint64(0): true} {
		if got := RewardSplitActive(h); got != want {
			t.Fatalf("RewardSplitActive(%d) with from=100 = %v, want %v", h, got, want)
		}
	}
}

// Activation is not available: with consensus.reward_split_from_height set
// (from the YAML or JMDN_CONSENSUS_REWARD_SPLIT_FROM_HEIGHT, both land in this
// setting), the production seams still read 0 on every path, and the boot
// check refuses the value.
func TestRewardSplitActive_ProductionSeamStaysOffWhenConfigured(t *testing.T) {
	cfg := settings.Get()
	prev := cfg.Consensus.RewardSplitFromHeight
	cfg.Consensus.RewardSplitFromHeight = 500
	t.Cleanup(func() { cfg.Consensus.RewardSplitFromHeight = prev })
	if got := configuredRewardSplitFromHeightFn(); got != 500 {
		t.Fatalf("the boot check must read consensus.reward_split_from_height, got %d", got)
	}
	for _, h := range []uint64{0, 499, 500, 501, ^uint64(0)} {
		if RewardSplitActive(h) {
			t.Fatalf("height %d: the split must not activate while activation is not available", h)
		}
	}
	if fr, err := ProposalFeeRecipients(500); err != nil || fr != nil {
		t.Fatalf("build at the configured height: want no split, got %+v, %v", fr, err)
	}
	if err := ValidateRewardSplitConfig(); err == nil || !strings.Contains(err.Error(), "consensus.reward_split_from_height 500") ||
		!strings.Contains(err.Error(), "cannot be set in this release") {
		t.Fatalf("boot check: want a refusal naming the value, got %v", err)
	}
}

// Build (R4): nothing below the height, and no input is read there; from the
// height the split derived from the previous block's certifiers.
func TestProposalFeeRecipients_Boundary(t *testing.T) {
	env := withRewardSplit(t, 100, boundAB)
	env.tip = 5 // far behind: below the height the tip is neither read nor required
	fr, err := env.build(99)
	if err != nil || fr != nil || env.signerReads != 0 || env.tipReads != 0 {
		t.Fatalf("below the height: want no split and no reads, got %+v err=%v certifier reads=%d tip reads=%d", fr, err, env.signerReads, env.tipReads)
	}
	env.tip = -1
	fr = expectedAB(t, env, 100)
	// Sorted by address; weight = 1 + whole JMDN of the parent-state balance.
	if fr[0].Addr != common.HexToAddress(addrA) || fr[0].Weight != 6 || fr[1].Addr != common.HexToAddress(addrB) || fr[1].Weight != 1 {
		t.Fatalf("unexpected split %+v", fr)
	}

	t.Cleanup(SetRewardSplitFromHeightForTest(0))
	if fr, err := env.build(100); err != nil || fr != nil {
		t.Fatalf("height 0 = off: want no split, got %+v err=%v", fr, err)
	}
}

func TestProposalFeeRecipients_FailsClosed(t *testing.T) {
	env := withRewardSplit(t, 100, nil) // no reward-address source wired
	if _, err := env.build(100); err == nil || !strings.Contains(err.Error(), "reward-address source not configured") {
		t.Fatalf("an unset reward-address source must abort the build, got %v", err)
	}
	SetRewardAddressSource(func() (map[string]string, error) { return boundAB, nil })
	env.signersErr = errors.New("db down")
	if _, err := env.build(100); err == nil || !strings.Contains(err.Error(), "reading prev-block certifiers") {
		t.Fatalf("a certifier read error must abort the build, got %v", err)
	}
	env.signersErr = nil
	env.balanceErr = errors.New("db down")
	if _, err := env.build(100); err == nil || !strings.Contains(err.Error(), "balance read") {
		t.Fatalf("a balance read error must abort the build, got %v", err)
	}
}

// From the height the build runs only on top of the block it pays: a node
// whose committed tip is not height-1 (parent missing, or a stale height)
// refuses the proposal instead of deriving an empty or stale split; a tip
// read error refuses too. Below the height the tip plays no part.
func TestProposalFeeRecipients_RequiresParentCommitted(t *testing.T) {
	env := withRewardSplit(t, 100, boundAB)
	for _, tip := range []int64{98, 50, 0, 100, 101} {
		env.tip = tip
		reads := env.signerReads
		fr, err := ProposalFeeRecipients(100)
		if err == nil || fr != nil || !strings.Contains(err.Error(), "refusing to propose until block 99 is committed") {
			t.Fatalf("tip %d: want a refusal naming block 99, got %+v err=%v", tip, fr, err)
		}
		if env.signerReads != reads {
			t.Fatalf("tip %d: no certifier may be read once the tip is wrong", tip)
		}
	}
	env.tip, env.tipErr = 99, errors.New("marker unreadable")
	if _, err := ProposalFeeRecipients(100); err == nil || !strings.Contains(err.Error(), "cannot read the committed tip") {
		t.Fatalf("a tip read error must refuse the proposal, got %v", err)
	}
	env.tipErr = nil
	fr, err := ProposalFeeRecipients(100)
	if err != nil || len(fr) != 2 || env.lastPrev != 99 {
		t.Fatalf("tip 99: want the split of block 99's certifiers, got %+v err=%v prev=%d", fr, err, env.lastPrev)
	}

	// Below the height: same as before the split existed, whatever the tip.
	env.tip, env.tipErr = 3, errors.New("marker unreadable")
	tipReads := env.tipReads
	if fr, err := ProposalFeeRecipients(99); err != nil || fr != nil || env.tipReads != tipReads {
		t.Fatalf("below the height the tip must not be read or required, got %+v err=%v", fr, err)
	}
}

// Receive (R5) below the height: a non-empty split is refused; an empty one is
// accepted without any recompute, even where one would give a non-empty split
// (blocks built before the height, replayed after addresses were bound).
func TestValidateRemoteBlock_RewardSplitBelowHeight(t *testing.T) {
	key := genKey(t)
	env := withRewardSplit(t, 100, boundAB)

	b := splitBlock(t, key, 99, []config.FeeRecipient{{Addr: common.HexToAddress(addrA), Weight: 6}})
	if rej := receive(t, b); rej == nil || rej.reason != "feerecipients_unsupported" {
		t.Fatalf("non-empty split below the height: want feerecipients_unsupported, got %v", rej)
	}
	if rej := receive(t, splitBlock(t, key, 99, nil)); rej != nil {
		t.Fatalf("empty split below the height must be accepted, got %s: %v", rej.reason, rej.err)
	}
	if env.signerReads != 0 {
		t.Fatalf("no recompute below the height, got %d certifier reads", env.signerReads)
	}
}

func TestValidateRemoteBlock_RewardSplitOffAtZero(t *testing.T) {
	key := genKey(t)
	env := withRewardSplit(t, 0, boundAB)
	b := splitBlock(t, key, 5000, []config.FeeRecipient{{Addr: common.HexToAddress(addrA), Weight: 6}})
	if rej := receive(t, b); rej == nil || rej.reason != "feerecipients_unsupported" {
		t.Fatalf("height 0 = off: want feerecipients_unsupported, got %v", rej)
	}
	if rej := receive(t, splitBlock(t, key, 5000, nil)); rej != nil || env.signerReads != 0 {
		t.Fatalf("height 0 = off: empty split accepted with no recompute, got %v reads=%d", rej, env.signerReads)
	}
}

// Receive (R5) at and above the height: the split must equal the recompute.
func TestValidateRemoteBlock_RewardSplitAtHeight(t *testing.T) {
	key := genKey(t)
	env := withRewardSplit(t, 100, boundAB)

	for _, h := range []uint64{100, 101} {
		if rej := receive(t, splitBlock(t, key, h, expectedAB(t, env, h))); rej != nil {
			t.Fatalf("height %d: the built split must be accepted, got %s: %v", h, rej.reason, rej.err)
		}
	}

	tampered := expectedAB(t, env, 100)
	tampered[0].Weight++
	if rej := receive(t, splitBlock(t, key, 100, tampered)); rej == nil || rej.reason != "feerecipients_mismatch" || rej.localFault {
		t.Fatalf("tampered weight: want feerecipients_mismatch blamed on the block, got %v", rej)
	}
	redirected := expectedAB(t, env, 100)
	redirected[1].Addr = common.HexToAddress(addrC)
	if rej := receive(t, splitBlock(t, key, 100, redirected)); rej == nil || rej.reason != "feerecipients_mismatch" {
		t.Fatalf("redirected recipient: want feerecipients_mismatch, got %v", rej)
	}
	if rej := receive(t, splitBlock(t, key, 100, nil)); rej == nil || rej.reason != "feerecipients_mismatch" {
		t.Fatalf("empty split where one is expected: want feerecipients_mismatch, got %v", rej)
	}

	// Nobody bound: the expected split is empty, and an empty block matches.
	SetRewardAddressSource(func() (map[string]string, error) { return map[string]string{}, nil })
	if rej := receive(t, splitBlock(t, key, 100, nil)); rej != nil {
		t.Fatalf("no bound signer: empty split expected and accepted, got %s: %v", rej.reason, rej.err)
	}

	// A failure to read this node's own inputs refuses the block as a local
	// fault: the sender is not timed out for it (HandleReceivedBlockMessage).
	SetRewardAddressSource(nil)
	if rej := receive(t, splitBlock(t, key, 100, nil)); rej == nil || rej.reason != "feerecipients_underivable" || !rej.localFault {
		t.Fatalf("unset reward-address source: want local feerecipients_underivable, got %v", rej)
	}
	SetRewardAddressSource(func() (map[string]string, error) { return boundAB, nil })
	env.balanceErr = errors.New("db down")
	if rej := receive(t, splitBlock(t, key, 100, nil)); rej == nil || rej.reason != "feerecipients_underivable" || !rej.localFault {
		t.Fatalf("balance read error: want local feerecipients_underivable, got %v", rej)
	}
	env.balanceErr = nil
	env.signersErr = errors.New("db down")
	if rej := receive(t, splitBlock(t, key, 100, nil)); rej == nil || rej.reason != "feerecipients_prevcert" || !rej.localFault {
		t.Fatalf("certifier read error: want local feerecipients_prevcert, got %v", rej)
	}
}

// Live receive: a split recomputed while this node's own state moved (an apply
// of the same height ran, live or catch-up sync; another copy of the block was
// admitted; or the tip moved) is refused as a local fault, never blamed on the
// sender. With the inputs unchanged, a mismatch is still the block's fault.
func TestValidateRemoteBlock_RewardSplitRecomputeOvertakenByApply(t *testing.T) {
	cases := []struct {
		name string
		move func(t *testing.T, env *splitEnv, b *config.ZKBlock)
	}{
		{"tip advanced to N", func(_ *testing.T, env *splitEnv, _ *config.ZKBlock) { env.tip = 100 }},
		{"another copy admitted, tip not raised yet", func(_ *testing.T, _ *splitEnv, b *config.ZKBlock) { markMessageProcessed(zkBlockDedupID(b)) }},
		{"tip unreadable", func(_ *testing.T, env *splitEnv, _ *config.ZKBlock) {
			env.tip, env.tipErr = 99, errors.New("marker unreadable")
		}},
		// Catch-up sync (or any other apply of height N) runs: no dedup entry,
		// the tip stays N-1 until that apply finishes.
		{"apply of N running, no dedup entry, tip N-1", func(t *testing.T, _ *splitEnv, _ *config.ZKBlock) {
			t.Cleanup(DB_OPs.BeginBlockApply(100))
		}},
		{"apply of N started and finished during the check", func(_ *testing.T, _ *splitEnv, _ *config.ZKBlock) {
			DB_OPs.BeginBlockApply(100)()
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := genKey(t) // a fresh block per case: dedup entries persist across cases
			env := withRewardSplit(t, 100, boundAB)
			b := splitBlock(t, key, 100, expectedAB(t, env, 100))
			env.tip = 99
			// Linkage (tip == 99) has passed; during the recompute the first
			// copy's apply credits block 100 and moves this node's state.
			env.onBalanceRead = func() {
				env.onBalanceRead = nil
				env.balances[common.HexToAddress(addrA)] = wei(50)
				tc.move(t, env, b)
			}
			rej := receive(t, b)
			if rej == nil || rej.reason != "feerecipients_mismatch" || !rej.localFault {
				t.Fatalf("want a local feerecipients_mismatch (sender not at fault), got %v", rej)
			}
		})
	}

	t.Run("inputs unchanged: the block's fault", func(t *testing.T) {
		key := genKey(t)
		env := withRewardSplit(t, 100, boundAB)
		b := splitBlock(t, key, 100, expectedAB(t, env, 100))
		env.tip = 99
		env.balances[common.HexToAddress(addrA)] = wei(50)
		// An apply of another height running meanwhile does not excuse it.
		env.onBalanceRead = func() {
			env.onBalanceRead = nil
			t.Cleanup(DB_OPs.BeginBlockApply(99))
		}
		rej := receive(t, b)
		if rej == nil || rej.reason != "feerecipients_mismatch" || rej.localFault {
			t.Fatalf("want feerecipients_mismatch blamed on the block, got %v", rej)
		}
	})
}

// The split is weighted by the parent-state balance: build and check agree when
// they read the same state, and a node reading a balance one wei across a
// whole-JMDN boundary computes a different weight and rejects the block.
func TestRewardSplit_BuildMatchesRecomputeAcrossWholeJMDNBoundary(t *testing.T) {
	key := genKey(t)
	env := withRewardSplit(t, 100, boundAB)
	justBelow := new(big.Int).Sub(wei(3), big.NewInt(1))
	env.balances[common.HexToAddress(addrA)] = justBelow

	built, err := env.build(100)
	if err != nil {
		t.Fatal(err)
	}
	if built[0].Weight != 3 { // 1 + floor(2.999… JMDN)
		t.Fatalf("weight just below 3 JMDN: want 3, got %d", built[0].Weight)
	}
	if rej := receive(t, splitBlock(t, key, 100, built)); rej != nil {
		t.Fatalf("build and recompute over the same state must agree, got %s: %v", rej.reason, rej.err)
	}
	env.balances[common.HexToAddress(addrA)] = wei(3)
	if rej := receive(t, splitBlock(t, key, 100, built)); rej == nil || rej.reason != "feerecipients_mismatch" {
		t.Fatalf("a different parent state must give a different split, got %v", rej)
	}
}

// Catch-up sync applies the same rule by height: replaying history never
// recomputes below the height, and from it the recompute runs.
func TestSyncedBlock_RewardSplitByHeight(t *testing.T) {
	key := genKey(t)
	env := withRewardSplit(t, 100, boundAB)

	err := syncApplyChecks(t, splitBlock(t, key, 99, []config.FeeRecipient{{Addr: common.HexToAddress(addrA), Weight: 6}}))
	if err == nil || !strings.Contains(err.Error(), "below consensus.reward_split_from_height") {
		t.Fatalf("sync: non-empty split below the height must be refused, got %v", err)
	}
	if err := syncApplyChecks(t, splitBlock(t, key, 99, nil)); err != nil {
		t.Fatalf("sync: empty split below the height must pass, got %v", err)
	}
	if env.signerReads != 0 {
		t.Fatalf("sync: no recompute below the height, got %d certifier reads", env.signerReads)
	}

	if err := syncApplyChecks(t, splitBlock(t, key, 100, expectedAB(t, env, 100))); err != nil {
		t.Fatalf("sync: matching split at the height must pass, got %v", err)
	}
	if err := syncApplyChecks(t, splitBlock(t, key, 100, nil)); err == nil || !strings.Contains(err.Error(), "do not match the recomputed split") {
		t.Fatalf("sync: empty split where one is expected must be refused, got %v", err)
	}
	SetRewardAddressSource(nil)
	if err := syncApplyChecks(t, splitBlock(t, key, 100, nil)); err == nil || !strings.Contains(err.Error(), "cannot derive expected fee recipients") {
		t.Fatalf("sync: unset source must fail closed, got %v", err)
	}
}

// With committee anchoring configured, as ValidateRewardSplitConfig requires,
// every split block reads its reward addresses from the anchored snapshot of
// period(N-1) (AnchoredRewardAddressesForHeight), never from the live source,
// which stays unset here. Build, the receive path's two FeeRecipients steps
// (validateBlockContents before the certificate, checkFeeRecipients after it)
// and sync agree at H; once that period's anchor record is gone, every one of
// them fails closed (feerecipients_underivable on receive). The certificate
// step of validateRemoteBlock is left out: at an anchored height it is checked
// against the seated committee, covered by committee_anchor_test.go.
func TestRewardSplit_AnchoredRewardMapAtHeight(t *testing.T) {
	key := genKey(t)
	anchor := withAnchoring(t, 860) // first anchor 860, L = 20: heights >= 880 anchored
	snap := signedSnapshot(t, anchor.auth, 500, 5, 0)
	if err := RecordCommitteeAnchor(anchorBlockFor(t, 860, 900, snap)); err != nil {
		t.Fatal(err)
	}
	env := withRewardSplit(t, 885, nil) // live reward-address source UNSET
	env.signers = []config.CertSigner{{PeerID: "peer-000"}, {PeerID: "peer-002"}, {PeerID: "peer-not-in-snapshot"}}
	addr1, addr3 := common.HexToAddress(fmt.Sprintf("0x%040x", 1)), common.HexToAddress(fmt.Sprintf("0x%040x", 3))
	env.balances = map[common.Address]*big.Int{addr3: wei(7)}

	if _, handled, err := AnchoredRewardAddressesForHeight(884); !handled || err != nil {
		t.Fatalf("fixture: period of block 884 must be anchored (handled=%v err=%v)", handled, err)
	}
	built, err := env.build(885)
	if err != nil {
		t.Fatalf("build at H from the anchored map: %v", err)
	}
	want := []config.FeeRecipient{{Addr: addr1, Weight: 1}, {Addr: addr3, Weight: 8}}
	if !FeeRecipientsEqual(built, want) {
		t.Fatalf("build: want the anchored snapshot's addresses %+v, got %+v", want, built)
	}

	b := splitBlock(t, key, 885, built)
	if rej := validateBlockContents(context.Background(), b); rej != nil {
		t.Fatalf("receive (contents): %s: %v", rej.reason, rej.err)
	}
	if rej := checkFeeRecipients(b); rej != nil {
		t.Fatalf("receive (R5): the built split must match the recompute, got %s: %v", rej.reason, rej.err)
	}
	if err := syncApplyChecks(t, b); err != nil {
		t.Fatalf("sync: the built split must match the recompute, got %v", err)
	}
	tampered := splitBlock(t, key, 885, []config.FeeRecipient{{Addr: addr1, Weight: 1}})
	if rej := checkFeeRecipients(tampered); rej == nil || rej.reason != "feerecipients_mismatch" {
		t.Fatalf("receive: a split dropping a recipient must be refused, got %v", rej)
	}
	if err := syncApplyChecks(t, tampered); err == nil || !strings.Contains(err.Error(), "do not match the recomputed split") {
		t.Fatalf("sync: a split dropping a recipient must be refused, got %v", err)
	}

	// The anchor record of period(H-1) is gone (no memory, no KV, no stored
	// anchor block): no node may fall back to anything else.
	anchorMu.Lock()
	anchorRecords = map[uint64]*anchorRecord{}
	anchorMu.Unlock()
	anchor.mu.Lock()
	anchor.kv = map[uint64][]byte{}
	anchor.mu.Unlock()
	if _, err := env.build(885); err == nil || !errors.Is(err, ErrCommitteeAnchorMissing) {
		t.Fatalf("build: a missing anchor record must abort the proposal, got %v", err)
	}
	if rej := checkReceivedFeeRecipients(b); rej == nil || rej.reason != "feerecipients_underivable" || !rej.localFault {
		t.Fatalf("receive: a missing anchor record must give a local feerecipients_underivable, got %v", rej)
	}
	if err := syncApplyChecks(t, b); err == nil || !strings.Contains(err.Error(), "cannot derive expected fee recipients") {
		t.Fatalf("sync: a missing anchor record must fail closed, got %v", err)
	}
}

// withAnchorSchedule sets the committee-anchor schedule only (no records):
// enough for periodIsAnchored. First anchor at 860 with L = 20, so periods
// >= 44 (heights >= 880) are anchored.
func withAnchorSchedule(t *testing.T, activation uint64) {
	t.Helper()
	cfg := settings.Get()
	prevAct, prevL := cfg.Consensus.CommitteeAnchorActivationHeight, cfg.Consensus.CommitteeEpochBlocks
	cfg.Consensus.CommitteeAnchorActivationHeight = activation
	cfg.Consensus.CommitteeEpochBlocks = 20
	t.Cleanup(func() {
		cfg.Consensus.CommitteeAnchorActivationHeight = prevAct
		cfg.Consensus.CommitteeEpochBlocks = prevL
	})
}

func withCompactCertFrom(t *testing.T, from uint64) {
	t.Helper()
	prev := compactCertFromHeight
	compactCertFromHeight = func() uint64 { return from }
	t.Cleanup(func() { compactCertFromHeight = prev })
}

// withConfiguredRewardSplitFrom sets the configured height the boot check reads.
func withConfiguredRewardSplitFrom(t *testing.T, from uint64) {
	t.Helper()
	prev := configuredRewardSplitFromHeightFn
	configuredRewardSplitFromHeightFn = func() uint64 { return from }
	t.Cleanup(func() { configuredRewardSplitFromHeightFn = prev })
}

// The boot check: 0 passes; any other value is refused while activation is not
// available, even when every activation precondition holds.
func TestValidateRewardSplitConfig(t *testing.T) {
	setAllPreconditions(t)

	t.Run("off always passes", func(t *testing.T) {
		withConfiguredRewardSplitFrom(t, 0)
		withHeaderBindingFrom(t, 0)
		if err := ValidateRewardSplitConfig(); err != nil {
			t.Fatalf("0 must pass with nothing else configured: %v", err)
		}
	})
	for _, from := range []uint64{1, 881, 1000, ^uint64(0)} {
		t.Run(fmt.Sprintf("refused at %d", from), func(t *testing.T) {
			withConfiguredRewardSplitFrom(t, from)
			err := ValidateRewardSplitConfig()
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("consensus.reward_split_from_height %d", from)) ||
				!strings.Contains(err.Error(), "JMDN_CONSENSUS_REWARD_SPLIT_FROM_HEIGHT") ||
				!strings.Contains(err.Error(), "bound into consensus") {
				t.Fatalf("want a refusal naming the key, the env and the missing binding, got %v", err)
			}
		})
	}
	t.Run("the test seam does not reach the boot check", func(t *testing.T) {
		withConfiguredRewardSplitFrom(t, 1000)
		t.Cleanup(SetRewardSplitFromHeightForTest(0))
		if err := ValidateRewardSplitConfig(); err == nil {
			t.Fatal("the configured height must be refused whatever the effective seam says")
		}
	})
}

// setAllPreconditions configures everything validateRewardSplitPreconditions
// needs for H = 1000.
func setAllPreconditions(t *testing.T) {
	t.Helper()
	withHeaderBindingFrom(t, 900)
	withAnchorSchedule(t, 860)
	withCompactCertFrom(t, 900)
	prevV2, prevThebe, prevLinkage := CommitteeV2Enabled, thebeEnabledFn, EnforceBlockLinkage
	CommitteeV2Enabled = true
	thebeEnabledFn = func() bool { return true }
	EnforceBlockLinkage = true
	t.Cleanup(func() { CommitteeV2Enabled, thebeEnabledFn, EnforceBlockLinkage = prevV2, prevThebe, prevLinkage })
}

// The activation preconditions, checked by the boot check once activation is
// available (and by the PR that makes it available).
func TestValidateRewardSplitPreconditions(t *testing.T) {
	t.Run("all preconditions met", func(t *testing.T) {
		setAllPreconditions(t)
		if err := validateRewardSplitPreconditions(1000); err != nil {
			t.Fatalf("want pass, got %v", err)
		}
	})
	t.Run("lowest accepted height is one above every other height", func(t *testing.T) {
		setAllPreconditions(t)
		withHeaderBindingFrom(t, 881)
		withCompactCertFrom(t, 880)
		if err := validateRewardSplitPreconditions(881); err != nil { // 880 is the first anchored height
			t.Fatalf("H = 881 must pass, got %v", err)
		}
	})

	refusals := []struct {
		name, want string
		mutate     func(t *testing.T)
	}{
		{"block linkage off", "needs block linkage", func(t *testing.T) {
			prev := EnforceBlockLinkage
			EnforceBlockLinkage = false
			t.Cleanup(func() { EnforceBlockLinkage = prev })
		}},
		{"header binding off", "header_binding_from_height is 0", func(t *testing.T) { withHeaderBindingFrom(t, 0) }},
		{"below header binding", "below consensus.header_binding_from_height", func(t *testing.T) { withHeaderBindingFrom(t, 1001) }},
		{"anchoring off", "not chain-anchored", func(t *testing.T) { withAnchorSchedule(t, 0) }},
		{"period of H-1 not anchored", "not chain-anchored", func(t *testing.T) {
			// First anchor 1000: period 51 (heights >= 1020) anchored; 999 is not.
			withAnchorSchedule(t, 1000)
		}},
		{"compact certificates off", "compact_certificate_from_height is 0", func(t *testing.T) { withCompactCertFrom(t, 0) }},
		{"H-1 below compact certificates", "must be above consensus.compact_certificate_from_height", func(t *testing.T) { withCompactCertFrom(t, 1000) }},
		{"committee v2 off", "committee v2", func(t *testing.T) {
			prev := CommitteeV2Enabled
			CommitteeV2Enabled = false
			t.Cleanup(func() { CommitteeV2Enabled = prev })
		}},
		{"thebe off", "thebe.enabled", func(t *testing.T) {
			prev := thebeEnabledFn
			thebeEnabledFn = func() bool { return false }
			t.Cleanup(func() { thebeEnabledFn = prev })
		}},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			setAllPreconditions(t)
			tc.mutate(t)
			err := validateRewardSplitPreconditions(1000)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want refusal containing %q, got %v", tc.want, err)
			}
			if !strings.Contains(err.Error(), "consensus.reward_split_from_height 1000") {
				t.Fatalf("refusal must name the key and its value: %v", err)
			}
		})
	}
}
