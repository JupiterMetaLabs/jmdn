package messaging

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"gossipnode/config"
	"gossipnode/config/settings"
	"gossipnode/internal/locking"

	"github.com/JupiterMetaLabs/avc/committee"
)

// withPi makes this node the pinned sequencer (key from seed), turns seed v2
// on from height from, uses the band draw, and empties the pi store.
func withPi(t *testing.T, from uint64) (priv []byte, pub []byte) {
	t.Helper()
	priv, pubHex := testBLSKey(t, "w2-sequencer")
	pub, _ = hex.DecodeString(pubHex)
	prevPub, prevKey, prevBand, prevChain := sequencerBLSPub, loadRevealBLSKey, seedV2Band, piChainID
	restore := SetSeedV2FromHeightForTest(from)
	sequencerBLSPub = func() ([]byte, error) { return pub, nil }
	loadRevealBLSKey = func() ([]byte, []byte, error) { return priv, pub, nil }
	seedV2Band = func() bool { return true }
	piChainID = func() uint64 { return 7000700 }
	resetPiStoreForTest()
	t.Cleanup(func() {
		restore()
		sequencerBLSPub, loadRevealBLSKey, seedV2Band, piChainID = prevPub, prevKey, prevBand, prevChain
		resetPiStoreForTest()
	})
	return priv, pub
}

func TestCommitteePi_SignVerifyAndStore(t *testing.T) {
	withPi(t, 100)
	pi, err := SignCommitteePi(120, 3)
	if err != nil {
		t.Fatal(err)
	}
	resetPiStoreForTest()
	if _, err := CommitteePiFor(120, 3); !errors.Is(err, ErrNoCommitteePi) {
		t.Fatalf("unseen pi must fail closed, got %v", err)
	}
	if err := VerifyCommitteePi(120, 3, pi); err != nil {
		t.Fatalf("valid pi refused: %v", err)
	}
	// Band draw: periods 0..9 share pi; period 10 does not.
	if got, err := CommitteePiFor(120, 7); err != nil || string(got) != string(pi) {
		t.Fatalf("periods of one band share pi (err=%v)", err)
	}
	if VerifyCommitteePi(120, 10, pi) == nil {
		t.Fatal("pi of band 0 must not verify for band 1")
	}
	if VerifyCommitteePi(121, 3, pi) == nil {
		t.Fatal("pi must not verify at another height")
	}
	if VerifyCommitteePi(120, 3, nil) == nil {
		t.Fatal("missing pi must be refused")
	}
}

func TestCommitteePi_OnlyThePinnedKeySigns(t *testing.T) {
	withPi(t, 100)
	other, otherHex := testBLSKey(t, "not-the-sequencer")
	otherPub, _ := hex.DecodeString(otherHex)
	loadRevealBLSKey = func() ([]byte, []byte, error) { return other, otherPub, nil }
	if _, err := SignCommitteePi(120, 0); !errors.Is(err, ErrNotSequencerKey) {
		t.Fatalf("a node that is not the pinned sequencer must not sign pi, got %v", err)
	}
	forged, err := committee.SignCommitteeVRF(other, 7000700, 120, 0)
	if err != nil {
		t.Fatal(err)
	}
	if VerifyCommitteePi(120, 0, forged) == nil {
		t.Fatal("pi signed by another key must be refused")
	}
}

func TestStampAndCheckBlockPi(t *testing.T) {
	withPi(t, 100)
	below := &config.ZKBlock{BlockNumber: 99, Period: 2}
	if err := StampCommitteePi(below); err != nil || below.CommitteePi != nil {
		t.Fatalf("below seed v2 no pi is stamped (err=%v)", err)
	}
	if err := CheckBlockPi(below); err != nil {
		t.Fatal(err)
	}
	below.CommitteePi = []byte{1}
	if CheckBlockPi(below) == nil {
		t.Fatal("pi below seed v2 must be refused")
	}

	b := &config.ZKBlock{BlockNumber: 100, Period: 12}
	if err := StampCommitteePi(b); err != nil || len(b.CommitteePi) == 0 {
		t.Fatalf("stamp: %v", err)
	}
	if err := CheckBlockPi(b); err != nil {
		t.Fatalf("a stamped block must pass: %v", err)
	}
	b.Period = 25 // another band, same pi
	if CheckBlockPi(b) == nil {
		t.Fatal("pi of another period's band must be refused")
	}
	b.Period, b.CommitteePi = 12, nil
	if CheckBlockPi(b) == nil {
		t.Fatal("missing pi at seed v2 must be refused")
	}
}

func TestLockingVerifier_LearnsPiFromCertificates(t *testing.T) {
	withPi(t, 100)
	pi, _ := SignCommitteePi(120, 4)
	resetPiStoreForTest()
	v := LockingVerifier(nil)
	if v.LearnPi == nil {
		t.Fatal("the locking verifier must learn pi from certificates")
	}
	// A bad pi stops verification before the committee is built.
	bad := append([]byte(nil), pi...)
	bad[3] ^= 1
	if _, err := v.VerifyTC(&locking.TC{Height: 120, Period: 4, Pi: bad}); err == nil {
		t.Fatal("a TC with a bad pi must be refused")
	}
	if err := v.VerifyPQC(&locking.PQC{Height: 120, Period: 4, Pi: bad}); err == nil {
		t.Fatal("a PQC with a bad pi must be refused")
	}
	// A good pi is learnt even though this verifier has no committee here.
	_ = v.VerifyPQC(&locking.PQC{Height: 120, Period: 4, Pi: pi})
	if _, err := CommitteePiFor(120, 4); err != nil {
		t.Fatalf("a valid pi in a certificate must be remembered: %v", err)
	}
	// Below seed v2 a carried pi is ignored.
	if err := LearnCommitteePi(99, 0, bad); err != nil {
		t.Fatalf("below seed v2 pi is ignored: %v", err)
	}
}

