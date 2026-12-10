package Service

import (
	"context"
	"sync"
	"testing"

	Connector "gossipnode/Pubsub/Subscription"
	"gossipnode/config"
	AVCStruct "gossipnode/config/PubSubMessages"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
)

func newLeakTestHost(t *testing.T) host.Host {
	t.Helper()
	h, err := libp2p.New(libp2p.NoListenAddrs)
	if err != nil {
		t.Fatalf("libp2p.New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func newLeakTestGPS(t *testing.T, h host.Host) *AVCStruct.GossipPubSub {
	t.Helper()
	gps := AVCStruct.NewGossipPubSubBuilder(nil).
		SetHost(h).
		SetProtocol(config.BuddyNodesMessageProtocol).
		Build()
	if gps.GossipSubPS == nil {
		t.Fatal("GossipSub router not initialised")
	}
	return gps
}

// clearChannel releases every reference left on channel. The subscription
// manager is a process-wide singleton, so each test uses its own channel.
func clearChannel(t *testing.T, gps *AVCStruct.GossipPubSub, channel string) {
	t.Cleanup(func() {
		sm := Connector.GetSubscriptionManager(gps)
		for {
			if _, _, ok := sm.TopicStats(channel); !ok {
				return
			}
			_ = sm.Unsubscribe(channel)
		}
	})
}

// Regression test for the 2026-12-10 consensus handler leak. The sequencer
// asks every committee member to subscribe at the start of every round, and
// each request reaches HandleStreamSubscriptionRequest on a NEW
// SubscriptionService (ListenerHandler.handleAskForSubscription). Each call
// used to add one more routing handler, so after N rounds every consensus
// message was handled N times. It must register the handler once and still
// answer every request successfully.
func TestHandleStreamSubscriptionRequest_RepeatedRequestsRegisterOneHandler(t *testing.T) {
	const channel = "test-consensus-repeated-subscription-requests"
	const rounds = 25
	gps := newLeakTestGPS(t, newLeakTestHost(t))
	clearChannel(t, gps, channel)

	for i := 0; i < rounds; i++ {
		if err := NewSubscriptionService(gps).HandleStreamSubscriptionRequest(context.Background(), channel); err != nil {
			t.Fatalf("request %d: %v (every request must still succeed)", i, err)
		}
	}

	ref, handlers, ok := Connector.GetSubscriptionManager(gps).TopicStats(channel)
	if !ok {
		t.Fatal("channel not subscribed")
	}
	if ref != 1 || handlers != 1 {
		t.Fatalf("after %d subscription requests: ref_count=%d handlers=%d, want 1 and 1", rounds, ref, handlers)
	}
}

// Concurrent requests (two rounds' asks overlapping, or the sequencer's own
// subscribe racing a peer's ask) still register one handler.
func TestHandleStreamSubscriptionRequest_ConcurrentRequestsRegisterOneHandler(t *testing.T) {
	const channel = "test-consensus-concurrent-subscription-requests"
	const n = 32
	gps := newLeakTestGPS(t, newLeakTestHost(t))
	clearChannel(t, gps, channel)

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := NewSubscriptionService(gps).HandleStreamSubscriptionRequest(context.Background(), channel); err != nil {
				t.Errorf("request: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	if ref, handlers, ok := Connector.GetSubscriptionManager(gps).TopicStats(channel); !ok || ref != 1 || handlers != 1 {
		t.Fatalf("after %d concurrent requests: (ref_count, handlers, ok) = (%d, %d, %v), want (1, 1, true)", n, ref, handlers, ok)
	}
}

// The sequencer subscribes at the start of a round and Unsubscribes at its end
// (Consensus.Start, CleanupSubscriptions). The next round's request must
// subscribe again, not find a stale "already registered" state.
func TestHandleStreamSubscriptionRequest_SubscribesAgainAfterUnsubscribe(t *testing.T) {
	const channel = "test-consensus-subscribe-again-after-unsubscribe"
	gps := newLeakTestGPS(t, newLeakTestHost(t))
	clearChannel(t, gps, channel)
	sm := Connector.GetSubscriptionManager(gps)

	for round := 0; round < 3; round++ {
		if err := NewSubscriptionService(gps).HandleStreamSubscriptionRequest(context.Background(), channel); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if ref, handlers, ok := sm.TopicStats(channel); !ok || ref != 1 || handlers != 1 {
			t.Fatalf("round %d: (ref_count, handlers, ok) = (%d, %d, %v), want (1, 1, true)", round, ref, handlers, ok)
		}
		if err := Connector.Unsubscribe(gps, channel); err != nil {
			t.Fatalf("round %d: Unsubscribe: %v", round, err)
		}
		if _, _, ok := sm.TopicStats(channel); ok {
			t.Fatalf("round %d: still subscribed after the round's Unsubscribe", round)
		}
	}
}

// The guard is per (pubsub instance, channel): a request through another
// GossipPubSub instance registers that instance's handler, so replacing the
// instance never leaves the channel without a handler for it.
func TestHandleStreamSubscriptionRequest_PerPubSubInstance(t *testing.T) {
	const channel = "test-consensus-subscription-per-pubsub-instance"
	h := newLeakTestHost(t)
	gpsA, gpsB := newLeakTestGPS(t, h), newLeakTestGPS(t, h)
	clearChannel(t, gpsA, channel)

	for i := 0; i < 3; i++ {
		for _, gps := range []*AVCStruct.GossipPubSub{gpsA, gpsB} {
			if err := NewSubscriptionService(gps).HandleStreamSubscriptionRequest(context.Background(), channel); err != nil {
				t.Fatal(err)
			}
		}
	}
	if ref, handlers, ok := Connector.GetSubscriptionManager(gpsA).TopicStats(channel); !ok || ref != 2 || handlers != 2 {
		t.Fatalf("(ref_count, handlers, ok) = (%d, %d, %v), want (2, 2, true): one handler per instance", ref, handlers, ok)
	}
}
