package messaging

import (
	"bufio"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	BLS_Signer "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"

	"gossipnode/config"
	"gossipnode/config/GRO"
	"gossipnode/config/settings"
	GROHelper "gossipnode/messaging/common"
	"gossipnode/metrics"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// typeRecorder records the type of every direct block message a host receives.
type typeRecorder struct {
	mu    sync.Mutex
	types []string
}

func (r *typeRecorder) handler(s network.Stream) {
	defer s.Close()
	line, err := bufio.NewReader(s).ReadBytes('\n')
	if err != nil {
		return
	}
	var m config.BlockMessage
	if json.Unmarshal(line, &m) != nil {
		return
	}
	r.mu.Lock()
	r.types = append(r.types, m.Type)
	r.mu.Unlock()
}

func (r *typeRecorder) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.types...)
}

// finalizeSetup connects a sequencer to one committee member (a voter in the
// certificate) and one other peer, and sets the propagation settings.
func finalizeSetup(t *testing.T, gossip bool, p2p int, certOnly bool, publish func(config.BlockMessage) error) (seq host.Host, memberID string, committee, other *typeRecorder) {
	t.Helper()
	if !settings.IsLoaded() {
		t.Skip("settings not loaded")
	}
	if BlockPropagationLocalGRO == nil {
		g, err := GROHelper.InitializeGRO(GRO.BlockPropagationLocal)
		if err != nil {
			t.Fatal(err)
		}
		BlockPropagationLocalGRO = g
	}
	c := settings.Get()
	prevP2P, prevGossip, prevCert, prevPub := c.Consensus.P2P, EnableBlockGossip, FinalizeCertOnly, blockGossipPublish
	t.Cleanup(func() {
		c.Consensus.P2P, EnableBlockGossip, FinalizeCertOnly, blockGossipPublish = prevP2P, prevGossip, prevCert, prevPub
	})
	c.Consensus.P2P, EnableBlockGossip, FinalizeCertOnly = p2p, gossip, certOnly
	SetBlockGossipPublish(publish)

	seq = newLoopbackHost(t)
	member, bystander := newLoopbackHost(t), newLoopbackHost(t)
	committee, other = &typeRecorder{}, &typeRecorder{}
	member.SetStreamHandler(config.BlockPropagationProtocol, committee.handler)
	bystander.SetStreamHandler(config.BlockPropagationProtocol, other.handler)
	connect(t, seq, member)
	connect(t, seq, bystander)
	return seq, member.ID().String(), committee, other
}

// finalize broadcasts a finalized block whose certificate names committeeID as
// the only voter, so finalizeCommitteeTargets resolves to that peer.
func finalize(t *testing.T, seq host.Host, committeeID string, n uint64) {
	t.Helper()
	bls := []BLS_Signer.BLSresponse{{PeerID: committeeID, Agree: true}}
	if err := BroadcastBlockToEveryNodeWithExtraData(seq, testBlock(n), true, nil, bls); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	time.Sleep(300 * time.Millisecond) // let the receivers' handlers record
}

// With gossip on and the publish reaching the mesh, every committee member gets
// a direct finalize message for every (p2p, finalize_cert_only) combination:
// the certificate when finalize_cert_only is on, the full block when it is off.
// Other peers get a direct copy only with p2p 1.
func TestFinalize_CommitteeAlwaysGetsDirectCopy(t *testing.T) {
	published := func(config.BlockMessage) error { return nil }
	for i, tc := range []struct {
		p2p           int
		certOnly      bool
		wantCommittee string
		wantOther     bool
	}{
		{0, true, blockCertMessageType, false},
		{0, false, "zkblock", false},
		{1, true, blockCertMessageType, true},
		{1, false, "zkblock", true},
	} {
		seq, member, committee, other := finalizeSetup(t, true, tc.p2p, tc.certOnly, published)
		finalize(t, seq, member, uint64(100+i))
		c, o := committee.got(), other.got()
		if len(c) != 1 || c[0] != tc.wantCommittee {
			t.Fatalf("p2p=%d cert_only=%v: committee got %v, want [%s]", tc.p2p, tc.certOnly, c, tc.wantCommittee)
		}
		if tc.wantOther && (len(o) != 1 || o[0] != "zkblock") {
			t.Fatalf("p2p=%d cert_only=%v: other peer got %v, want [zkblock]", tc.p2p, tc.certOnly, o)
		}
		if !tc.wantOther && len(o) != 0 {
			t.Fatalf("p2p=%d cert_only=%v: other peer got %v, want nothing direct", tc.p2p, tc.certOnly, o)
		}
	}
}

