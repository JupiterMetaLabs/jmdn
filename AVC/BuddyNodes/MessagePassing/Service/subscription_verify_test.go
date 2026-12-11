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

// Two different messages share the VERIFY_SUBSCRIPTION stage: the sequencer's
// request (Sequencer.VerifySubscriptions -> VerificationService) and every
// validator's "Subscription verified" reply. A validator stays subscribed to the
// consensus topic for the life of the node, so each round it receives the
// request, every other validator's reply and its own reply echo.
//
// Only the request may cause work (log + reply), so only requests are gated on
// the sequencer: where a pin is enforced, a request from any other peer is
// dropped with no reply. Replies and the node's own echo are ignored silently,
// before that gate: an honest round must never hit the "not published by the
// sequencer" drop path (which logs at Warn), on validators or on the sequencer.
func TestVerifySubscription_GatesRequestsIgnoresReplies(t *testing.T) {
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
			if m.Data != nil && m.Data.Message == verifySubscriptionReply {
				replies.Add(1)
			}
		}); err != nil {
		t.Fatalf("SubscribeOnce: %v", err)
	}

	// Every time the sequencer-only drop path runs (it logs a Warn).
	var drops atomic.Int64
	hook := func(*PubSubMessages.GossipMessage) { drops.Add(1) }
	sequencerControlDropHook.Store(&hook)
	t.Cleanup(func() { sequencerControlDropHook.Store(nil) })

	reply := func(from string) *PubSubMessages.GossipMessage {
		return &PubSubMessages.GossipMessage{
			ID:                  "reply-" + from,
			Topic:               channel,
			SenderAuthenticated: true,
			Data: &PubSubMessages.Message{
				Message: verifySubscriptionReply,
				ACK:     &PubSubMessages.ACK{Status: config.Type_ACK_True, Stage: config.Type_VerifySubscription},
			},
		}
	}
	// An honest round: another validator's reply and this node's own echo.
	other := reply("other-validator")
	other.Sender = controlTestPeer(t)
	own := reply("own-echo")
	own.Sender = gps.Host.ID()
	for _, m := range []*PubSubMessages.GossipMessage{other, own} {
		if err := svc.handleReceivedMessage(context.Background(), m); err != nil {
			t.Fatalf("handleReceivedMessage(%s): %v", m.ID, err)
		}
	}
	if got := drops.Load(); got != 0 {
		t.Fatalf("%d reply/echo message(s) hit the sequencer-only drop path (a Warn each), want 0: replies must be ignored silently", got)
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
		t.Fatalf("a reply, echo or forged request got %d reply(ies), want 0", got)
	}
	if got := drops.Load(); got != 1 {
		t.Fatalf("the forged request hit the drop path %d time(s), want 1", got)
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
	time.Sleep(300 * time.Millisecond) // this node's own reply echo comes back through the routing handler
	if got := drops.Load(); got != 1 {
		t.Fatalf("drop path ran %d time(s) after the real request, want still 1 (its reply echo must be ignored silently)", got)
	}
}
