package messaging

// Seed v2 committee draw (W2), from consensus.seed_v2_from_height:
//
//	seed = SHA256(len:"jmdt/committee-seed/v2" || len:E(e) || len:pi || u64:h || u64:d)
//
// with E(e) the epoch entropy, pi the sequencer's unique signature for
// (h, d) (committee_pi.go) and d the draw index of the period (its band by
// default). Unlike v1 there is no parent hash: whoever builds the parent
// block can no longer re-roll the next committee, and the sequencer cannot
// either, because pi has exactly one valid value. Below the height, v1.

import (
	"bytes"

	"github.com/JupiterMetaLabs/avc/committee"
)

// Seed versions, for the determinism log.
const (
	seedVersionV1 = "v1"
	seedVersionV2 = "v2"
)

// roundSeed derives the committee seed of rc: v2 from seed_v2_from_height,
// v1 below.
func roundSeed(src committee.SeedSource, rc RoundContext) (committee.Seed, string, error) {
	if !SeedV2Active(rc.Height) {
		seed, err := committee.DeriveSeed(src, committee.SeedInput{
			EntropyEpoch: rc.EntropyEpoch,
			PrevHash:     rc.PrevHash,
			Height:       rc.Height,
			Period:       rc.Period,
		})
		return seed, seedVersionV1, err
	}
	pi, err := roundPi(rc)
	if err != nil {
		return committee.Seed{}, seedVersionV2, err
	}
	seed, err := committee.DeriveSeedV2(src, committee.SeedInputV2{
		EntropyEpoch: rc.EntropyEpoch,
		Pi:           pi,
		Height:       rc.Height,
		Draw:         SeedV2Draw(rc.Period),
	})
	return seed, seedVersionV2, err
}

// roundPi returns the verified pi of rc's round: rc.Pi checked against the
// pinned sequencer key (once; later calls with the same bytes hit the
// store), or, when rc carries none, the pi this node already verified for
// the round. Fails closed with neither.
func roundPi(rc RoundContext) ([]byte, error) {
	known, knownErr := CommitteePiFor(rc.Height, rc.Period)
	if len(rc.Pi) == 0 {
		return known, knownErr
	}
	if knownErr == nil && bytes.Equal(known, rc.Pi) {
		return known, nil
	}
	if err := VerifyCommitteePi(rc.Height, rc.Period, rc.Pi); err != nil {
		return nil, err
	}
	return rc.Pi, nil
}
