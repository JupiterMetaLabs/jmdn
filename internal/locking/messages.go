// Package locking implements the committee locking rule (docs/finality.md §4):
// a block at a height is certified in two phases, PREPARE then COMMIT, and a
// new period of the height needs a timeout certificate that carries the
// highest prepare certificate any timed-out member holds. With it, at most one
// block can be certified at a height even if the sequencer deviates, provided
// each committee has at most f = (n-1)/3 Byzantine members.
//
// This package is pure logic: canonical signing messages, certificate
// verification against a caller-supplied committee and signature verifier,
// the prepare and timeout rules, and the durable per-height signing ledger a
// committee member consults before it signs. It does no networking and holds
// no keys. Nothing here is active until consensus.locking_from_height is set
// (see Active).
package locking

import (
	"strconv"
	"strings"
)

// Signing domains. Distinct from the v3 vote domain ("zkvote:v3"), so a
// signature made under the old rules can never count toward a certificate
// made under these.
const (
	PrepareDomain = "zkprepare:v4"
	CommitDomain  = "zkcommit:v4"
	TimeoutDomain = "zktimeout:v4"
)

// Active reports whether the locking rule governs height, given
// consensus.locking_from_height. 0 = off.
func Active(height, fromHeight uint64) bool {
	return fromHeight > 0 && height >= fromHeight
}

// BlockID is the block identity the rule compares: BlockHash covers only the
// transactions, so the ConsensusHash (Period, Slot and the other consensus
// fields) is what tells two proposals of the same transactions apart. Same
// form as roundlock.BlockIdentity.
func BlockID(blockHash, consensusHash string) string {
	return norm(blockHash) + "/" + norm(consensusHash)
}

// SameBlockHash reports whether two BlockHash strings name the same block,
// whatever their case or surrounding whitespace.
func SameBlockHash(a, b string) bool { return norm(a) == norm(b) }

// norm canonicalizes a hash string the way the v3 vote domain does
// (BLS_Signer.normalizeBindings), so signer and verifier agree regardless of
// case or whitespace.
func norm(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func head(domain string, chainID, height uint64) string {
	return domain + ":chain=" + strconv.FormatUint(chainID, 10) +
		":h=" + strconv.FormatUint(height, 10)
}

// PrepareMessage is what a member signs to PREPARE the block (blockHash,
// consensusHash) at (height, period). The period is signed explicitly: a
// prepare certificate travels without its block, so its Period field must not
// be a label anyone can rewrite (the committee it is checked against, the
// lock and the highest-certificate choice all read it).
func PrepareMessage(chainID, height, period uint64, blockHash, consensusHash string) []byte {
	return []byte(head(PrepareDomain, chainID, height) + ":p=" + strconv.FormatUint(period, 10) + ":" + norm(blockHash) + ":ch=" + norm(consensusHash))
}

// CommitMessage is what a member signs to COMMIT the block (blockHash,
// consensusHash) at height. A quorum of these is the block certificate. Like
// the v3 vote message it is derivable from the block alone (chain id, height,
// BlockHash, ConsensusHash), so every certificate verifier can rebuild it.
func CommitMessage(chainID, height uint64, blockHash, consensusHash string) []byte {
	return []byte(head(CommitDomain, chainID, height) + ":" + norm(blockHash) + ":ch=" + norm(consensusHash))
}

// TimeoutMessage is what a member signs to time out of (height, period). It
// binds the member's highest prepare certificate by period and block identity
// ("none" when it holds none), so a certificate cannot be attached to someone
// else's timeout.
func TimeoutMessage(chainID, height, period uint64, high *PQC) []byte {
	hp, hb := "none", ""
	if high != nil {
		hp, hb = strconv.FormatUint(high.Period, 10), high.BlockID()
	}
	return []byte(head(TimeoutDomain, chainID, height) + ":p=" + strconv.FormatUint(period, 10) + ":hq=" + hp + ":" + hb)
}
