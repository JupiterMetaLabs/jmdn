package Subscription

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"gossipnode/config"
	"gossipnode/config/GRO"
	"gossipnode/config/PubSubMessages"
	"gossipnode/metrics"

	"github.com/JupiterMetaLabs/ion"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"go.opentelemetry.io/otel/attribute"
)

// ManagedSubscription represents a subscription managed by the SubscriptionManager
type ManagedSubscription struct {
	topic       string
	pubsubTopic *pubsub.Topic // Track the topic for cleanup
	sub         *pubsub.Subscription
	cancel      context.CancelFunc
	handlers    []registeredHandler // Support multiple handlers
	refCount    int                 // Track how many times this topic was subscribed
	createdAt   time.Time
}

// registeredHandler is one handler on a ManagedSubscription. key is empty for
// handlers added by Subscribe; SubscribeOnce sets it so a second registration
// under the same key can be recognised and skipped.
type registeredHandler struct {
	key string
	fn  func(*PubSubMessages.GossipMessage)
}

// hasHandlerKey reports whether a handler registered under key is still on
// this subscription. Callers hold sm.mutex.
func (m *ManagedSubscription) hasHandlerKey(key string) bool {
	for _, h := range m.handlers {
		if h.key == key {
			return true
		}
	}
	return false
}

// SubscriptionManager manages all active subscriptions globally
type SubscriptionManager struct {
	subscriptions map[string]*ManagedSubscription
	mutex         sync.RWMutex
	gps           *PubSubMessages.GossipPubSub
}

// Global singleton instance
var (
	globalSubManager      *SubscriptionManager
	globalSubManagerOnce  sync.Once
	globalSubManagerMutex sync.Mutex
)

// GetSubscriptionManager returns the global subscription manager singleton
func GetSubscriptionManager(gps *PubSubMessages.GossipPubSub) *SubscriptionManager {
	globalSubManagerOnce.Do(func() {
		globalSubManager = &SubscriptionManager{
			subscriptions: make(map[string]*ManagedSubscription),
			gps:           gps,
		}
		logger().Info(context.Background(), "Initialized global SubscriptionManager (singleton)")
	})

	// Update gps reference if needed (in case it changes)
	globalSubManagerMutex.Lock()
	if globalSubManager.gps != gps {
		globalSubManager.gps = gps
	}
	globalSubManagerMutex.Unlock()

	return globalSubManager
}

// Subscribe subscribes to a topic. If the topic is already subscribed, it
// takes another reference and adds handler to the topic's handler list: every
// call adds a handler, and each message is delivered to every handler. Pair
// each call with an Unsubscribe.
func (sm *SubscriptionManager) Subscribe(logger_ctx context.Context, topic string, handler func(*PubSubMessages.GossipMessage)) error {
	_, err := sm.subscribe(logger_ctx, topic, "", handler)
	return err
}

// SubscribeOnce is Subscribe for a handler that must be registered at most
// once per topic. If a handler registered under key is already on the topic's
// live subscription, it changes nothing (no handler is added and no reference
// is taken) and returns false. Otherwise it behaves as Subscribe and returns
// true. Once the handler is removed (Unsubscribe drops plain handlers first,
// then keyed ones; or the subscription loop exits on a read error and deletes
// the entry), the next SubscribeOnce with the same key registers it again. A
// subscription whose loop stopped by context cancellation keeps its entry, so
// SubscribeOnce stays a no-op for it, as Subscribe's extra handler was before.
// key and handler must not be empty.
func (sm *SubscriptionManager) SubscribeOnce(logger_ctx context.Context, topic, key string, handler func(*PubSubMessages.GossipMessage)) (bool, error) {
	if key == "" || handler == nil {
		return false, fmt.Errorf("SubscribeOnce: empty handler key or nil handler for topic %s", topic)
	}
	return sm.subscribe(logger_ctx, topic, key, handler)
}

