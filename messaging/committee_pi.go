package messaging

// Seed v2 pi (W2): the sequencer's unique signature over (chain, height,
// draw), carried in every proposal from consensus.seed_v2_from_height on.
//
//	pi(h, d) = BLS_sign(sk_seq, SHA256(len:"jmdt/committee-vrf/v1" || u64:chain || u64:h || u64:d))
//	d        = DrawIndex(period)  (floor(period/10) for "band", period for "period")
//
// pi is the input that makes the committee draw unpredictable: no one
// without the sequencer's key can compute the seed before pi is published,
// and the sequencer has no choice either, because a BLS signature is unique
// (one valid canonical signature per key and message) and its key is pinned
// (consensus.sequencer_bls_pub) before the epoch entropy is known.
//
// pi authenticates itself against the pinned key, so it needs no hash
// binding and may come from anywhere: the proposal, a prepare certificate or
// a timeout certificate. Every verified pi goes into a small per-height store
// that the committee source reads (seed v2, committee_v2.go); a committee
// whose pi this node has not seen cannot be built (fail closed).

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"

	"gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	"gossipnode/config"
	"gossipnode/config/settings"

	"github.com/JupiterMetaLabs/avc/committee"
)

var (
	// ErrNoCommitteePi: a seed v2 committee was needed for a (height, draw)
	// whose pi this node has not seen.
	ErrNoCommitteePi = errors.New("seed v2: no verified pi for this height and draw (fail closed)")
	// ErrNotSequencerKey: this node's BLS key is not the pinned sequencer key,
	// so it cannot sign pi.
	ErrNotSequencerKey = errors.New("seed v2: this node's BLS key is not consensus.sequencer_bls_pub")
)

// seedV2FromHeight is consensus.seed_v2_from_height; a seam for tests.
var seedV2FromHeight = func() uint64 {
	if !settings.IsLoaded() {
		return 0
	}
	return settings.Get().Consensus.SeedV2FromHeight
}

// SetSeedV2FromHeightForTest makes seed v2 active from height from (0 = off)
// and returns the previous value; for tests in other packages.
func SetSeedV2FromHeightForTest(from uint64) func() {
	prev := seedV2FromHeight
	seedV2FromHeight = func() uint64 { return from }
	return func() { seedV2FromHeight = prev }
}

// SetSequencerKeyForTest makes this node the pinned sequencer with key
// (priv, pub) and returns a restore function; for tests in other packages.
func SetSequencerKeyForTest(priv, pub []byte) func() {
	prevPub, prevKey := sequencerBLSPub, loadRevealBLSKey
	sequencerBLSPub = func() ([]byte, error) { return pub, nil }
	loadRevealBLSKey = func() ([]byte, []byte, error) { return priv, pub, nil }
	return func() { sequencerBLSPub, loadRevealBLSKey = prevPub, prevKey }
}

// SeedV2Active reports whether height is under seed v2 (pi required).
func SeedV2Active(height uint64) bool {
	from := seedV2FromHeight()
	return from > 0 && height >= from
}

// seedV2Band reports whether the draw index is the band (the default).
var seedV2Band = func() bool {
	if !settings.IsLoaded() {
		return true
	}
	return !strings.EqualFold(strings.TrimSpace(settings.Get().Consensus.SeedV2Draw), "period")
}

// SeedV2Draw is the draw index of period.
func SeedV2Draw(period uint64) uint64 { return committee.DrawIndex(period, seedV2Band()) }

// sequencerBLSPub is the pinned sequencer key; a seam for tests.
var sequencerBLSPub = func() ([]byte, error) {
	if !settings.IsLoaded() {
		return nil, committee.ErrNoSequencerKey
	}
	return decodeSequencerBLSPub(settings.Get().Consensus.SequencerBLSPub)
}

func decodeSequencerBLSPub(s string) ([]byte, error) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "0x")
	if s == "" {
		return nil, committee.ErrNoSequencerKey
	}
	pub, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("consensus.sequencer_bls_pub: %w", err)
	}
	return pub, nil
}

// piChainID is the chain id pi is bound to; a seam for tests.
var piChainID = BLS_Signer.DomainChainID

// ---------------------------------------------------------------------------
// Store of verified pi, by (height, draw)
// ---------------------------------------------------------------------------

type piKey struct{ height, draw uint64 }

// maxPiHeights bounds the store: pi of heights more than this far below the
// newest one seen are dropped (a committee that old is read from the stored
// block, whose pi is persisted with it).
const maxPiHeights = 64

var piStore = struct {
	sync.RWMutex
	by     map[piKey][]byte
	newest uint64
}{by: map[piKey][]byte{}}

func rememberPi(height, draw uint64, pi []byte) {
	piStore.Lock()
	defer piStore.Unlock()
	piStore.by[piKey{height, draw}] = append([]byte(nil), pi...)
	if height > piStore.newest {
		piStore.newest = height
		for k := range piStore.by {
			if k.height+maxPiHeights < piStore.newest {
				delete(piStore.by, k)
			}
		}
	}
}

// CommitteePiFor returns the verified pi for (height, period), or
// ErrNoCommitteePi.
func CommitteePiFor(height, period uint64) ([]byte, error) {
	draw := SeedV2Draw(period)
	piStore.RLock()
	pi := piStore.by[piKey{height, draw}]
	piStore.RUnlock()
	if len(pi) == 0 {
		return nil, fmt.Errorf("%w: height %d period %d (draw %d)", ErrNoCommitteePi, height, period, draw)
	}
	return pi, nil
}

