package Subscription

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gossipnode/config"
	"gossipnode/config/PubSubMessages"

	"github.com/libp2p/go-libp2p"
)

// newManagerTestGPS returns a GossipPubSub on a fresh in-process libp2p host
// (no listen addresses, no peers) with topic defined as a public channel.
// Messages published on the host's own router are delivered to its local
// subscriptions, so the real dispatch path runs without a network.
func newManagerTestGPS(t *testing.T, topic string) *PubSubMessages.GossipPubSub {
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
	gps.ChannelAccess[topic] = &PubSubMessages.ChannelAccess{
		ChannelName: topic,
		IsPublic:    true,
		Creator:     h.ID(),
	}
	return gps
}

// cleanupTopic drops whatever is left of topic's subscription. The manager is
// a process-wide singleton, so each test uses its own topic and clears it.
func cleanupTopic(t *testing.T, sm *SubscriptionManager, topic string) {
	t.Cleanup(func() {
		for {
			if _, _, ok := sm.TopicStats(topic); !ok {
				return
			}
			_ = sm.Unsubscribe(topic)
		}
	})
}

// publishOne publishes one message on topic through gps's router.
func publishOne(t *testing.T, gps *PubSubMessages.GossipPubSub, topic string) {
	t.Helper()
	pt, err := gps.GetOrJoinTopic(topic)
	if err != nil {
		t.Fatalf("GetOrJoinTopic: %v", err)
	}
	data, err := json.Marshal(PubSubMessages.Message{Sender: gps.Host.ID(), Message: "probe", Timestamp: time.Now().UTC().Unix()})
	if err != nil {
		t.Fatal(err)
	}
	if err := pt.Publish(context.Background(), data); err != nil {
		t.Fatalf("Publish: %v", err)
	}
}

// waitDeliveries waits until count reaches want, then a little longer to catch
// extra deliveries, and returns the final count.
func waitDeliveries(count *atomic.Int64, want int64) int64 {
	deadline := time.Now().Add(5 * time.Second)
	for count.Load() < want && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	return count.Load()
}

// The mechanism behind the 2026-12-10 consensus handler leak: Subscribe adds a
// handler on every call and each message goes to every handler. This is the
// Subscribe contract (callers pair it with Unsubscribe) and is kept.
func TestSubscribe_EveryCallAddsAHandler(t *testing.T) {
	const topic = "test-subscribe-every-call-adds-a-handler"
	const n = 5
	gps := newManagerTestGPS(t, topic)
	sm := GetSubscriptionManager(gps)
	cleanupTopic(t, sm, topic)

	var deliveries atomic.Int64
	for i := 0; i < n; i++ {
		if err := sm.Subscribe(context.Background(), topic, func(*PubSubMessages.GossipMessage) { deliveries.Add(1) }); err != nil {
			t.Fatalf("Subscribe %d: %v", i, err)
		}
	}
	if ref, handlers, ok := sm.TopicStats(topic); !ok || ref != n || handlers != n {
		t.Fatalf("TopicStats = (%d, %d, %v), want (%d, %d, true)", ref, handlers, ok, n, n)
	}

	publishOne(t, gps, topic)
	if got := waitDeliveries(&deliveries, n); got != n {
		t.Fatalf("one message delivered %d times, want %d (one per Subscribe)", got, n)
	}
}

// Repeated SubscribeOnce calls with one key register one handler and take one
// reference, so a message is delivered exactly once.
func TestSubscribeOnce_RepeatedCallsDeliverOnce(t *testing.T) {
	const topic = "test-subscribe-once-repeated-calls-deliver-once"
	const n = 50
	gps := newManagerTestGPS(t, topic)
	sm := GetSubscriptionManager(gps)
	cleanupTopic(t, sm, topic)

	var deliveries atomic.Int64
	for i := 0; i < n; i++ {
		added, err := sm.SubscribeOnce(context.Background(), topic, "router", func(*PubSubMessages.GossipMessage) { deliveries.Add(1) })
		if err != nil {
			t.Fatalf("SubscribeOnce %d: %v", i, err)
		}
		if added != (i == 0) {
			t.Fatalf("SubscribeOnce %d: added = %v, want %v", i, added, i == 0)
		}
	}
	if ref, handlers, ok := sm.TopicStats(topic); !ok || ref != 1 || handlers != 1 {
		t.Fatalf("TopicStats = (%d, %d, %v), want (1, 1, true)", ref, handlers, ok)
	}

	publishOne(t, gps, topic)
	if got := waitDeliveries(&deliveries, 1); got != 1 {
		t.Fatalf("one message delivered %d times, want 1", got)
	}
}

// Once the handler is gone (here: Unsubscribe tore the subscription down), the
// next SubscribeOnce registers it again, so a teardown never leaves the topic
// without its handler.
func TestSubscribeOnce_RegistersAgainAfterUnsubscribe(t *testing.T) {
	const topic = "test-subscribe-once-registers-again-after-unsubscribe"
	gps := newManagerTestGPS(t, topic)
	sm := GetSubscriptionManager(gps)
	cleanupTopic(t, sm, topic)

	var deliveries atomic.Int64
	handler := func(*PubSubMessages.GossipMessage) { deliveries.Add(1) }
	if added, err := sm.SubscribeOnce(context.Background(), topic, "router", handler); err != nil || !added {
		t.Fatalf("first SubscribeOnce = (%v, %v), want (true, nil)", added, err)
	}
	if err := sm.Unsubscribe(topic); err != nil {
		t.Fatalf("Unsubscribe: %v", err)
	}
	if _, _, ok := sm.TopicStats(topic); ok {
		t.Fatal("topic still subscribed after its only reference was released")
	}
	if added, err := sm.SubscribeOnce(context.Background(), topic, "router", handler); err != nil || !added {
		t.Fatalf("SubscribeOnce after Unsubscribe = (%v, %v), want (true, nil)", added, err)
	}

	publishOne(t, gps, topic)
	if got := waitDeliveries(&deliveries, 1); got != 1 {
		t.Fatalf("one message delivered %d times, want 1", got)
	}
}