// subscribe implements Subscribe (key == "") and SubscribeOnce. It reports
// whether a handler was added.
func (sm *SubscriptionManager) subscribe(logger_ctx context.Context, topic, key string, handler func(*PubSubMessages.GossipMessage)) (bool, error) {
	tracer := logger().Tracer("Subscription")
	trace_ctx, span := tracer.Start(logger_ctx, "SubscriptionManager.Subscribe")
	defer span.End()

	startTime := time.Now().UTC()
	span.SetAttributes(
		attribute.String("topic", topic),
		attribute.String("peer_id", sm.gps.Host.ID().String()),
	)

	logger().Info(trace_ctx, "SubscriptionManager: Subscribe request",
		ion.String("topic", topic),
		ion.String("function", "SubscriptionManager.Subscribe"))

	sm.mutex.Lock()
	defer sm.mutex.Unlock()

	// Check if subscription already exists
	if existing, exists := sm.subscriptions[topic]; exists {
		// SubscribeOnce: this handler is already registered. Adding it again
		// would deliver every message to it once more (the 2026-12-10 consensus
		// handler leak), so leave the subscription as it is.
		if key != "" && existing.hasHandlerKey(key) {
			span.SetAttributes(
				attribute.Bool("already_subscribed", true),
				attribute.Bool("handler_already_registered", true),
				attribute.Int("ref_count", existing.refCount),
				attribute.Int("handlers_count", len(existing.handlers)),
			)
			logger().Info(trace_ctx, "SubscriptionManager: Topic already subscribed, handler already registered",
				ion.String("topic", topic),
				ion.Int("ref_count", existing.refCount),
				ion.Int("handlers_count", len(existing.handlers)),
				ion.String("function", "SubscriptionManager.Subscribe"))
			duration := time.Since(startTime).Seconds()
			span.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "reused_handler_registered"))
			return false, nil
		}

		existing.refCount++
		// Add the new handler to the list
		if handler != nil {
			existing.handlers = append(existing.handlers, registeredHandler{key: key, fn: handler})
			sm.publishHandlerCountLocked(topic)
		}

		span.SetAttributes(
			attribute.Bool("already_subscribed", true),
			attribute.Int("ref_count", existing.refCount),
			attribute.Int("handlers_count", len(existing.handlers)),
		)
		logger().Info(trace_ctx, "SubscriptionManager: Topic already subscribed, added handler",
			ion.String("topic", topic),
			ion.Int("ref_count", existing.refCount),
			ion.Int("handlers_count", len(existing.handlers)),
			ion.String("function", "SubscriptionManager.Subscribe"))

		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "reused_added_handler"))
		return handler != nil, nil
	}

	// Check access control
	if !CanSubscribe(sm.gps, topic, sm.gps.Host.ID()) {
		err := fmt.Errorf("access denied: not authorized to subscribe to channel %s", topic)
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "access_denied"))
		logger().Error(trace_ctx, "SubscriptionManager: Access denied",
			err,
			ion.String("topic", topic),
			ion.String("function", "SubscriptionManager.Subscribe"))
		return false, err
	}

	// Create new subscription
	span.SetAttributes(attribute.Bool("creating_new_subscription", true))

	// Initialize LocalGRO if needed
	if LocalGRO == nil {
		if app := GRO.GetApp(GRO.PubsubApp); app != nil {
			lm, err := app.NewLocalManager(GRO.PubsubSubscribeLocal)
			if err == nil {
				LocalGRO = lm
			}
		}
	}

	// Get or join the topic
	pubsubTopic, err := sm.gps.GetOrJoinTopic(topic)
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "topic_join_failed"))
		logger().Error(trace_ctx, "SubscriptionManager: Failed to get or join topic",
			err,
			ion.String("topic", topic),
			ion.String("function", "SubscriptionManager.Subscribe"))
		return false, fmt.Errorf("failed to get or join topic %s: %w", topic, err)
	}

	// Subscribe to the topic
	sub, err := pubsubTopic.Subscribe()
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "subscribe_failed"))
		logger().Error(trace_ctx, "SubscriptionManager: Failed to subscribe to topic",
			err,
			ion.String("topic", topic),
			ion.String("function", "SubscriptionManager.Subscribe"))
		return false, fmt.Errorf("failed to subscribe to topic %s: %w", topic, err)
	}

	// Create context for this subscription
	subCtx, cancel := context.WithCancel(context.Background())

	// Init handlers slice
	handlers := make([]registeredHandler, 0)
	if handler != nil {
		handlers = append(handlers, registeredHandler{key: key, fn: handler})
	}

	// Create managed subscription
	managed := &ManagedSubscription{
		topic:       topic,
		pubsubTopic: pubsubTopic, // Store topic reference for cleanup
		sub:         sub,
		cancel:      cancel,
		handlers:    handlers,
		refCount:    1,
		createdAt:   time.Now().UTC(),
	}

	// Store in map
	sm.subscriptions[topic] = managed
	sm.publishHandlerCountLocked(topic)

	// Start goroutine to handle messages
	run := func(ctx context.Context) error {
		ctxNext, cancelNext := context.WithCancel(ctx)
		defer cancelNext()

		// Monitor both contexts without nested goroutine
		go func() {
			defer cancelNext()
			select {
			case <-subCtx.Done():
				return
			case <-ctx.Done():
				return
			}
		}()

		messageCount := 0
		label := topicLabel(topic)
		receivedCounter := metrics.PubsubMessagesReceivedTotal.WithLabelValues(label)
		invocationCounter := metrics.PubsubHandlerInvocationsTotal.WithLabelValues(label)
		for {
			msg, err := sub.Next(ctxNext)
			if err != nil {
				if ctxNext.Err() != nil || err == context.Canceled || err == context.DeadlineExceeded {
					logger().Info(trace_ctx, "SubscriptionManager: Subscription cancelled",
						ion.String("topic", topic),
						ion.Int("messages_processed", messageCount),
						ion.String("function", "SubscriptionManager.Subscribe"))
					return nil
				}
				logger().Error(trace_ctx, "SubscriptionManager: Error reading message",
					err,
					ion.String("topic", topic),
					ion.Int("messages_processed", messageCount),
					ion.String("function", "SubscriptionManager.Subscribe"))
				// JMDN-V3-012(d): this goroutine is exiting for good (sub.Next will
				// never succeed again on this *pubsub.Subscription), so the map
				// entry must not outlive it. Left in place, a later Subscribe()
				// for the same topic finds the dead entry, bumps refCount and
				// appends a handler that is never invoked -- a silent subscription
				// leak. Only remove the entry if it is still THIS run's managed
				// subscription (guards a benign race with a concurrent
				// Unsubscribe/Subscribe that already replaced it).
				sm.mutex.Lock()
				if cur, ok := sm.subscriptions[topic]; ok && cur == managed {
					delete(sm.subscriptions, topic)
					sm.publishHandlerCountLocked(topic)
				}
				sm.mutex.Unlock()
				return err
			}

			// Parse the actual message data from raw bytes
			var messageData PubSubMessages.Message
			if err := json.Unmarshal(msg.Data, &messageData); err != nil {
				logger().Warn(trace_ctx, "SubscriptionManager: Failed to unmarshal message data, skipping",
					ion.String("error", err.Error()),
					ion.String("topic", topic),
					ion.Int("message_size_bytes", len(msg.Data)),
					ion.String("function", "SubscriptionManager.Subscribe"))
				// Continue to next message
				continue
			}

			// Attach ACK if missing
			if messageData.ACK == nil {
				// Create a default ACK with Type_Publish stage
				ack := PubSubMessages.NewACKBuilder().
					True_ACK_Message(msg.GetFrom(), config.Type_Publish)

				messageData.SetACK(ack)
				logger().Debug(trace_ctx, "SubscriptionManager: Attached default ACK to message",
					ion.String("topic", topic),
					ion.String("sender", msg.GetFrom().String()),
					ion.String("function", "SubscriptionManager.Subscribe"))
			}

			// Convert to GossipMessage format
			gossipMsg := &PubSubMessages.GossipMessage{
				ID:                  msg.ID,
				Topic:               topic,
				Data:                &messageData,
				Sender:              msg.GetFrom(),
				SenderAuthenticated: true,
				Timestamp:           time.Now().UTC().UnixNano(),
				TTL:                 0,
			}

			messageCount++
			receivedCounter.Inc()

			// Call ALL registered handlers
			// We need to lock while reading handlers because they can be appended/removed safely
			// Actually subscription manager calls are mutex protected, but 'run' is concurrent
			// We should probably protect 'managed.handlers' access.
			// Ideally we use a RWMutex for handlers list specifically or just use the manager mutex?
			// Using manager mutex here might be heavy - let's trust that append/slice changes happen
			// in Subscribe/Unsubscribe which are locked, but reading here is not locked.
			// To be safe, let's grab a copy of handlers under lock.
			sm.mutex.RLock()
			currentHandlers := make([]func(*PubSubMessages.GossipMessage), len(managed.handlers))
			for i, rh := range managed.handlers {
				currentHandlers[i] = rh.fn
			}
			sm.mutex.RUnlock()

			for _, h := range currentHandlers {
				if h == nil {
					continue
				}
				invocationCounter.Inc()
				// Isolate each handler: a panic on decoded peer JSON must not
				// kill this goroutine (which has no recover of its own) and
				// take the process down (audit NET-05).
				func(h func(*PubSubMessages.GossipMessage)) {
					defer func() {
						if r := recover(); r != nil {
							logger().Error(context.Background(), "subscription handler panicked (recovered)",
								fmt.Errorf("%v", r),
								ion.String("function", "SubscriptionManager.run"))
						}
					}()
					h(gossipMsg)
				}(h)
			}
		}
	}

	if LocalGRO != nil {
		LocalGRO.Go(GRO.PubsubSubscriptionThread, run)
		span.SetAttributes(attribute.Bool("using_gro", true))
	} else {
		go func() { _ = run(subCtx) }()
		span.SetAttributes(attribute.Bool("using_gro", false))
	}

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(
		attribute.Float64("duration", duration),
		attribute.String("status", "success"),
		attribute.Int("total_subscriptions", len(sm.subscriptions)),
	)

	logger().Info(trace_ctx, "SubscriptionManager: Successfully subscribed to topic",
		ion.String("topic", topic),
		ion.Int("total_subscriptions", len(sm.subscriptions)),
		ion.Float64("duration", duration),
		ion.String("function", "SubscriptionManager.Subscribe"))

	return handler != nil, nil
}

