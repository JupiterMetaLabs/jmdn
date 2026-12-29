package messaging

import (
	"crypto/rand"
	"testing"

	libp2pcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"gossipnode/config"
	"gossipnode/metrics"
)

func testPeerID(t *testing.T) peer.ID {
	t.Helper()
	priv, _, err := libp2pcrypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id, err := peer.IDFromPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func withPinnedSequencerID(t *testing.T, pin string) {
	t.Helper()
	prev := blockSenderPin
	blockSenderPin = func() string { return pin }
	t.Cleanup(func() { blockSenderPin = prev })
}

// With a pinned sequencer, only it may publish or directly send finalized
// blocks; with no pin everything is accepted (and the caller warns).
func TestAuthorizeBlockSender(t *testing.T) {
	seq := newLoopbackHost(t)
	other := newLoopbackHost(t)

	withPinnedSequencerID(t, "")
	if ok, enforced := AuthorizeBlockSender(other.ID().String()); !ok || enforced {
		t.Fatalf("no pin: want accept/unenforced, got ok=%v enforced=%v", ok, enforced)
	}

	withPinnedSequencerID(t, seq.ID().String())
	if ok, enforced := AuthorizeBlockSender(seq.ID().String()); !ok || !enforced {
		t.Fatalf("pinned sequencer must be accepted: ok=%v enforced=%v", ok, enforced)
	}
	if ok, _ := AuthorizeBlockSender(other.ID().String()); ok {
		t.Fatal("non-sequencer must be rejected when pinned")
	}
	if ok, _ := AuthorizeBlockSender(""); ok {
		t.Fatal("empty sender must be rejected when pinned")
	}
}

// A gossiped block whose publisher is not the pinned sequencer never reaches
// the apply path.
func TestHandleGossipedBlockMessageFrom_RejectsNonSequencerPublisher(t *testing.T) {
	seq := newLoopbackHost(t)
	other := newLoopbackHost(t)
	withPinnedSequencerID(t, seq.ID().String())

	before := testutil.ToFloat64(metrics.BlocksRejectedCounter.WithLabelValues("publisher_not_sequencer", "gossip"))
	blk := testBlock(77)
	HandleGossipedBlockMessageFrom(config.BlockMessage{Sender: "x", Nonce: "n", Block: blk, Type: "zkblock"}, other.ID())
	if testutil.ToFloat64(metrics.BlocksRejectedCounter.WithLabelValues("publisher_not_sequencer", "gossip"))-before != 1 {
		t.Fatal("block from a non-sequencer publisher was not rejected")
	}
}

// msg.Sender is unsigned: a relay that rewrites it on a genuine block must not
// become the RevealPush target. With a pin the target is always the pin;
// without one, msg.Sender is used only when it is the authenticated peer.
func TestRevealPushTarget(t *testing.T) {
	seq, relay := testPeerID(t), testPeerID(t)
	block := func(sender string) config.BlockMessage {
		return config.BlockMessage{Type: "zkblock", Sender: sender, Block: &config.ZKBlock{BlockNumber: 1}}
	}

	t.Run("no pin", func(t *testing.T) {
		withPinnedSequencerID(t, "")
		cases := []struct {
			name, sender, remote string
			want                 peer.ID
		}{
			{"direct from its sender", seq.String(), seq.String(), seq},
			{"gossip from its publisher", seq.String(), "gossip:" + seq.String(), seq},
			{"relay rewrote sender to itself", relay.String(), seq.String(), ""},
			{"relayed with genuine sender", seq.String(), relay.String(), ""},
			{"empty sender", "", seq.String(), ""},
		}
		for _, c := range cases {
			got, ok := revealPushTarget(block(c.sender), c.remote)
			if got != c.want || ok != (c.want != "") {
				t.Errorf("%s: got (%q, %v), want %q", c.name, got, ok, c.want)
			}
		}
	})

	t.Run("pinned", func(t *testing.T) {
		withPinnedSequencerID(t, seq.String())
		// A relay rewrote Sender to itself and delivered it itself: still the pin.
		if got, ok := revealPushTarget(block(relay.String()), relay.String()); !ok || got != seq {
			t.Fatalf("got (%q, %v), want the pinned sequencer %q", got, ok, seq)
		}
	})
}
