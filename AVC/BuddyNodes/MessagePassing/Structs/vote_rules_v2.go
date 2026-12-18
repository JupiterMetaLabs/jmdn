package Structs

// W2 vote rules (activation height L1, consensus.vote_rules_v2_from_height).
//
// Below L1 a committee member accepts a block when YES > NO among the votes it
// received (MajorityDecision). From L1:
//
//   - Accept only when YES votes reach ⌈2N/3⌉ of the WHOLE eligible pool N,
//     never of the votes that happened to arrive: otherwise a sequencer could
//     send a block to a small group and win with few votes.
//   - Reject only when NO votes reach ⌈2N/3⌉.
//   - Otherwise no decision: the round fails (timeout, next period).
//   - A validator with YES votes for two different blocks at the same height
//     and period is excluded from every count, and both of its signed votes
//     are written to the log as evidence (not stored; slashing would need
//     them persisted). Votes for different blocks at different periods
//     both count: a new period is a new round.
//
// Two blocks cannot both reach ⌈2N/3⌉ YES in one period while fewer than a
// third of the pool is bad: honest validators vote once per (height, period)
// (roundlock.Votes), so two blocks would need 2⌈2N/3⌉ > N + b YES votes.

import (
	"context"
	"errors"
	"strings"

	"gossipnode/config/PubSubMessages"
	"gossipnode/config/settings"
	"gossipnode/metrics"

	avcvotes "github.com/JupiterMetaLabs/avc/crdt/votes"
	"github.com/JupiterMetaLabs/ion"
)

// voteRulesV2FromHeight is consensus.vote_rules_v2_from_height; a seam for tests.
var voteRulesV2FromHeight = func() uint64 {
	if !settings.IsLoaded() {
		return 0
	}
	return settings.Get().Consensus.VoteRulesV2FromHeight
}

// ValidateVoteRulesV2Config is the startup check: from
// consensus.vote_rules_v2_from_height a block needs 2/3 of the whole pool N,
// so this node must count votes from the pool (validator_voter_set on).
// Off, it counts only the committee seats (7 of, say, 100) and could never
// reach 2/3: it would answer "no decision" every round, and the chain stops
// if the flag is off fleet-wide.
func ValidateVoteRulesV2Config() error {
	if voteRulesV2FromHeight() == 0 {
		return nil
	}
	if !ValidatorVoterSetEnabled {
		return errors.New("consensus.vote_rules_v2_from_height needs consensus.flags.validator_voter_set on (JMDN_VALIDATOR_VOTER_SET): the 2/3 rule counts votes from the whole pool")
	}
	return nil
}

// voteRulesV2Active reports whether the W2 vote rules apply at height.
func voteRulesV2Active(height uint64) bool {
	from := voteRulesV2FromHeight()
	return from > 0 && height >= from
}

// Pool decisions.
const (
	poolAccept   int8 = 1
	poolReject   int8 = -1
	poolNoAnswer int8 = 0
)

// decidePool applies the 2/3-of-pool rule to the counted votes (one per
// voter, already authorized, verified and without double voters) for a pool
// of n eligible validators. need is ⌈2n/3⌉.
func decidePool(counted map[string]int8, n int) (decision int8, yes, no, need int) {
	for _, v := range counted {
		switch v {
		case 1:
			yes++
		case -1:
			no++
		}
	}
	need = (2*n + 2) / 3
	switch {
	case n <= 0:
		return poolNoAnswer, yes, no, need
	case yes >= need:
		return poolAccept, yes, no, need
	case no >= need:
		return poolReject, yes, no, need
	default:
		return poolNoAnswer, yes, no, need
	}
}

// poolSizeFor is N, the fleet-agreed eligible pool at height: the same set
// every node uses to admit votes (ingestVotersForHeightFn), not this node's
// blocklist-filtered tally set, so N is identical on every node. Falls back
// to the tally set when the fleet set is not wired.
func poolSizeFor(height uint64, authorized map[string]string) int {
	if fn := ingestVotersForHeightFn; fn != nil {
		if voters, err := fn(height); err == nil && len(voters) > 0 {
			return len(voters)
		}
	}
	return len(authorized)
}

// doubleVote is the evidence that a validator voted YES for two different
// blocks at one (height, period): both signed vote records.
type doubleVote struct {
	peer   string
	height uint64
	period uint64
	blockA string
	blockB string
	recA   avcvotes.VoteRecord
	recB   avcvotes.VoteRecord
}

