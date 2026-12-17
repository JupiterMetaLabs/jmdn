package Subscription

import (
	"context"
	"sync/atomic"
	"testing"

	"gossipnode/config"
	"gossipnode/config/PubSubMessages"
	"gossipnode/metrics"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func handlersGauge(label string) float64 {
	return testutil.ToFloat64(metrics.PubsubHandlersGauge.WithLabelValues(label))
}

func messagesReceived(label string) float64 {
	return testutil.ToFloat64(metrics.PubsubMessagesReceivedTotal.WithLabelValues(label))
}

func handlerInvocations(label string) float64 {
	return testutil.ToFloat64(metrics.PubsubHandlerInvocationsTotal.WithLabelValues(label))
}

// The topic label is a fixed enum: a topic name never becomes a label value,
// so a new or hostile topic cannot mint a series (CONTRIBUTING.md, "Logging and metrics").
func TestTopicLabel_IsBounded(t *testing.T) {
	cases := map[string]string{
		config.PubSub_ConsensusChannel: "consensus",
		config.PubSub_L1CommitChannel:  "l1_commit",
		config.Pubsub_CRDTSync:         "crdt_sync",
		config.PubSub_BlockPropagation: "block_propagation",
		"pubsub-consensus/2.0.0":       "other",
		"":                             "other",
		"anything-a-peer-sends":        "other",
	}
	for topic, want := range cases {
		if got := topicLabel(topic); got != want {
			t.Errorf("topicLabel(%q) = %q, want %q", topic, got, want)
		}
	}
}

// jmdn_pubsub_handlers follows every change to a topic's handler list, and
// for a label shared by several topics it is their sum. A gauge that only
// grows, or that one topic overwrites for another, would hide the next leak.
func TestMetrics_HandlerGaugeFollowsRegistrations(t *testing.T) {
	const topicA = "test-metrics-handler-gauge-a"
	const topicB = "test-metrics-handler-gauge-b"
	gps := newManagerTestGPS(t, topicA)
	gps.ChannelAccess[topicB] = &PubSubMessages.ChannelAccess{ChannelName: topicB, IsPublic: true, Creator: gps.Host.ID()}
	sm := GetSubscriptionManager(gps)
	cleanupTopic(t, sm, topicA)
	cleanupTopic(t, sm, topicB)

	ctx := context.Background()
	noop := func(*PubSubMessages.GossipMessage) {}
	base := handlersGauge("other")
	expect := func(step string, want float64) {
		t.Helper()
		if got := handlersGauge("other") - base; got != want {
			t.Fatalf("%s: jmdn_pubsub_handlers{topic=\"other\"} = base%+v, want base%+v", step, got, want)
		}
	}

	for i := 0; i < 5; i++ {
		if _, err := sm.SubscribeOnce(ctx, topicA, "route", noop); err != nil {
			t.Fatal(err)
		}
	}
	expect("5x SubscribeOnce, one key", 1)

	if err := sm.Subscribe(ctx, topicA, noop); err != nil {
		t.Fatal(err)
	}
	expect("plus a plain Subscribe on A", 2)

	if err := sm.Subscribe(ctx, topicB, noop); err != nil {
		t.Fatal(err)
	}
	expect("plus a Subscribe on B (same label)", 3)

	if err := sm.Unsubscribe(topicA); err != nil {
		t.Fatal(err)
	}
	expect("Unsubscribe A drops the plain handler", 2)

	if err := sm.Unsubscribe(topicA); err != nil {
		t.Fatal(err)
	}
	expect("Unsubscribe A again tears A down", 1)

	if err := sm.Unsubscribe(topicB); err != nil {
		t.Fatal(err)
	}
	expect("Unsubscribe B", 0)
}

// One message on a topic with three handlers counts one received message and
// three handler invocations. The ratio is the per-message fan-out the
// 2026-12-10 leak pushed to 459.
func TestMetrics_FanoutCounters(t *testing.T) {
	const topic = "test-metrics-fanout-counters"
	const handlers = 3
	gps := newManagerTestGPS(t, topic)
	sm := GetSubscriptionManager(gps)
	cleanupTopic(t, sm, topic)

	var deliveries atomic.Int64
	for i := 0; i < handlers; i++ {
		if err := sm.Subscribe(context.Background(), topic, func(*PubSubMessages.GossipMessage) { deliveries.Add(1) }); err != nil {
			t.Fatal(err)
		}
	}

	msgsBefore := messagesReceived("other")
	callsBefore := handlerInvocations("other")

	publishOne(t, gps, topic)
	if got := waitDeliveries(&deliveries, handlers); got != handlers {
		t.Fatalf("delivered %d times, want %d", got, handlers)
	}

	if got := messagesReceived("other") - msgsBefore; got != 1 {
		t.Errorf("jmdn_pubsub_messages_received_total grew by %v, want 1 (once per message)", got)
	}
	if got := handlerInvocations("other") - callsBefore; got != handlers {
		t.Errorf("jmdn_pubsub_handler_invocations_total grew by %v, want %d (once per handler call)", got, handlers)
	}
}
