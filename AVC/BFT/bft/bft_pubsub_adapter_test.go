package bft

import (
	"context"
	"testing"

	Subscription "gossipnode/Pubsub/Subscription"
	"gossipnode/config"
	"gossipnode/config/PubSubMessages"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/peer"
)

func newAdapterTestGPS(t *testing.T, channel string) *PubSubMessages.GossipPubSub {
	t.Helper()
	h, err := libp2p.New(libp2p.NoListenAddrs)
	if err != nil {
		t.Fatalf("libp2p.New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	gps := PubSubMessages.NewGossipPubSubBuilder(nil).
		SetHost(h).
		SetProtocol(config.BuddyNodesMessageProtocol).
		Build()
	if gps.GossipSubPS == nil {
		t.Fatal("GossipSub router not initialised")
	}
	gps.Mutex.Lock()
	gps.ChannelAccess[channel] = &PubSubMessages.ChannelAccess{
		ChannelName:  channel,
		AllowedPeers: map[peer.ID]bool{h.ID(): true},
		IsPublic:     true,
		Creator:      h.ID(),
	}
	gps.Mutex.Unlock()
	// The subscription manager is a process-wide singleton: release whatever
	// this test leaves on channel.
	t.Cleanup(func() {
		sm := Subscription.GetSubscriptionManager(gps)
		for {
			if _, _, ok := sm.TopicStats(channel); !ok {
				return
			}
			_ = sm.Unsubscribe(channel)
		}
	})
	return gps
}

func endPubSubMessage() *PubSubMessages.GossipMessage {
	return &PubSubMessages.GossipMessage{Data: &PubSubMessages.Message{RoundID: "round-1"}}
}

// The adapter never releases the consensus channel. On END_PUBSUB,
// SubscriptionService has already released that channel's round-scoped
// subscription once (its keyed routing handler, #333) before it calls the
// adapter, so an Unsubscribe here would be a second release: it would drop
// another caller's reference, or fail when none is left. The test runs the
// adapter alone, with the routing handler still registered, and checks that
// the adapter leaves it in place.
func TestHandleEndPubSub_KeepsConsensusRoutingHandler(t *testing.T) {
	channel := config.PubSub_ConsensusChannel
	gps := newAdapterTestGPS(t, channel)

	if _, err := Subscription.SubscribeOnce(context.Background(), gps, channel, "test.route", func(*PubSubMessages.GossipMessage) {}); err != nil {
		t.Fatalf("SubscribeOnce: %v", err)
	}

	adapter := &BFTPubSubAdapter{gps: gps, channelName: channel}
	if err := adapter.HandleEndPubSub(endPubSubMessage()); err != nil {
		t.Fatalf("HandleEndPubSub: %v", err)
	}

	ref, handlers, ok := Subscription.GetSubscriptionManager(gps).TopicStats(channel)
	if !ok || ref != 1 || handlers != 1 {
		t.Fatalf("after END_PUBSUB: subscribed=%v ref_count=%d handlers=%d, want the routing handler kept (true, 1, 1)", ok, ref, handlers)
	}
}

// On any other channel the adapter still releases its own subscription.
func TestHandleEndPubSub_UnsubscribesOtherChannels(t *testing.T) {
	const channel = "test-bft-adapter-own-channel"
	gps := newAdapterTestGPS(t, channel)

	if err := Subscription.Subscribe(context.Background(), gps, channel, func(*PubSubMessages.GossipMessage) {}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	adapter := &BFTPubSubAdapter{gps: gps, channelName: channel}
	if err := adapter.HandleEndPubSub(endPubSubMessage()); err != nil {
		t.Fatalf("HandleEndPubSub: %v", err)
	}

	if _, _, ok := Subscription.GetSubscriptionManager(gps).TopicStats(channel); ok {
		t.Fatal("after END_PUBSUB the adapter's own channel is still subscribed, want it released")
	}
}
