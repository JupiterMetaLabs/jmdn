package messaging

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"

	PubSubMessages "gossipnode/config/PubSubMessages"
)

func withDialAsync(t *testing.T, on bool) {
	t.Helper()
	prev := voteTriggerDialAsync
	voteTriggerDialAsync = func() bool { return on }
	t.Cleanup(func() { voteTriggerDialAsync = prev })
}

// vote_trigger_dial_async: an offline committee member (unreachable address)
// must not delay the targets: they come back at once, the connected voter and
// the offline member both included (the member's send dials on its own).
func TestVoteTriggerTargets_DialAsync_OfflineDoesNotBlock(t *testing.T) {
	withDialAsync(t, true)
	seq := newLoopbackHost(t)
	voter := newLoopbackHost(t)
	connect(t, seq, voter)
	offline := newLoopbackHost(t)
	offID := offline.ID()
	// A blackhole address: a dial would hang until its timeout.
	dead, _ := multiaddr.NewMultiaddr("/ip4/10.255.255.1/tcp/9")
	_ = offline.Close()

	withVoters(t, map[string]string{voter.ID().String(): "", offID.String(): ""}, nil)
	cm := PubSubMessages.NewConsensusMessageBuilder(nil).
		SetZKBlock(testBlock(1)).
		SetBuddies([]PubSubMessages.Buddy_PeerMultiaddr{{PeerID: offID, Multiaddr: dead}})

	start := time.Now()
	targets, scope := voteTriggerTargets(seq, cm)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("targets took %v: an offline member must not be dialled before returning", d)
	}
	got := map[peer.ID]bool{}
	for _, p := range targets {
		got[p] = true
	}
	if !got[voter.ID()] || !got[offID] || len(targets) != 2 {
		t.Fatalf("targets = %v, want the connected voter and the offline member", targets)
	}
	if scope != "committee+voters(unconnected=1,dial-async)" {
		t.Fatalf("scope = %q", scope)
	}
}

// Off (default): today's behaviour, the unconnected member is dialled first
// and kept when reachable.
func TestVoteTriggerTargets_DialAsyncOff_DialsFirst(t *testing.T) {
	withDialAsync(t, false)
	seq := newLoopbackHost(t)
	member := newLoopbackHost(t)
	withVoters(t, map[string]string{member.ID().String(): ""}, nil)
	cm := PubSubMessages.NewConsensusMessageBuilder(nil).
		SetZKBlock(testBlock(1)).
		SetBuddies([]PubSubMessages.Buddy_PeerMultiaddr{{PeerID: member.ID(), Multiaddr: member.Addrs()[0]}})
	targets, scope := voteTriggerTargets(seq, cm)
	if len(targets) != 1 || targets[0] != member.ID() || scope != "committee+voters" {
		t.Fatalf("off: targets=%v scope=%q, want the dialled member and committee+voters", targets, scope)
	}
}
