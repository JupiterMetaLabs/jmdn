package Service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"gossipnode/config/PubSubMessages"

	"go.opentelemetry.io/otel/trace"
)

// The routing handler registered by HandleStreamSubscriptionRequest outlives
// the request that registered it: SubscribeOnce keeps the first request's
// closure for as long as the node runs. Each message it handles must
// therefore not run under that request's context. Its span has ended, so
// every log line would carry the first request's trace_id and every child
// span would hang under it, and the request's cancellation must not reach
// message handling.
func TestHandleStreamSubscriptionRequest_RoutesMessagesOutsideTheRequestContext(t *testing.T) {
	const channel = "test-consensus-route-context"
	gps := newLeakTestGPS(t, newLeakTestHost(t))
	clearChannel(t, gps, channel)

	requestSpan := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{0x01},
		SpanID:     trace.SpanID{0x01},
		TraceFlags: trace.FlagsSampled,
	})
	requestCtx, endRequest := context.WithCancel(trace.ContextWithSpanContext(context.Background(), requestSpan))

	routed := make(chan context.Context, 1)
	hook := routeHook(func(ctx context.Context, _ *PubSubMessages.GossipMessage) {
		select {
		case routed <- ctx:
		default:
		}
	})
	routeMessageHook.Store(&hook)
	t.Cleanup(func() { routeMessageHook.Store(nil) })

	if err := NewSubscriptionService(gps).HandleStreamSubscriptionRequest(requestCtx, channel); err != nil {
		t.Fatalf("HandleStreamSubscriptionRequest: %v", err)
	}
	endRequest() // the request is over, as when handleAskForSubscription returns

	publishRouteTestMessage(t, gps, channel)

	select {
	case ctx := <-routed:
		if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
			t.Fatalf("message handled under trace %s, want no inherited span (the request's span has ended)", sc.TraceID())
		}
		if err := ctx.Err(); err != nil {
			t.Fatalf("message handled with a cancelled context (%v): the request's cancellation reached message handling", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no message reached the routing handler")
	}
}

func publishRouteTestMessage(t *testing.T, gps *PubSubMessages.GossipPubSub, topic string) {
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
