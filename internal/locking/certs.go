package locking

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Vote is one member's signature in a certificate.
type Vote struct {
	Signer string `json:"signer"` // libp2p peer ID
	Sig    []byte `json:"sig"`
}

// PQC is a prepare certificate: a quorum of the committee seated for
// (Height, Period) signed PREPARE for one block.
type PQC struct {
	Height        uint64 `json:"height"`
	Period        uint64 `json:"period"`
	BlockHash     string `json:"block_hash"`
	ConsensusHash string `json:"consensus_hash"`
	Votes         []Vote `json:"votes"`
	// Pi is the seed v2 committee-draw input for (Height, Period) (W2,
	// messaging/committee_pi.go), so a node can rebuild the committee that
	// signed this certificate. Not covered by any vote: pi verifies itself
	// against the pinned sequencer key, and only one value does. Empty below
	// seed_v2_from_height.
	Pi []byte `json:"pi,omitempty"`
}

// BlockID is the certified block's identity.
func (q *PQC) BlockID() string { return BlockID(q.BlockHash, q.ConsensusHash) }

// Timeout is one member's TIMEOUT for (Height, Period), carrying the highest
// prepare certificate it holds (nil if none).
type Timeout struct {
	Signer  string `json:"signer"`
	Height  uint64 `json:"height"`
	Period  uint64 `json:"period"`
	HighPQC *PQC   `json:"high_pqc,omitempty"`
	Sig     []byte `json:"sig"`
}

// TC is a timeout certificate: a quorum of the committee seated for
// (Height, Period) timed out of it.
type TC struct {
	Height   uint64    `json:"height"`
	Period   uint64    `json:"period"`
	Timeouts []Timeout `json:"timeouts"`
	// Pi is the seed v2 committee-draw input for (Height, Period); see PQC.Pi.
	Pi []byte `json:"pi,omitempty"`
}

// Committee is the set seated for one (height, period): peer ID -> BLS public
// key.
type Committee struct {
	Members map[string][]byte
}

// Quorum is ceil(2n/3), which is 2f+1 for n = 3f+1. This MUST stay equal to
// the fleet's shared supermajority, AVC/BFT/bft.QuorumThreshold(n) (and
// messaging.ByzantineQuorum) — the certificate verifier and the BFT engine
// have to apply the same threshold or a certificate one accepts the other
// rejects. internal/locking is a leaf package (no gossipnode imports), so it
// keeps its own copy of the one-line formula rather than importing bft;
// quorum_test.go pins the values so the two cannot drift silently. (#9)
func (c Committee) Quorum() int {
	n := len(c.Members)
	return (2*n + 2) / 3
}

// CommitteeSource returns the committee seated for (height, period). It must
// be the same function on every node (seed-anchored committee selection).
type CommitteeSource func(height, period uint64) (Committee, error)

// SigVerifier checks one BLS signature.
type SigVerifier func(pub, msg, sig []byte) error

// Verifier checks certificates for one chain.
type Verifier struct {
	ChainID   uint64
	Committee CommitteeSource
	Verify    SigVerifier
	// LearnPi, when set, is given the Pi a certificate carries before its
	// committee is built (seed v2: the committee depends on it). It returns an
	// error for a pi that does not verify; an empty pi is the caller's to
	// accept or not (the committee source fails closed without one).
	LearnPi func(height, period uint64, pi []byte) error
}

// learnPi passes a certificate's Pi to LearnPi.
func (v Verifier) learnPi(height, period uint64, pi []byte) error {
	if v.LearnPi == nil {
		return nil
	}
	if err := v.LearnPi(height, period, pi); err != nil {
		return fmt.Errorf("locking: certificate h=%d p=%d: %w", height, period, err)
	}
	return nil
}

var (
	ErrNoQuorum      = errors.New("locking: certificate below quorum")
	ErrBadVote       = errors.New("locking: invalid vote in certificate")
	ErrWrongRound    = errors.New("locking: certificate for another round")
	ErrConflictingHQ = errors.New("locking: timeout certificate carries two different prepare certificates at its highest period")
)

func (v Verifier) committee(height, period uint64) (Committee, error) {
	if v.Committee == nil || v.Verify == nil {
		return Committee{}, errors.New("locking: verifier not configured")
	}
	c, err := v.Committee(height, period)
	if err != nil {
		return Committee{}, fmt.Errorf("locking: committee for h=%d p=%d: %w", height, period, err)
	}
	if len(c.Members) == 0 {
		return Committee{}, fmt.Errorf("locking: empty committee for h=%d p=%d", height, period)
	}
	return c, nil
}

