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
	return blockHash + "/" + consensusHash
}

func head(domain string, chainID, height, period uint64) string {
	return domain + ":chain=" + strconv.FormatUint(chainID, 10) +
		":h=" + strconv.FormatUint(height, 10) +
		":p=" + strconv.FormatUint(period, 10)
}

// PrepareMessage is what a member signs to PREPARE block (blockHash,
// consensusHash) at (height, period).
func PrepareMessage(chainID, height, period uint64, blockHash, consensusHash string) []byte {
	return []byte(head(PrepareDomain, chainID, height, period) + ":" + blockHash + ":ch=" + consensusHash)
}

// CommitMessage is what a member signs to COMMIT block (blockHash,
// consensusHash) at (height, period). A quorum of these is the block
// certificate.
func CommitMessage(chainID, height, period uint64, blockHash, consensusHash string) []byte {
	return []byte(head(CommitDomain, chainID, height, period) + ":" + blockHash + ":ch=" + consensusHash)
}

// TimeoutMessage is what a member signs to time out of (height, period). It
// binds the member's highest prepare certificate by period and block identity
// (highBlock "" and highPeriod 0 when it holds none), so a certificate cannot
// be attached to someone else's timeout.
func TimeoutMessage(chainID, height, period uint64, high *PQC) []byte {
	hp, hb := "none", ""
	if high != nil {
		hp, hb = strconv.FormatUint(high.Period, 10), high.BlockID()
	}
	return []byte(head(TimeoutDomain, chainID, height, period) + ":hq=" + hp + ":" + hb)
}
