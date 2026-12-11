package Service

import (
	"context"
	"testing"

	Connector "gossipnode/Pubsub/Subscription"
	"gossipnode/config"
	"gossipnode/config/PubSubMessages"
	"gossipnode/config/settings"
)

// A validator keeps its consensus routing subscription for the life of the
// node. Since #333 the topic has one keyed routing handler, so releasing it on
// END_PUBSUB would leave the validator deaf to consensus until the next
// subscription request; and where no sequencer pin is enforced any peer could
// send END_PUBSUB and do that every round. END_PUBSUB is therefore logged and
// forwarded to the BFT adapter only: the subscription stays at (1, 1) whoever
// sends it, and the next round's request adds nothing.
func TestEndPubSub_KeepsConsensusRoutingSubscription(t *testing.T) {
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
	// From any other peer it is dropped by the sequencer check.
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
	if ref, handlers, ok := sm.TopicStats(channel); !ok || ref != 1 || handlers != 1 {
		t.Fatalf("after the sequencer's END_PUBSUB: (ref_count, handlers, ok) = (%d, %d, %v), want (1, 1, true): the routing subscription must survive", ref, handlers, ok)
	}

	if err := NewSubscriptionService(gps).HandleStreamSubscriptionRequest(context.Background(), channel); err != nil {
		t.Fatalf("next round's request: %v", err)
	}
	if ref, handlers, ok := sm.TopicStats(channel); !ok || ref != 1 || handlers != 1 {
		t.Fatalf("after the next request: (ref_count, handlers, ok) = (%d, %d, %v), want (1, 1, true): nothing added", ref, handlers, ok)
	}
}