func TestDecodeSequencerBLSPub(t *testing.T) {
	_, pubHex := testBLSKey(t, "w2-sequencer")
	for _, s := range []string{pubHex, "0x" + pubHex, " " + pubHex + " "} {
		pub, err := decodeSequencerBLSPub(s)
		if err != nil || committee.CheckSequencerKey(pub) != nil {
			t.Fatalf("%q: %v", s, err)
		}
	}
	if _, err := decodeSequencerBLSPub(""); !errors.Is(err, committee.ErrNoSequencerKey) {
		t.Fatal("empty key must be ErrNoSequencerKey")
	}
	if _, err := decodeSequencerBLSPub("zz"); err == nil {
		t.Fatal("non-hex key must fail")
	}
}

func TestSequencerBLSPubDigest(t *testing.T) {
	cfg := settings.Get()
	prev := cfg.Consensus.SequencerBLSPub
	t.Cleanup(func() { cfg.Consensus.SequencerBLSPub = prev })
	_, pubHex := testBLSKey(t, "w2-sequencer")
	cfg.Consensus.SequencerBLSPub = ""
	if SequencerBLSPubDigest() != "" {
		t.Fatal("no key, no digest")
	}
	cfg.Consensus.SequencerBLSPub = pubHex
	a := SequencerBLSPubDigest()
	cfg.Consensus.SequencerBLSPub = "0x" + strings.ToUpper(pubHex)
	if a == "" || len(a) != 64 || SequencerBLSPubDigest() != a {
		t.Fatalf("the digest must be of the key bytes, not the spelling: %q", a)
	}
}

func TestPiStore_DropsOldHeights(t *testing.T) {
	resetPiStoreForTest()
	t.Cleanup(resetPiStoreForTest)
	rememberPi(10, 0, []byte{1})
	rememberPi(10+maxPiHeights+1, 0, []byte{2})
	piStore.RLock()
	_, kept := piStore.by[piKey{10, 0}]
	piStore.RUnlock()
	if kept {
		t.Fatal("pi far below the newest height must be dropped")
	}
}

func TestValidateSeedV2Config(t *testing.T) {
	cfg := settings.Get()
	prev := cfg.Consensus
	t.Cleanup(func() { cfg.Consensus = prev })
	_, pubHex := testBLSKey(t, "w2-sequencer")

	cfg.Consensus.SeedV2FromHeight, cfg.Consensus.SequencerBLSPub, cfg.Consensus.SeedV2Draw = 0, "", "band"
	if err := ValidateSeedV2Config(); err != nil {
		t.Fatalf("off must pass: %v", err)
	}
	cfg.Consensus.SeedV2FromHeight = 1000
	if ValidateSeedV2Config() == nil {
		t.Error("seed v2 without the sequencer key must be refused")
	}
	cfg.Consensus.SequencerBLSPub = "00" + pubHex[2:]
	if ValidateSeedV2Config() == nil {
		t.Error("an invalid sequencer key must be refused")
	}
	cfg.Consensus.SequencerBLSPub = pubHex
	if err := ValidateSeedV2Config(); err != nil {
		t.Errorf("valid config refused: %v", err)
	}
	cfg.Consensus.SeedV2Draw = "hour"
	if ValidateSeedV2Config() == nil {
		t.Error("an unknown draw mode must be refused")
	}
}

// resetPiStoreForTest empties the store.
func resetPiStoreForTest() {
	piStore.Lock()
	piStore.by = map[piKey][]byte{}
	piStore.newest = 0
	piStore.Unlock()
}

func TestSeedV2StartupLine(t *testing.T) {
	cfg := settings.Get()
	prev := cfg.Consensus
	t.Cleanup(func() { cfg.Consensus = prev })
	cfg.Consensus.SeedV2FromHeight, cfg.Consensus.SequencerBLSPub, cfg.Consensus.SeedV2Draw = 0, "", "band"
	if SeedV2StartupLine() != "" {
		t.Fatal("seed v2 off and no key: no line")
	}
	_, pubHex := testBLSKey(t, "w2-sequencer")
	cfg.Consensus.SeedV2FromHeight, cfg.Consensus.SequencerBLSPub, cfg.Consensus.SeedV2Draw = 5000, pubHex, "period"
	line := SeedV2StartupLine()
	for _, want := range []string{"seed_v2_from_height=5000", "seed_v2_draw=period", "sequencer_bls_pub_sha256=" + SequencerBLSPubDigest()} {
		if !strings.Contains(line, want) {
			t.Errorf("startup line %q lacks %q", line, want)
		}
	}
}
