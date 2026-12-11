package Service

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	Connector "gossipnode/Pubsub/Subscription"
	"gossipnode/config"
	"gossipnode/config/PubSubMessages"
	"gossipnode/config/settings"
)

// VERIFY_SUBSCRIPTION comes only from the sequencer (Sequencer.VerifySubscriptions
// -> VerificationService). Each one makes a validator log three Info lines and
// publish a "Subscription verified" reply, and a validator stays subscribed to
// the consensus topic for the life of the node, so where a sequencer pin is
// enforced a VERIFY_SUBSCRIPTION from any other peer must be dropped: no reply.
// The pinned sequencer's request still gets exactly one reply.
func TestVerifySubscription_OnlyTheSequencerGetsAReply(t *testing.T) {
	channel := config.PubSub_ConsensusChannel
	gps := newLeakTestGPS(t, newLeakTestHost(t))
	clearChannel(t, gps, channel)

	if !settings.IsLoaded() {
		if _, err := settings.Load(); err != nil {
			t.Fatal(err)
		}
	}
	c := settings.Get()
	prevPin := c.Consensus.SequencerPinnedPeerID
	sequencer := controlTestPeer(t)
	c.Consensus.SequencerPinnedPeerID = sequencer.String()
	t.Cleanup(func() { c.Consensus.SequencerPinnedPeerID = prevPin })

	svc := NewSubscriptionService(gps)
	if err := svc.HandleStreamSubscriptionRequest(context.Background(), channel); err != nil {
		t.Fatalf("HandleStreamSubscriptionRequest: %v", err)
	}

	// Count the "Subscription verified" replies this node publishes (gossipsub
	// delivers a host's own publications to its local subscriptions).
	var replies atomic.Int64
	if _, err := Connector.SubscribeOnce(context.Background(), gps, channel, "test.verify-replies",
		func(m *PubSubMessages.GossipMessage) {
			if m.Data != nil && m.Data.Message == "Subscription verified" {
				replies.Add(1)
			}
		}); err != nil {
		t.Fatalf("SubscribeOnce: %v", err)
	}

	request := func(from string) *PubSubMessages.GossipMessage {
		return &PubSubMessages.GossipMessage{
			ID:                  "verify-" + from,
			Topic:               channel,
			SenderAuthenticated: true, // gossipsub verified the publisher's signature
			Data: &PubSubMessages.Message{
				Message: "Verify Subscription",
				ACK:     &PubSubMessages.ACK{Status: config.Type_ACK_True, Stage: config.Type_VerifySubscription},
			},
		}
	}

	forged := request("other")
	forged.Sender = controlTestPeer(t)
	if err := svc.handleReceivedMessage(context.Background(), forged); err != nil {
		t.Fatalf("handleReceivedMessage(forged VERIFY_SUBSCRIPTION): %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	if got := replies.Load(); got != 0 {
		t.Fatalf("a VERIFY_SUBSCRIPTION from a non-sequencer peer got %d reply(ies), want 0 (dropped)", got)
	}

	real := request("sequencer")
	real.Sender = sequencer
	if err := svc.handleReceivedMessage(context.Background(), real); err != nil {
		t.Fatalf("handleReceivedMessage(VERIFY_SUBSCRIPTION): %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for replies.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := replies.Load(); got != 1 {
		t.Fatalf("the pinned sequencer's VERIFY_SUBSCRIPTION got %d reply(ies), want 1", got)
	}
}
