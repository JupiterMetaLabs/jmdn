package messaging

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"gossipnode/config"

	"github.com/ethereum/go-ethereum/common"
)

// signerPoolEnv runs the reward split over the real PrevBlockCertSigners: block
// 900's stored certificate is a full vote list (6 YES from an anchored pool of
// 7, all verifying), compact certificates are on from 900, and the anchored
// pool read the reward rule checks the signers against is scripted. peer-01
// and peer-02 have bound reward addresses.
type signerPoolEnv struct {
	f           *certFixture
	poolErr     error // pool read returns (nil, true, poolErr)
	poolMissing bool  // pool read returns (nil, false, nil)
	poolReads   int
	signerReads int // calls of PrevBlockCertSigners
}

var errPoolRead = errors.New("kv down")

func withSplitOverStoredCert(t *testing.T, splitFrom uint64) *signerPoolEnv {
	t.Helper()
	f := newCertFixture(t, 7, 900) // its cleanup restores the pool seam and compactCertFromHeight
	full, err := json.Marshal(f.votes(t, 6, 1))
	if err != nil {
		t.Fatal(err)
	}
	f.block.CommitteeCertificate = string(full)
	env := &signerPoolEnv{f: f}

	compactCertFromHeight = func() uint64 { return 900 }
	compactCertPoolFn = func(uint64) (map[string]string, bool, error) {
		env.poolReads++
		if env.poolErr != nil {
			return nil, true, env.poolErr
		}
		if env.poolMissing {
			return nil, false, nil
		}
		return f.pool, true, nil
	}

	prevHeader := prevBlockHeaderFn
	prevBlockHeaderFn = func(n uint64) (*config.ZKBlock, error) {
		if n != 900 {
			return nil, fmt.Errorf("test: no block %d", n)
		}
		b := *f.block
		return &b, nil
	}
	t.Cleanup(func() { prevBlockHeaderFn = prevHeader })

	t.Cleanup(SetRewardSplitFromHeightForTest(splitFrom))
	t.Cleanup(SetFeeRecipientInputsForTest(
		func(prev uint64) ([]config.CertSigner, error) {
			env.signerReads++
			return PrevBlockCertSigners(prev)
		},
		func(common.Address) (*big.Int, error) { return new(big.Int), nil },
		func() (uint64, error) { return 900, nil },
	))

	rewardAddrSourceMu.RLock()
	prevSource := rewardAddrSource
	rewardAddrSourceMu.RUnlock()
	t.Cleanup(func() { SetRewardAddressSource(prevSource) })
	SetRewardAddressSource(func() (map[string]string, error) {
		return map[string]string{"peer-01": addrA, "peer-02": addrB}, nil
	})
	return env
}

// From compact_certificate_from_height the reward rule needs the anchored pool.
// When it cannot be read (read error, or an anchored period whose pool is not
// found), the stored full list is an error, never paid by the lenient rule.
// Below that height, or in a period that is not anchored, nothing changes.
func TestStrictRewardSigners_FailsClosedOnPoolRead(t *testing.T) {
	env := withSplitOverStoredCert(t, 0)

	got, err := PrevBlockCertSigners(900)
	if err != nil || len(got) != 6 {
		t.Fatalf("pool readable: want the 6 verified YES voters, got %d, %v", len(got), err)
	}

	env.poolErr = errPoolRead
	got, err = PrevBlockCertSigners(900)
	if err == nil || got != nil || !errors.Is(err, errPoolRead) || !strings.Contains(err.Error(), "reading the anchored pool") {
		t.Fatalf("pool read error: want an error wrapping it, got %d signers, %v", len(got), err)
	}
	env.poolErr = nil

	// Not found in a period that must be anchored (first anchor 860, L = 20:
	// heights >= 880 are anchored).
	withAnchorSchedule(t, 860)
	env.poolMissing = true
	got, err = PrevBlockCertSigners(900)
	if err == nil || got != nil || !errors.Is(err, ErrCommitteeAnchorMissing) {
		t.Fatalf("anchored period with no pool: want ErrCommitteeAnchorMissing, got %d signers, %v", len(got), err)
	}
	env.poolMissing = false

	// Below compact_certificate_from_height: no pool read, every Agree entry
	// paid, as before.
	env.poolErr = errPoolRead
	compactCertFromHeight = func() uint64 { return 901 }
	reads := env.poolReads
	got, err = PrevBlockCertSigners(900)
	if err != nil || len(got) != 6 || env.poolReads != reads {
		t.Fatalf("below the compact height: want the lenient set with no pool read, got %d, %v, reads %d", len(got), err, env.poolReads-reads)
	}
	compactCertFromHeight = func() uint64 { return 900 }
	env.poolErr = nil
}

// The production resolver: with anchoring configured and no anchor record for
// the period (memory, KV and anchor block all empty), the reward rule fails
// closed with ErrCommitteeAnchorMissing.
func TestStrictRewardSigners_MissingAnchorRecord(t *testing.T) {
	withSplitOverStoredCert(t, 0)
	withAnchoring(t, 860)
	compactCertPoolFn = func(h uint64) (map[string]string, bool, error) { return AnchoredPoolForHeight(h, false) }
	if _, err := PrevBlockCertSigners(900); err == nil || !errors.Is(err, ErrCommitteeAnchorMissing) {
		t.Fatalf("missing anchor record: want ErrCommitteeAnchorMissing, got %v", err)
	}
}

