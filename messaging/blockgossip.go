package messaging

import (
	"context"

	"gossipnode/config"
	"gossipnode/config/settings"

	"github.com/JupiterMetaLabs/ion"
)

// Gossip fan-out of finalized blocks.
//
// The sequencer's finalized, committee-certified block is broadcast over direct
// libp2p streams to its connected peers (the committee) and hop-forwarded. On a
// large fleet that leaves non-committee validators dependent on catch-up. This
// file adds an ADDITIVE second path: publish the same block message to a
// persistent gossip topic (config.PubSub_BlockPropagation) that every node
// subscribes to, so delivery is epidemic and does not depend on a direct
// sequencer connection. Receivers run the identical fail-closed admitZKBlock
// certificate gate (via HandleReceivedBlockMessage), so signed-block propagation
// is preserved. The pubsub plumbing lives in package main; this package only
// exposes the injection points, so messaging need not import the Pubsub packages
// (avoiding an import cycle).

// EnableBlockGossip controls the gossip fan-out. Default ON; set
// JMDN_BLOCK_GOSSIP=0 to disable: the sequencer then sends every block directly
// to every peer and every node relays it, so disabling is safe.
var EnableBlockGossip = envOn("JMDN_BLOCK_GOSSIP", true)

// FinalizeCertOnly makes the sequencer send committee members a certificate-only
// finalize envelope (zkblock_cert: header + committee certificate, no proof)
// instead of the full block, since they already hold the proposal from the vote
// trigger; non-committee peers still receive the full block over gossip. Default
// ON; set JMDN_FINALIZE_CERT_ONLY=0 or consensus.flags.finalize_cert_only: false
// to send the committee the full block again.
// Safe on a mixed fleet (an older receiver ignores the unknown type and applies
// the gossiped copy) but only effective once the committee runs this code.
var FinalizeCertOnly = envOn("JMDN_FINALIZE_CERT_ONLY", true)

// directBlockPropagationEnv is the env override for direct (p2p) block
// propagation, evaluated at init for tooling/tests that never Load() settings.
var directBlockPropagationEnv = envOn("JMDN_DIRECT_BLOCK_PROPAGATION", false)

// directBlockPropagationEnabled reports whether the sequencer ALSO sends the full
// block directly to peers outside the committee, in addition to the gossip mesh
// and the committee's direct copy. Default DISABLED (consensus.p2p defaults to
// 0); consensus.p2p: 1 turns it on, and dedup + the per-block-hash apply lock
// make the double delivery safe. Also forced on by the
// JMDN_DIRECT_BLOCK_PROPAGATION=1 env override (which cannot be used to turn it
// off — use consensus.p2p: 0 for that). When gossip is disabled or the publish
// fails, the caller sends to every peer regardless, so a block is never left
// with no path.
func directBlockPropagationEnabled() bool {
	if settings.IsLoaded() && settings.Get().Consensus.P2P >= 1 {
		return true
	}
	return directBlockPropagationEnv
}

// blockGossipPublish is the injected publisher (wired in package main). nil
// means this node has no gossip publisher, and PublishBlockGossip reports false.
var blockGossipPublish func(config.BlockMessage) error

// SetBlockGossipPublish wires the finalized-block gossip publisher. Call once at
// startup. Passing nil removes it.
func SetBlockGossipPublish(fn func(config.BlockMessage) error) { blockGossipPublish = fn }

// PublishBlockGossip publishes a finalized block message on the gossip topic and
// reports whether it was handed to the mesh: false when gossip is off, no
// publisher is wired, or the publish failed. Called from the sequencer's
// BroadcastBlockToEveryNodeWithExtraData path only, which sends the block
// directly to every peer when this returns false.
func PublishBlockGossip(msg config.BlockMessage) bool {
	if !EnableBlockGossip {
		return false
	}
	fn := blockGossipPublish
	if fn == nil {
		broadcastLogger().Warn(context.Background(), "Block gossip publisher is not wired on this node")
		return false
	}
	if err := fn(msg); err != nil {
		broadcastLogger().Warn(context.Background(), "Block gossip publish failed", ion.Err(err))
		return false
	}
	return true
}

// HandleGossipedBlockMessage runs a block received over the gossip topic through
// the same fail-closed validate-and-apply path as the direct stream. forward is
// false: the pubsub mesh already re-propagates, so no direct re-flood is needed.
func HandleGossipedBlockMessage(msg config.BlockMessage, sender string) {
	HandleReceivedBlockMessage(msg, sender, false)
}