// When the gossip publish does not reach the mesh (publisher missing or
// failing), the block goes directly to every peer and the fallback is counted.
func TestFinalize_GossipPublishFailureFallsBackToDirect(t *testing.T) {
	for name, publish := range map[string]func(config.BlockMessage) error{
		"publisher fails": func(config.BlockMessage) error { return errors.New("mesh down") },
		"not wired":       nil,
	} {
		seq, member, a, b := finalizeSetup(t, true, 0, true, publish)
		before := testutil.ToFloat64(metrics.BlockGossipFallbackCounter)
		finalize(t, seq, member, 200)
		for _, r := range []*typeRecorder{a, b} {
			if g := r.got(); len(g) != 1 || g[0] != "zkblock" {
				t.Fatalf("%s: a peer got %v, want [zkblock]", name, g)
			}
		}
		if got := testutil.ToFloat64(metrics.BlockGossipFallbackCounter) - before; got != 1 {
			t.Fatalf("%s: fallback counted %v times, want 1", name, got)
		}
	}
}

// With gossip off, the block goes directly to every peer whatever p2p says.
func TestFinalize_GossipOffSendsDirectToAll(t *testing.T) {
	for _, p2p := range []int{0, 1} {
		seq, member, a, b := finalizeSetup(t, false, p2p, true, func(config.BlockMessage) error { return nil })
		before := testutil.ToFloat64(metrics.BlockGossipFallbackCounter)
		finalize(t, seq, member, uint64(300+p2p))
		for _, r := range []*typeRecorder{a, b} {
			if g := r.got(); len(g) != 1 || g[0] != "zkblock" {
				t.Fatalf("p2p=%d: a peer got %v, want [zkblock]", p2p, g)
			}
		}
		if testutil.ToFloat64(metrics.BlockGossipFallbackCounter) != before {
			t.Fatalf("p2p=%d: gossip off is not a publish failure and must not count as a fallback", p2p)
		}
	}
}

// With block gossip off, a validator relays a validated block it received
// directly, whatever consensus.p2p is: without the relay only the sequencer's
// own connections would get the block live.
func TestRelay_GossipOffForwardsAtEveryP2PSetting(t *testing.T) {
	if !settings.IsLoaded() {
		t.Skip("settings not loaded")
	}
	if BlockPropagationLocalGRO == nil {
		g, err := GROHelper.InitializeGRO(GRO.BlockPropagationLocal)
		if err != nil {
			t.Fatal(err)
		}
		BlockPropagationLocalGRO = g
	}
	c := settings.Get()
	prevP2P, prevGossip := c.Consensus.P2P, EnableBlockGossip
	t.Cleanup(func() { c.Consensus.P2P, EnableBlockGossip = prevP2P, prevGossip })
	EnableBlockGossip = false

	for i, p2p := range []int{0, 1} {
		c.Consensus.P2P = p2p
		self, next := newConnectedPair(t)
		relayed := &typeRecorder{}
		next.SetStreamHandler(config.BlockPropagationProtocol, relayed.handler)
		prevHost := globalHost
		globalHost = self // the relay sends through the node's global host

		blk, _ := dedupTestBlock(t, uint64(400+i))
		msg := config.BlockMessage{Type: "zkblock", Block: blk, Data: blockBoundCert(t, blk, "peerA", "peerB", "peerC")}
		HandleReceivedBlockMessage(msg, "relay-source", true)

		deadline := time.Now().Add(3 * time.Second)
		for len(relayed.got()) == 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		globalHost = prevHost
		if g := relayed.got(); len(g) != 1 || g[0] != "zkblock" {
			t.Fatalf("p2p=%d: next hop got %v, want the block relayed once", p2p, g)
		}
	}
}