// ---------------------------------------------------------------------------
// Sign and verify
// ---------------------------------------------------------------------------

// VerifyCommitteePi checks pi for (height, period) against the pinned
// sequencer key and, when it verifies, remembers it for the committee draw.
func VerifyCommitteePi(height, period uint64, pi []byte) error {
	if len(pi) == 0 {
		return fmt.Errorf("seed v2: missing pi at height %d period %d", height, period)
	}
	pub, err := sequencerBLSPub()
	if err != nil {
		return err
	}
	draw := SeedV2Draw(period)
	if err := committee.VerifyCommitteeVRF(pub, piChainID(), height, draw, pi); err != nil {
		return fmt.Errorf("seed v2: %w", err)
	}
	rememberPi(height, draw, pi)
	return nil
}

// LearnCommitteePi is VerifyCommitteePi for pi carried in certificates: an
// empty pi, or one below seed v2, is ignored; a bad one is an error.
func LearnCommitteePi(height, period uint64, pi []byte) error {
	if len(pi) == 0 || !SeedV2Active(height) {
		return nil
	}
	return VerifyCommitteePi(height, period, pi)
}

// SignCommitteePi signs pi for (height, period) with this node's BLS key,
// after checking that key is the pinned sequencer key, and remembers it.
func SignCommitteePi(height, period uint64) ([]byte, error) {
	pub, err := sequencerBLSPub()
	if err != nil {
		return nil, err
	}
	priv, own, err := loadRevealBLSKey()
	if err != nil {
		return nil, fmt.Errorf("seed v2: loading BLS key: %w", err)
	}
	if !bytes.Equal(own, pub) {
		return nil, ErrNotSequencerKey
	}
	draw := SeedV2Draw(period)
	pi, err := committee.SignCommitteeVRF(priv, piChainID(), height, draw)
	if err != nil {
		return nil, fmt.Errorf("seed v2: %w", err)
	}
	rememberPi(height, draw, pi)
	return pi, nil
}

// StampCommitteePi sets b.CommitteePi for its height and period: pi from
// seed_v2_from_height on, empty below. The sequencer calls it once Period is
// final.
func StampCommitteePi(b *config.ZKBlock) error {
	if !SeedV2Active(b.BlockNumber) {
		b.CommitteePi = nil
		return nil
	}
	pi, err := SignCommitteePi(b.BlockNumber, b.Period)
	if err != nil {
		return fmt.Errorf("stamp pi for block %d period %d: %w", b.BlockNumber, b.Period, err)
	}
	b.CommitteePi = pi
	return nil
}

// CheckBlockPi is the receive-path rule: from seed_v2_from_height on a block
// must carry the valid pi for its height and period; below it, none.
func CheckBlockPi(b *config.ZKBlock) error {
	if b == nil {
		return nil
	}
	if !SeedV2Active(b.BlockNumber) {
		if len(b.CommitteePi) != 0 {
			return fmt.Errorf("block %d carries pi below seed_v2_from_height", b.BlockNumber)
		}
		return nil
	}
	return VerifyCommitteePi(b.BlockNumber, b.Period, b.CommitteePi)
}

// SequencerBLSPubDigest is the SHA-256 (hex) of the configured sequencer key,
// "" when none is set. Printed at startup so operators can check that every
// node carries the same key: a node with a different key cannot rebuild the
// committees and is cut out of consensus (it cannot cause a second final
// block). Changing the key is a coordinated config change at an activation
// height, like the locking parameters (docs/finality.md §6).
func SequencerBLSPubDigest() string {
	if !settings.IsLoaded() {
		return ""
	}
	pub, err := decodeSequencerBLSPub(settings.Get().Consensus.SequencerBLSPub)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:])
}

// SeedV2StartupLine is the boot line with every seed v2 parameter that must
// be the same on every node (a node with a different value cannot rebuild
// the committees): the activation height, the draw mode and the sequencer
// key's SHA-256. "" when seed v2 is off and no key is set.
func SeedV2StartupLine() string {
	if !settings.IsLoaded() {
		return ""
	}
	c := settings.Get().Consensus
	digest := SequencerBLSPubDigest()
	if c.SeedV2FromHeight == 0 && digest == "" {
		return ""
	}
	draw := "band"
	if !seedV2Band() {
		draw = "period"
	}
	return fmt.Sprintf("seed v2: seed_v2_from_height=%d seed_v2_draw=%s sequencer_bls_pub_sha256=%s (all must be the same on every node)",
		c.SeedV2FromHeight, draw, digest)
}

// ValidateSeedV2Config is the startup check: seed v2 needs the pinned
// sequencer key (a valid BLS public key) and a known draw mode.
func ValidateSeedV2Config() error {
	if !settings.IsLoaded() {
		return nil
	}
	c := settings.Get().Consensus
	if d := strings.ToLower(strings.TrimSpace(c.SeedV2Draw)); d != "" && d != "band" && d != "period" {
		return fmt.Errorf("consensus.seed_v2_draw must be \"band\" or \"period\", got %q", c.SeedV2Draw)
	}
	if c.SeedV2FromHeight == 0 {
		return nil
	}
	pub, err := decodeSequencerBLSPub(c.SequencerBLSPub)
	if err != nil {
		return fmt.Errorf("consensus.seed_v2_from_height requires consensus.sequencer_bls_pub: %w", err)
	}
	if err := committee.CheckSequencerKey(pub); err != nil {
		return fmt.Errorf("consensus.sequencer_bls_pub: %w", err)
	}
	return nil
}