// A period that is not anchored keeps the lenient rule (no anchoring
// configured, pool not handled).
func TestStrictRewardSigners_UnanchoredPeriodUnchanged(t *testing.T) {
	env := withSplitOverStoredCert(t, 0)
	env.poolMissing = true
	got, err := PrevBlockCertSigners(900)
	if err != nil || len(got) != 6 {
		t.Fatalf("unanchored period: want the lenient set, got %d, %v", len(got), err)
	}
}

// At the split height, a signer pool that cannot be read stops every path
// with the real cause: the sequencer refuses the proposal, live receive
// rejects with feerecipients_prevcert, and sync fails closed (not "mismatch").
func TestRewardSplit_SignerPoolUnreadableFailsClosed(t *testing.T) {
	key := genKey(t)
	env := withSplitOverStoredCert(t, 901)

	built, err := ProposalFeeRecipients(901)
	if err != nil || len(built) != 2 {
		t.Fatalf("pool readable: want a two-recipient split, got %+v, %v", built, err)
	}
	b := splitBlock(t, key, 901, built)
	if rej := receive(t, b); rej != nil {
		t.Fatalf("pool readable: receive must accept the built split, got %s: %v", rej.reason, rej.err)
	}
	if err := syncApplyChecks(t, b); err != nil {
		t.Fatalf("pool readable: sync must accept the built split, got %v", err)
	}

	env.poolErr = errPoolRead
	if fr, err := ProposalFeeRecipients(901); err == nil || fr != nil || !errors.Is(err, errPoolRead) ||
		!strings.Contains(err.Error(), "reading prev-block certifiers for block 901") {
		t.Fatalf("build: a pool read error must refuse the proposal, got %+v, %v", fr, err)
	}
	if rej := receive(t, b); rej == nil || rej.reason != "feerecipients_prevcert" || !rej.localFault || !strings.Contains(rej.err.Error(), "kv down") {
		t.Fatalf("receive: want a local feerecipients_prevcert naming the read error, got %v", rej)
	}
	err = syncApplyChecks(t, b)
	if err == nil || !strings.Contains(err.Error(), "cannot read previous block's certifiers") ||
		!strings.Contains(err.Error(), "kv down") || strings.Contains(err.Error(), "do not match") {
		t.Fatalf("sync: want a failure naming the read error, got %v", err)
	}
	env.poolErr = nil

	// Pool not found in an anchored period. With anchoring configured the
	// certificate step of validateRemoteBlock checks the seated committee
	// (committee_anchor_test.go), so the receive and sync FeeRecipients steps
	// are called directly, as TestRewardSplit_AnchoredRewardMapAtHeight does.
	withAnchorSchedule(t, 860)
	env.poolMissing = true
	if fr, err := ProposalFeeRecipients(901); err == nil || fr != nil || !errors.Is(err, ErrCommitteeAnchorMissing) {
		t.Fatalf("build: a missing pool must refuse the proposal, got %+v, %v", fr, err)
	}
	if rej := checkReceivedFeeRecipients(b); rej == nil || rej.reason != "feerecipients_prevcert" || !rej.localFault ||
		!strings.Contains(rej.err.Error(), ErrCommitteeAnchorMissing.Error()) {
		t.Fatalf("receive: want a local feerecipients_prevcert naming the missing pool, got %v", rej)
	}
	resetEquivocation()
	if err := FinalizeSyncedBlockChecks(b); err == nil || !strings.Contains(err.Error(), ErrCommitteeAnchorMissing.Error()) {
		t.Fatalf("sync: want a failure naming the missing pool, got %v", err)
	}
}

// With the split off (height 0) or the block below the split height, the same
// pool error changes nothing: no certifier or pool read, an empty split built
// and accepted, a non-empty one refused as before (feerecipients_unsupported).
func TestRewardSplit_SignerPoolErrorInertWhenSplitOff(t *testing.T) {
	key := genKey(t)
	for _, from := range []uint64{0, 1000} {
		t.Run(fmt.Sprintf("reward_split_from_height=%d", from), func(t *testing.T) {
			env := withSplitOverStoredCert(t, from)
			env.poolErr = errPoolRead

			if fr, err := ProposalFeeRecipients(901); err != nil || fr != nil {
				t.Fatalf("build: want no split and no error, got %+v, %v", fr, err)
			}
			if rej := receive(t, splitBlock(t, key, 901, nil)); rej != nil {
				t.Fatalf("receive: empty split must be accepted, got %s: %v", rej.reason, rej.err)
			}
			nonEmpty := splitBlock(t, key, 901, []config.FeeRecipient{{Addr: common.HexToAddress(addrA), Weight: 1}})
			if rej := receive(t, nonEmpty); rej == nil || rej.reason != "feerecipients_unsupported" {
				t.Fatalf("receive: non-empty split must give feerecipients_unsupported, got %v", rej)
			}
			if err := syncApplyChecks(t, splitBlock(t, key, 901, nil)); err != nil {
				t.Fatalf("sync: empty split must pass, got %v", err)
			}
			if env.signerReads != 0 || env.poolReads != 0 {
				t.Fatalf("nothing may be read: certifier reads %d, pool reads %d", env.signerReads, env.poolReads)
			}
		})
	}
}
