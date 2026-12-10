package Service

import (
	"context"
	"testing"

	Connector "gossipnode/Pubsub/Subscription"
	"gossipnode/config"
	"gossipnode/config/PubSubMessages"
	"gossipnode/config/settings"
)

// The consensus channel's subscription on a validator is round-scoped
// (config.PubSub_ConsensusChannel): an END_PUBSUB the node accepts releases
// it, and the next round's subscription request registers the routing
// handler again. This pins that contract after #333 made the handler keyed:
// one END_PUBSUB takes the topic from (1, 1) to unsubscribed, and the next
// request restores (1, 1). Who may send END_PUBSUB is decided before this
// point (sequencerControlAllowed, H5); here it comes from the pinned
// sequencer, signed, as on a production validator.
func TestEndPubSub_ReleasesConsensusRoutingUntilTheNextRequest(t *testing.T) {
	channel := config.PubSub_ConsensusChannel
	gps := newLeakTestGPS(t, newLeakTestHost(t))
	clearChannel(t, gps, channel)
	sm := Connector.GetSubscriptionManager(gps)

	if !settings.IsLoaded() {
		if _, err := settings.Load(); err != nil {
			t.Fatal(err)
		}
	}
	c := settings.Get()
	prevPin := c.Consensus.SequencerPinnedPeerID
	c.Consensus.SequencerPinnedPeerID = gps.Host.ID().String()
	t.Cleanup(func() { c.Consensus.SequencerPinnedPeerID = prevPin })

	svc := NewSubscriptionService(gps)
	if err := svc.HandleStreamSubscriptionRequest(context.Background(), channel); err != nil {
		t.Fatalf("HandleStreamSubscriptionRequest: %v", err)
	}
	if ref, handlers, ok := sm.TopicStats(channel); !ok || ref != 1 || handlers != 1 {
		t.Fatalf("after the request: (ref_count, handlers, ok) = (%d, %d, %v), want (1, 1, true)", ref, handlers, ok)
	}

	end := &PubSubMessages.GossipMessage{
		ID:     "end-1",
		Topic:  channel,
		Sender: gps.Host.ID(),
		// gossipsub verified the publisher's signature
		SenderAuthenticated: true,
		Data: &PubSubMessages.Message{
			Sender:  gps.Host.ID(),
			ACK:     &PubSubMessages.ACK{Status: "end", Stage: config.Type_EndPubSub},
			RoundID: "1-test",
		},
	}
	// From any other peer it is dropped before it reaches the release.
	forged := *end
	forged.Sender = controlTestPeer(t)
	if err := svc.handleReceivedMessage(context.Background(), &forged); err != nil {
		t.Fatalf("handleReceivedMessage(forged END_PUBSUB): %v", err)
	}
	if ref, handlers, ok := sm.TopicStats(channel); !ok || ref != 1 || handlers != 1 {
		t.Fatalf("after an END_PUBSUB from another peer: (ref_count, handlers, ok) = (%d, %d, %v), want (1, 1, true)", ref, handlers, ok)
	}

	if err := svc.handleReceivedMessage(context.Background(), end); err != nil {
		t.Fatalf("handleReceivedMessage(END_PUBSUB): %v", err)
	}
	if ref, handlers, ok := sm.TopicStats(channel); ok {
		t.Fatalf("after END_PUBSUB: still subscribed (ref_count=%d handlers=%d), want released", ref, handlers)
	}

	if err := NewSubscriptionService(gps).HandleStreamSubscriptionRequest(context.Background(), channel); err != nil {
		t.Fatalf("next round's request: %v", err)
	}
	if ref, handlers, ok := sm.TopicStats(channel); !ok || ref != 1 || handlers != 1 {
		t.Fatalf("after the next request: (ref_count, handlers, ok) = (%d, %d, %v), want (1, 1, true)", ref, handlers, ok)
	}
}