// Keys are independent of each other and of Subscribe's anonymous handlers;
// Unsubscribe still releases one reference and the most recent handler.
func TestSubscribeOnce_KeysAreIndependent(t *testing.T) {
	const topic = "test-subscribe-once-keys-are-independent"
	gps := newManagerTestGPS(t, topic)
	sm := GetSubscriptionManager(gps)
	cleanupTopic(t, sm, topic)

	nop := func(*PubSubMessages.GossipMessage) {}
	ctx := context.Background()
	mustAdd := func(key string, want bool) {
		t.Helper()
		added, err := sm.SubscribeOnce(ctx, topic, key, nop)
		if err != nil || added != want {
			t.Fatalf("SubscribeOnce(%q) = (%v, %v), want (%v, nil)", key, added, err, want)
		}
	}
	mustAdd("a", true)
	mustAdd("b", true)
	if err := sm.Subscribe(ctx, topic, nop); err != nil {
		t.Fatal(err)
	}
	mustAdd("a", false)
	mustAdd("b", false)
	if ref, handlers, _ := sm.TopicStats(topic); ref != 3 || handlers != 3 {
		t.Fatalf("TopicStats = (%d, %d), want (3, 3)", ref, handlers)
	}

	// Releases the anonymous handler (the most recent); "b" is still there.
	if err := sm.Unsubscribe(topic); err != nil {
		t.Fatal(err)
	}
	mustAdd("b", false)
	// Releases "b"; the next SubscribeOnce("b") adds it back.
	if err := sm.Unsubscribe(topic); err != nil {
		t.Fatal(err)
	}
	mustAdd("b", true)
	if ref, handlers, _ := sm.TopicStats(topic); ref != 2 || handlers != 2 {
		t.Fatalf("TopicStats = (%d, %d), want (2, 2)", ref, handlers)
	}

	if _, err := sm.SubscribeOnce(ctx, topic, "", nop); err == nil {
		t.Fatal("SubscribeOnce with an empty key must fail")
	}
	if _, err := sm.SubscribeOnce(ctx, topic, "c", nil); err == nil {
		t.Fatal("SubscribeOnce with a nil handler must fail")
	}
}

// Concurrent SubscribeOnce calls with one key add exactly one handler.
func TestSubscribeOnce_Concurrent(t *testing.T) {
	const topic = "test-subscribe-once-concurrent"
	const n = 32
	gps := newManagerTestGPS(t, topic)
	sm := GetSubscriptionManager(gps)
	cleanupTopic(t, sm, topic)

	var added atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, err := sm.SubscribeOnce(context.Background(), topic, "router", func(*PubSubMessages.GossipMessage) {})
			if err != nil {
				t.Errorf("SubscribeOnce: %v", err)
			}
			if ok {
				added.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := added.Load(); got != 1 {
		t.Fatalf("%d concurrent SubscribeOnce calls added %d handlers, want 1", n, got)
	}
	if ref, handlers, ok := sm.TopicStats(topic); !ok || ref != 1 || handlers != 1 {
		t.Fatalf("TopicStats = (%d, %d, %v), want (1, 1, true)", ref, handlers, ok)
	}
}

// TestUnsubscribeKeepsKeyedHandler: a plain Subscribe registered before the
// keyed routing handler, then that plain caller's Unsubscribe, must remove the
// plain handler, not the keyed one (review PP-706c71). Otherwise the topic stays
// live with no routing handler until the next SubscribeOnce.
func TestUnsubscribeKeepsKeyedHandler(t *testing.T) {
	const topic = "test-unsub-keeps-keyed"
	gps := newManagerTestGPS(t, topic)
	sm := GetSubscriptionManager(gps)
	cleanupTopic(t, sm, topic)
	var routed, plain atomic.Int64
	ctx := context.Background()
	if err := sm.Subscribe(ctx, topic, func(*PubSubMessages.GossipMessage) { plain.Add(1) }); err != nil {
		t.Fatal(err)
	}
	if added, err := sm.SubscribeOnce(ctx, topic, "route", func(*PubSubMessages.GossipMessage) { routed.Add(1) }); err != nil || !added {
		t.Fatalf("SubscribeOnce: added=%v err=%v", added, err)
	}
	if err := sm.Unsubscribe(topic); err != nil {
		t.Fatal(err)
	}
	ref, h, ok := sm.TopicStats(topic)
	if !ok || ref != 1 || h != 1 {
		t.Fatalf("after the plain caller's Unsubscribe: ref=%d handlers=%d ok=%v, want 1/1/true", ref, h, ok)
	}
	publishOne(t, gps, topic)
	waitDeliveries(&routed, 1)
	if routed.Load() != 1 || plain.Load() != 0 {
		t.Fatalf("routed=%d plain=%d, want 1/0: the keyed handler must survive", routed.Load(), plain.Load())
	}
}