// pqcMemoKey is a content key for a prepare certificate: every input VerifyPQC
// depends on (chain id, height, period, both hashes, and the signer+signature
// set, order-independent). Two PQCs with the same key verify identically under
// the same verifier, so a verified key may be trusted without re-checking its
// signatures. (#5)
//
// Every variable-length field is length-prefixed, so no choice of signer text
// can make two different vote sets encode alike.
func pqcMemoKey(chainID uint64, q *PQC) string {
	field := func(s string) string { return strconv.Itoa(len(s)) + ":" + s }
	votes := make([]string, len(q.Votes))
	for i, vt := range q.Votes {
		votes[i] = field(vt.Signer) + field(string(vt.Sig))
	}
	sort.Strings(votes)
	var b strings.Builder
	b.WriteString(fmt.Sprintf("%d|%d|%d|", chainID, q.Height, q.Period))
	b.WriteString(field(q.BlockHash))
	b.WriteString(field(q.ConsensusHash))
	b.WriteString(strconv.Itoa(len(votes)) + "|")
	for _, v := range votes {
		b.WriteString(v)
	}
	return b.String()
}

// countVotes checks every vote against msg and the committee and returns the
// number of distinct members with a valid signature. Fails closed on any vote
// from a non-member, a repeated member, or a bad signature: an honest
// aggregator never includes one.
func (v Verifier) countVotes(c Committee, votes []Vote, msg []byte) (int, error) {
	seen := make(map[string]bool, len(votes))
	for _, vt := range votes {
		pub, ok := c.Members[vt.Signer]
		if !ok {
			return 0, fmt.Errorf("%w: %s is not seated", ErrBadVote, vt.Signer)
		}
		if seen[vt.Signer] {
			return 0, fmt.Errorf("%w: %s appears twice", ErrBadVote, vt.Signer)
		}
		if err := v.Verify(pub, msg, vt.Sig); err != nil {
			return 0, fmt.Errorf("%w: %s: %v", ErrBadVote, vt.Signer, err)
		}
		seen[vt.Signer] = true
	}
	return len(seen), nil
}

// VerifyPQC checks q: a quorum of the committee seated for (q.Height,
// q.Period) signed PREPARE for q's block.
func (v Verifier) VerifyPQC(q *PQC) error {
	if q == nil {
		return errors.New("locking: nil prepare certificate")
	}
	if err := v.learnPi(q.Height, q.Period, q.Pi); err != nil {
		return err
	}
	c, err := v.committee(q.Height, q.Period)
	if err != nil {
		return err
	}
	n, err := v.countVotes(c, q.Votes, PrepareMessage(v.ChainID, q.Height, q.Period, q.BlockHash, q.ConsensusHash))
	if err != nil {
		return fmt.Errorf("prepare certificate h=%d p=%d: %w", q.Height, q.Period, err)
	}
	if n < c.Quorum() {
		return fmt.Errorf("prepare certificate h=%d p=%d: %w (%d of %d, need %d)", q.Height, q.Period, ErrNoQuorum, n, len(c.Members), c.Quorum())
	}
	return nil
}

// VerifyCommit checks a block certificate made of COMMIT votes for block
// (blockHash, consensusHash) at (height, period).
func (v Verifier) VerifyCommit(height, period uint64, blockHash, consensusHash string, votes []Vote) error {
	c, err := v.committee(height, period)
	if err != nil {
		return err
	}
	n, err := v.countVotes(c, votes, CommitMessage(v.ChainID, height, blockHash, consensusHash))
	if err != nil {
		return fmt.Errorf("commit certificate h=%d p=%d: %w", height, period, err)
	}
	if n < c.Quorum() {
		return fmt.Errorf("commit certificate h=%d p=%d: %w (%d of %d, need %d)", height, period, ErrNoQuorum, n, len(c.Members), c.Quorum())
	}
	return nil
}