// crossBlockDoubleVoters finds, among the YES voters of targetHash at
// (height, period), those with a verified YES vote for another block at the
// same height and period. Another block counts only if this node holds it
// (its period and consensus hash are needed to verify the vote); a block this
// node never saw cannot be verified and gives no evidence (fail closed: no
// one is excluded on unverifiable records).
func crossBlockDoubleVoters(listenerNode *PubSubMessages.BuddyNode, height, period uint64, targetHash string, single map[string]int8, targetSigs map[string][]avcvotes.VoteRecord) []doubleVote {
	if listenerNode == nil || listenerNode.VoteCRDTLayer == nil || listenerNode.VoteCRDTLayer.CRDTLayer == nil {
		return nil
	}
	prefix := avcvotes.BlockVoteKey(height, "")
	var out []doubleVote
	for key := range listenerNode.VoteCRDTLayer.CRDTLayer.GetAllCRDTs() {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		other := key[len(prefix):]
		if other == "" || strings.EqualFold(other, targetHash) {
			continue
		}
		cm := lookupConsensusMessageAnySpelling(other)
		if cm == nil || cm.ZKBlock == nil || cm.ZKBlock.Period != period {
			continue // another period (a new round), or a block we cannot verify
		}
		tally, _, _, err := verifiedBlockTally(context.Background(), listenerNode, other, height, true)
		if err != nil {
			continue
		}
		avcvotes.ApplyEquivocationPolicy(tally, other, height, nil)
		otherSingle := tally.SingleVotePeers()
		for peer, v := range single {
			if v != 1 || otherSingle[peer] != 1 {
				continue
			}
			dv := doubleVote{peer: peer, height: height, period: period, blockA: targetHash, blockB: other}
			dv.recA = firstYesRecord(targetSigs[peer])
			dv.recB = firstYesRecord(tally.Signatures[peer])
			out = append(out, dv)
		}
	}
	return out
}

// lookupConsensusMessageAnySpelling finds the cached proposal for a block
// hash read from a vote key, which keeps whatever spelling its writer used:
// as written, lower case, and with or without the 0x prefix.
func lookupConsensusMessageAnySpelling(hash string) *PubSubMessages.ConsensusMessage {
	if cm := PubSubMessages.LookupConsensusMessageByBlockHash(hash); cm != nil {
		return cm
	}
	bare := strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(hash), "0x"), "0X")
	for _, h := range []string{"0x" + bare, bare} {
		if h == hash {
			continue
		}
		if cm := PubSubMessages.LookupConsensusMessageByBlockHash(h); cm != nil {
			return cm
		}
	}
	return nil
}

func firstYesRecord(recs []avcvotes.VoteRecord) avcvotes.VoteRecord {
	for _, r := range recs {
		if r.Vote == 1 {
			return r
		}
	}
	return avcvotes.VoteRecord{}
}

// applyVoteRulesV2 removes cross-block double voters from single (in place)
// and logs each one with both signed votes as evidence. Returns how many were
// removed.
func applyVoteRulesV2(ctx context.Context, listenerNode *PubSubMessages.BuddyNode, height uint64, targetHash string, single map[string]int8, targetSigs map[string][]avcvotes.VoteRecord) int {
	cm := PubSubMessages.LookupConsensusMessageByBlockHash(targetHash)
	if cm == nil || cm.ZKBlock == nil {
		return 0
	}
	doubles := crossBlockDoubleVoters(listenerNode, height, cm.ZKBlock.Period, targetHash, single, targetSigs)
	removed := map[string]bool{}
	for _, dv := range doubles {
		if !removed[dv.peer] {
			delete(single, dv.peer)
			removed[dv.peer] = true
		}
		metrics.VoteDoubleVotesTotal.Inc()
		logger().Error(ctx, "Double vote: YES for two different blocks at the same height and period; excluded from every count (both signed votes logged as evidence)",
			nil,
			ion.String("peer_id", dv.peer),
			ion.Uint64("height", dv.height),
			ion.Uint64("period", dv.period),
			ion.String("block_a", dv.blockA),
			ion.String("block_a_signature", dv.recA.BLSSignature),
			ion.String("block_b", dv.blockB),
			ion.String("block_b_signature", dv.recB.BLSSignature),
			ion.String("bls_pub", dv.recA.BLSPubKeyHex),
			ion.String("function", "Structs.applyVoteRulesV2"))
	}
	return len(removed)
}