// Unsubscribe unsubscribes from a topic with reference counting
func (sm *SubscriptionManager) Unsubscribe(topic string) error {
	logger_ctx := context.Background()
	tracer := logger().Tracer("Subscription")
	trace_ctx, span := tracer.Start(logger_ctx, "SubscriptionManager.Unsubscribe")
	defer span.End()

	startTime := time.Now().UTC()
	span.SetAttributes(attribute.String("topic", topic))

	logger().Info(trace_ctx, "SubscriptionManager: Unsubscribe request",
		ion.String("topic", topic),
		ion.String("function", "SubscriptionManager.Unsubscribe"))

	sm.mutex.Lock()
	defer sm.mutex.Unlock()

	managed, exists := sm.subscriptions[topic]
	if !exists {
		span.SetAttributes(attribute.String("status", "not_found"))
		logger().Warn(trace_ctx, "SubscriptionManager: Topic not found",
			ion.String("topic", topic),
			ion.String("function", "SubscriptionManager.Unsubscribe"))
		return fmt.Errorf("topic %s not subscribed", topic)
	}

	// Decrement reference count
	managed.refCount--

	// Remove one handler: the last plain (unkeyed) one if any, else the last
	// keyed one. Plain Subscribe/Unsubscribe callers pair LIFO, and a keyed
	// handler (SubscribeOnce, one per caller) must not be popped by a plain
	// caller's Unsubscribe: it may be the topic's only routing handler.
	if n := len(managed.handlers); n > 0 {
		drop := n - 1
		for i := n - 1; i >= 0; i-- {
			if managed.handlers[i].key == "" {
				drop = i
				break
			}
		}
		managed.handlers = append(managed.handlers[:drop], managed.handlers[drop+1:]...)
		sm.publishHandlerCountLocked(topic)
	}

	span.SetAttributes(attribute.Int("ref_count_after", managed.refCount))

	if managed.refCount > 0 {
		// Still have references, keep subscription active
		logger().Info(trace_ctx, "SubscriptionManager: Decremented refCount, keeping subscription active",
			ion.String("topic", topic),
			ion.Int("ref_count", managed.refCount),
			ion.Int("handlers_remaining", len(managed.handlers)),
			ion.String("function", "SubscriptionManager.Unsubscribe"))

		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "ref_count_decremented"))
		return nil
	}

	// No more references, clean up
	if managed.sub != nil {
		managed.sub.Cancel()
	}
	if managed.cancel != nil {
		managed.cancel()
	}
	// Close the topic to free resources
	if managed.pubsubTopic != nil && sm.gps != nil {
		if err := sm.gps.CloseTopic(topic); err != nil {
			logger().Warn(trace_ctx, "SubscriptionManager: Failed to close topic",
				ion.String("topic", topic),
				ion.String("error", err.Error()),
				ion.String("function", "SubscriptionManager.Unsubscribe"))
		}
	} else if managed.pubsubTopic != nil {
		// Fallback: gps unavailable, close handle directly (stale cache risk accepted)
		_ = managed.pubsubTopic.Close()
	}
	delete(sm.subscriptions, topic)
	sm.publishHandlerCountLocked(topic)

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(
		attribute.Float64("duration", duration),
		attribute.String("status", "cleaned_up"),
		attribute.Int("total_subscriptions", len(sm.subscriptions)),
	)

	logger().Info(trace_ctx, "SubscriptionManager: Successfully unsubscribed and cleaned up",
		ion.String("topic", topic),
		ion.Int("total_subscriptions", len(sm.subscriptions)),
		ion.Float64("duration", duration),
		ion.String("function", "SubscriptionManager.Unsubscribe"))

	return nil
}

