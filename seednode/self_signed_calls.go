package seednode

// Signed seed calls (F5, pairs with the seed's DeletePeer / ReportBlockState /
// buddy-list checks).
//
//   - ReportBlockState is signed by this node's own libp2p identity key, over
//     BlockStateAuthMethod (the report body's hash, so a signed request cannot
//     be replayed with another head): the seed keeps a validator in the
//     committee pool only while its block-head reports are fresh, so a report
//     must come from the peer it is for.
//   - UpdateBuddy and RemoveAllBuddies are signed by the sequencer key
//     (SetSequencerSignKey), like ListBuddy and UpdatePeerWeights.
//
// The challenge is committee.SequencerAuthChallenge(method, peer_id, unix_ts)
// in the same two metadata headers. A seed that does not check yet ignores
// them, so nodes can upgrade before the seed enforces.

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"sync"

	ic "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
)

const (
	updateBuddyAuthMethod      = "UpdateBuddy"
	removeAllBuddiesAuthMethod = "RemoveAllBuddies"
)

var (
	selfKeyMu   sync.RWMutex
	selfSignKey ic.PrivKey
)

// SetSelfSignKey registers this node's libp2p identity key for signing its
// own block-state reports. Call once at startup.
func SetSelfSignKey(priv ic.PrivKey) {
	selfKeyMu.Lock()
	selfSignKey = priv
	selfKeyMu.Unlock()
}

func currentSelfSignKey() ic.PrivKey {
	selfKeyMu.RLock()
	defer selfKeyMu.RUnlock()
	return selfSignKey
}

// selfSignedContext signs method with this node's key when that key is the
// one behind selfPeerID; otherwise ctx is returned unchanged (the seed then
// treats the call as unsigned).
func selfSignedContext(ctx context.Context, selfPeerID, method string) context.Context {
	priv := currentSelfSignKey()
	if priv == nil {
		return ctx
	}
	pid, err := peer.IDFromPrivateKey(priv)
	if err != nil || pid.String() != selfPeerID {
		return ctx
	}
	if signed, err := sequencerAuthContextForMethod(ctx, priv, method); err == nil {
		return signed
	}
	return ctx
}

// sequencerSignedContext signs method with the sequencer key when this node
// has one; otherwise ctx is returned unchanged.
func sequencerSignedContext(ctx context.Context, method string) context.Context {
	priv := currentSequencerSignKey()
	if priv == nil {
		return ctx
	}
	if signed, err := sequencerAuthContextForMethod(ctx, priv, method); err == nil {
		return signed
	}
	return ctx
}

// BlockStateAuthMethod (same as the seed's peer.BlockStateAuthMethod) is the method string a ReportBlockState signature
// covers: the method name bound to a SHA-256 of the report body (block head,
// state root, reported-at time), so a signed request cannot be replayed
// within the time window with a different head or root.
//
//	"ReportBlockState:" + hex(SHA256(u64:block_head || len:merkle_root || u64:reported_at))
func BlockStateAuthMethod(blockHead uint64, merkleRoot []byte, reportedAt int64) string {
	h := sha256.New()
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], blockHead)
	h.Write(b[:])
	binary.BigEndian.PutUint64(b[:], uint64(len(merkleRoot)))
	h.Write(b[:])
	h.Write(merkleRoot)
	binary.BigEndian.PutUint64(b[:], uint64(reportedAt))
	h.Write(b[:])
	return "ReportBlockState:" + hex.EncodeToString(h.Sum(nil))
}