// VerifyTimeout checks one timeout on its own: from a member seated for
// (height, period), signed by it, for that round, and carrying either no
// prepare certificate or one that verifies, for this height, at or below
// period. It is what a timeout must satisfy to count toward a TC.
func (v Verifier) VerifyTimeout(height, period uint64, to Timeout) error {
	if to.Height != height || to.Period != period {
		return fmt.Errorf("%w: timeout from %s is for h=%d p=%d, want h=%d p=%d", ErrWrongRound, to.Signer, to.Height, to.Period, height, period)
	}
	c, err := v.committee(height, period)
	if err != nil {
		return err
	}
	pub, ok := c.Members[to.Signer]
	if !ok {
		return fmt.Errorf("%w: %s is not seated", ErrBadVote, to.Signer)
	}
	if err := v.Verify(pub, TimeoutMessage(v.ChainID, to.Height, to.Period, to.HighPQC), to.Sig); err != nil {
		return fmt.Errorf("%w: %s: %v", ErrBadVote, to.Signer, err)
	}
	if hq := to.HighPQC; hq != nil {
		if hq.Height != height || hq.Period > period {
			return fmt.Errorf("%w: %s carries a prepare certificate for h=%d p=%d", ErrWrongRound, to.Signer, hq.Height, hq.Period)
		}
		if err := v.VerifyPQC(hq); err != nil {
			return fmt.Errorf("%w: %s carries a prepare certificate that does not verify: %v", ErrBadVote, to.Signer, err)
		}
	}
	return nil
}

// VerifyTC checks tc and returns its highest prepare certificate (nil if no
// timeout carries one). Every timeout must be a seated member's valid
// signature for (tc.Height, tc.Period), each carried prepare certificate must
// verify, be for this height and be at or below tc.Period, and the distinct
// signers must reach quorum.
func (v Verifier) VerifyTC(tc *TC) (*PQC, error) {
	if tc == nil {
		return nil, errors.New("locking: nil timeout certificate")
	}
	if err := v.learnPi(tc.Height, tc.Period, tc.Pi); err != nil {
		return nil, err
	}
	c, err := v.committee(tc.Height, tc.Period)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(tc.Timeouts))
	// Every timeout in a TC typically carries the SAME highest prepare
	// certificate, so without this the one PQC is re-verified (a full quorum of
	// signature checks) once per timeout — quadratic in committee size. Memoize
	// the content of each PQC already verified in THIS call; the key covers
	// every input VerifyPQC depends on (chain id, height, period, the two
	// hashes, and the sorted signer+signature set) and the committee is fixed
	// for a (height, period) within one call, so a key hit verifies identically.
	// Successes only — failures return immediately. In-call only; a cross-call
	// cache is left as a follow-up. (#5)
	verifiedPQC := make(map[string]struct{})
	var high *PQC
	for i := range tc.Timeouts {
		to := &tc.Timeouts[i]
		if to.Height != tc.Height || to.Period != tc.Period {
			return nil, fmt.Errorf("timeout certificate h=%d p=%d: %w: timeout from %s is for h=%d p=%d", tc.Height, tc.Period, ErrWrongRound, to.Signer, to.Height, to.Period)
		}
		pub, ok := c.Members[to.Signer]
		if !ok {
			return nil, fmt.Errorf("timeout certificate h=%d p=%d: %w: %s is not seated", tc.Height, tc.Period, ErrBadVote, to.Signer)
		}
		if seen[to.Signer] {
			return nil, fmt.Errorf("timeout certificate h=%d p=%d: %w: %s appears twice", tc.Height, tc.Period, ErrBadVote, to.Signer)
		}
		if err := v.Verify(pub, TimeoutMessage(v.ChainID, to.Height, to.Period, to.HighPQC), to.Sig); err != nil {
			return nil, fmt.Errorf("timeout certificate h=%d p=%d: %w: %s: %v", tc.Height, tc.Period, ErrBadVote, to.Signer, err)
		}
		if hq := to.HighPQC; hq != nil {
			if hq.Height != tc.Height || hq.Period > tc.Period {
				return nil, fmt.Errorf("timeout certificate h=%d p=%d: %w: %s carries a prepare certificate for h=%d p=%d", tc.Height, tc.Period, ErrWrongRound, to.Signer, hq.Height, hq.Period)
			}
			key := pqcMemoKey(v.ChainID, hq)
			if _, done := verifiedPQC[key]; !done {
				if err := v.VerifyPQC(hq); err != nil {
					return nil, fmt.Errorf("timeout certificate h=%d p=%d: from %s: %w", tc.Height, tc.Period, to.Signer, err)
				}
				verifiedPQC[key] = struct{}{}
			}
			switch {
			case high == nil || hq.Period > high.Period:
				high = hq
			case hq.Period == high.Period && hq.BlockID() != high.BlockID():
				return nil, fmt.Errorf("timeout certificate h=%d p=%d: %w (period %d)", tc.Height, tc.Period, ErrConflictingHQ, hq.Period)
			}
		}
		seen[to.Signer] = true
	}
	if len(seen) < c.Quorum() {
		return nil, fmt.Errorf("timeout certificate h=%d p=%d: %w (%d of %d, need %d)", tc.Height, tc.Period, ErrNoQuorum, len(seen), len(c.Members), c.Quorum())
	}
	return high, nil
}