// publishHandlerCountLocked sets jmdn_pubsub_handlers for topic's label to the
// number of handlers on every subscribed topic with that label. Several topics
// can share a label ("other"), so the value is their sum, not topic's own
// count. Caller holds sm.mutex (read or write).
func (sm *SubscriptionManager) publishHandlerCountLocked(topic string) {
	label := topicLabel(topic)
	n := 0
	for t, m := range sm.subscriptions {
		if topicLabel(t) == label {
			n += len(m.handlers)
		}
	}
	metrics.PubsubHandlersGauge.WithLabelValues(label).Set(float64(n))
}

// TopicStats returns the reference count and handler count of topic's
// subscription, and false if topic is not subscribed.
func (sm *SubscriptionManager) TopicStats(topic string) (refCount, handlers int, ok bool) {
	sm.mutex.RLock()
	defer sm.mutex.RUnlock()
	managed, exists := sm.subscriptions[topic]
	if !exists {
		return 0, 0, false
	}
	return managed.refCount, len(managed.handlers), true
}

// GetStats returns statistics about active subscriptions
func (sm *SubscriptionManager) GetStats() map[string]interface{} {
	sm.mutex.RLock()
	defer sm.mutex.RUnlock()

	topics := make([]string, 0, len(sm.subscriptions))
	totalRefCount := 0

	for topic, managed := range sm.subscriptions {
		topics = append(topics, topic)
		totalRefCount += managed.refCount
	}

	return map[string]interface{}{
		"total_subscriptions": len(sm.subscriptions),
		"total_ref_count":     totalRefCount,
		"topics":              topics,
	}
}
