# Hot-path INFO sweep

Record of the sweep that took `tools/hotpathlog` to zero findings, so the CI step
"Hot-path logging" could start blocking.

- Date: 2026-12-10
- Base: `origin/main` @ `d86f85f` (v3.0.0-beta.7, after #333)
- Why: on 2026-12-10 a consensus handler leak (fixed in #333) multiplied
  per-message INFO lines until one message was logged ~117 times a second and
  journald dropped millions of lines a day. #333 moved three lines to Debug;
  this sweep covers the rest of the per-message paths.
- Policy: docs/telemetry `§8 Levels`. Per-message detail is Debug; lifecycle
  and infrequent state transitions are Info.

## Scope

The analyzer checks Info calls lexically:

1. inside function literals anywhere in the arguments of `Subscribe`,
   `SubscribeOnce`, `SubscribeKeyed` or `SetStreamHandler` (6 findings); and
2. inside functions marked `//jmdn:hotpath`. These 19 functions were marked,
   because a handler calls them once per message or per stream:
   - `Service/subscriptionService.go`: `handleReceivedMessage`,
     `handleVoteSubmission`, `handleVerifySubscriptionRequest`,
     `handleL1Commit`, `handleL1CommitRange`, `handleBFTRequest`,
     `handleSubscriptionRequest`
   - `Service/PubSubConnector/subscriptionService.go`: `handleReceivedMessage`,
     `handleSubscriptionRequest`, `handleBFTRequest`, `handleBFTPrepareVote`,
     `handleBFTCommitVote`, `handleL1Commit`, `handleL1CommitRange`
   - `ListenerHandler.go`: `HandleSubmitMessageStream`, `handleSubmitVote`,
     `handleBFTRequest`, `handleAskForSubscription`
   - `MessageListener.go`: `HandleSubmitMessageStream`

The analyzer does not follow calls. A function a handler calls per message
must carry `//jmdn:hotpath` to be checked. Add it when you write one.

Not in scope: zerolog `log.Info()` chains (`blockgossip`, `messaging`), which the
telemetry gate already blocks in new code, and paths outside message handling.

## Result

87 findings: 56 to Debug and 31 kept at Info with a
`//hotpath:ok <reason>` naming a bounded rate. Message text is unchanged, so
journal searches keep working at debug level.

Kept at Info on purpose: the once-per-round lines a validator emits (BFT
request, START/END_PUBSUB, VERIFY_SUBSCRIPTION and its reply, consensus
result) and L1 finality applied. They are the round's lifecycle, and with the
handler count at 1 (#333) they appear once per round. "Sending verification
response" in particular is the per-round count the beta.7 Gate A check
compares with `handlers_count`. (An 88th line, "Successfully unsubscribed from
consensus channel", was removed with the END_PUBSUB unsubscribe: a validator
now keeps its consensus subscription.)

Kept at Debug, not Warn: "Received message with unknown stage" (both services)
and "Unknown vote phase". They are unexpected input, but any peer that publishes
to the consensus topic controls them, once per message. jmdn's compiled default
level is warn (`config/settings/defaults.go`, `jmdn_default.yaml`), so Warn would
make a peer-triggerable per-message line visible on default-configured nodes
(review PP-86188b). A rate-limited Warn or a counter metric can follow if needed.

## Decisions

| File | Function | Message | Level |
|---|---|---|---|
| `MessagePassing/Service/subscriptionService.go` | `handleReceivedMessage` | Detected vote message | Debug |
| `MessagePassing/Service/subscriptionService.go` | `handleReceivedMessage` | Processing BFT_REQUEST | Info, `//hotpath:ok once per round` |
| `MessagePassing/Service/subscriptionService.go` | `handleReceivedMessage` | Processing START_PUBSUB | Info, `//hotpath:ok once per round` |
| `MessagePassing/Service/subscriptionService.go` | `handleReceivedMessage` | Processing END_PUBSUB | Info, `//hotpath:ok once per round` |
| `MessagePassing/Service/subscriptionService.go` | `handleReceivedMessage` | Processing SUBMIT_VOTE | Debug |
| `MessagePassing/Service/subscriptionService.go` | `handleReceivedMessage` | Received own vote | Debug |
| `MessagePassing/Service/subscriptionService.go` | `handleReceivedMessage` | Received vote message via pubsub | Debug |
| `MessagePassing/Service/subscriptionService.go` | `handleReceivedMessage` | Processing BFT vote via PUBLISH | Debug |
| `MessagePassing/Service/subscriptionService.go` | `handleReceivedMessage` | Processing publish message | Debug |
| `MessagePassing/Service/subscriptionService.go` | `handleReceivedMessage` | Processing subscription request | Debug |
| `MessagePassing/Service/subscriptionService.go` | `handleReceivedMessage` | Processing TO_BE_PROCESSED | Debug |
| `MessagePassing/Service/subscriptionService.go` | `handleReceivedMessage` | Processing verify subscription request | Info, `//hotpath:ok once per round (one VERIFY_SUBSCRIPTION per round)` |
| `MessagePassing/Service/subscriptionService.go` | `handleReceivedMessage` | Received message with unknown stage | Debug |
| `MessagePassing/Service/subscriptionService.go` | `handleVoteSubmission` | BFT adapter not set, ignoring vote | Debug |
| `MessagePassing/Service/subscriptionService.go` | `handleVoteSubmission` | Unknown vote phase | Debug |
| `MessagePassing/Service/subscriptionService.go` | `handleSubscriptionRequest` | Handling subscription request from pubsub | Debug |
| `MessagePassing/Service/subscriptionService.go` | `handleSubscriptionRequest` | Subscription request received from | Debug |
| `MessagePassing/Service/subscriptionService.go` | `handleBFTRequest` | BFT adapter factory not configured | Info, `//hotpath:ok once per round (one BFT request per round)` |
| `MessagePassing/Service/subscriptionService.go` | `handleBFTRequest` | Not in buddy list | Info, `//hotpath:ok once per round` |
| `MessagePassing/Service/subscriptionService.go` | `handleBFTRequest` | I'm a buddy | Info, `//hotpath:ok once per round` |
| `MessagePassing/Service/subscriptionService.go` | `handleBFTRequest` | Consensus completed successfully | Info, `//hotpath:ok once per round` |
| `MessagePassing/Service/subscriptionService.go` | `handleVerifySubscriptionRequest` | Handling verify subscription request | Info, `//hotpath:ok once per round (one VERIFY_SUBSCRIPTION per round)` |
| `MessagePassing/Service/subscriptionService.go` | `handleVerifySubscriptionRequest` | Sending verification response | Info, `//hotpath:ok once per round (one reply per VERIFY_SUBSCRIPTION)` |
| `MessagePassing/Service/subscriptionService.go` | `handleL1Commit` | Skipping L1 commit | Debug |
| `MessagePassing/Service/subscriptionService.go` | `handleL1Commit` | Block not found for L1 commit | Debug |
| `MessagePassing/Service/subscriptionService.go` | `handleL1Commit` | L1 finality applied | Info, `//hotpath:ok once per L1 commit` |
| `MessagePassing/Service/subscriptionService.go` | `handleL1CommitRange` | Skipping L1 commit range | Debug |
| `MessagePassing/Service/subscriptionService.go` | `handleL1CommitRange` | L1 range finality applied | Info, `//hotpath:ok once per L1 commit range` |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `HandleAskForSubscription` | Received pubsub message on consensus channel | Debug |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleReceivedMessage` | Processing received pubsub message | Debug |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleReceivedMessage` | Processing publish message | Debug |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleReceivedMessage` | Processing subscription request | Debug |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleReceivedMessage` | Processing BFT request from pubsub | Info, `//hotpath:ok once per round` |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleReceivedMessage` | Processing BFT prepare vote | Debug |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleReceivedMessage` | Processing BFT commit vote | Debug |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleReceivedMessage` | Received message with unknown stage | Debug |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleSubscriptionRequest` | Handling subscription request from pubsub | Debug |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleSubscriptionRequest` | Successfully processed subscription request | Debug |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleBFTRequest` | Handling BFT request | Debug |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleBFTRequest` | BFT Request | Debug |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleBFTRequest` | Starting consensus | Info, `//hotpath:ok once per round` |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleBFTRequest` | Consensus completed | Info, `//hotpath:ok once per round` |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleL1Commit` | Skipping L1 commit | Debug |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleL1Commit` | Block not found for L1 commit | Debug |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleL1Commit` | L1 finality applied | Info, `//hotpath:ok once per L1 commit` |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleL1CommitRange` | Skipping L1 commit range | Debug |
| `MessagePassing/Service/PubSubConnector/subscriptionService.go` | `handleL1CommitRange` | L1 range finality applied | Info, `//hotpath:ok once per L1 commit range` |
| `MessagePassing/ListenerHandler.go` | `HandleSubmitMessageStream` | HandleSubmitMessageStream CALLED | Debug |
| `MessagePassing/ListenerHandler.go` | `HandleSubmitMessageStream` | Raw message received | Debug |
| `MessagePassing/ListenerHandler.go` | `HandleSubmitMessageStream` | Received submit message from peer | Debug |
| `MessagePassing/ListenerHandler.go` | `HandleSubmitMessageStream` | ACK Stage | Debug |
| `MessagePassing/ListenerHandler.go` | `HandleSubmitMessageStream` | Handling Type_BFTRequest | Info, `//hotpath:ok once per round` |
| `MessagePassing/ListenerHandler.go` | `HandleSubmitMessageStream` | Handling Type_SubmitVote | Debug |
| `MessagePassing/ListenerHandler.go` | `HandleSubmitMessageStream` | Handling Type_AskForSubscription | Info, `//hotpath:ok once per round` |
| `MessagePassing/ListenerHandler.go` | `HandleSubmitMessageStream` | Handling Type_SubscriptionResponse | Debug |
| `MessagePassing/ListenerHandler.go` | `HandleSubmitMessageStream` | Handling Type_VoteResult | Debug |
| `MessagePassing/ListenerHandler.go` | `handleBFTRequest` | Received BFT request from Sequencer | Info, `//hotpath:ok once per round` |
| `MessagePassing/ListenerHandler.go` | `handleBFTRequest` | I am in the buddy list | Info, `//hotpath:ok once per round` |
| `MessagePassing/ListenerHandler.go` | `handleBFTRequest` | BFT context stored | Debug |
| `MessagePassing/ListenerHandler.go` | `handleSubmitVote` | Received submit vote from peer | Debug |
| `MessagePassing/ListenerHandler.go` | `handleSubmitVote` | Initializing PubSub_BuddyNode | Info, `//hotpath:ok once per process (first vote only)` |
| `MessagePassing/ListenerHandler.go` | `handleSubmitVote` | PubSub_BuddyNode initialized successfully | Info, `//hotpath:ok once per process (first vote only)` |
| `MessagePassing/ListenerHandler.go` | `handleSubmitVote` | Successfully processed vote | Debug |
| `MessagePassing/ListenerHandler.go` | `handleAskForSubscription` | Received subscription request from peer | Info, `//hotpath:ok once per round` |
| `MessagePassing/ListenerHandler.go` | `handleAskForSubscription` | ForListner is initialized | Debug |
| `MessagePassing/ListenerHandler.go` | `handleAskForSubscription` | Subscribing to GossipSub topic | Debug |
| `MessagePassing/ListenerHandler.go` | `handleAskForSubscription` | Reusing existing GossipPubSub | Debug |
| `MessagePassing/ListenerHandler.go` | `handleAskForSubscription` | Creating NEW GossipPubSub | Info, `//hotpath:ok once per process (first request only)` |
| `MessagePassing/ListenerHandler.go` | `handleAskForSubscription` | Successfully subscribed to consensus channel | Info, `//hotpath:ok once per round` |
| `MessagePassing/MessageListener.go` | `HandleSubmitMessageStream` | HandleSubmitMessageStream called | Debug |
| `MessagePassing/MessageListener.go` | `HandleSubmitMessageStream` | Raw message received | Debug |
| `MessagePassing/MessageListener.go` | `HandleSubmitMessageStream` | Received submit message from peer | Debug |
| `MessagePassing/MessageListener.go` | `HandleSubmitMessageStream` | ACK Stage | Debug |
| `MessagePassing/MessageListener.go` | `HandleSubmitMessageStream` | Handling Type_SubmitVote | Debug |
| `MessagePassing/MessageListener.go` | `HandleSubmitMessageStream` | Handling Type_AskForSubscription | Info, `//hotpath:ok once per round` |
| `MessagePassing/MessageListener.go` | `HandleSubmitMessageStream` | Received subscription response from peer | Debug |
| `MessagePassing/MessageListener.go` | `HandleSubmitMessageStream` | Successfully routed subscription response | Debug |
| `MessagePassing/MessageListener.go` | `HandleSubmitMessageStream` | TriggerForBFTFromSequencer | Info, `//hotpath:ok once per round` |
| `MessagePassing/MessageListener.go` | `HandleSubmitMessageStream` | handleBFTRequest (BFT ENGINE) | Info, `//hotpath:ok once per round` |
| `MessagePassing/MessageListener.go` | `HandleSubmitMessageStream` | Handling Type_VoteResult | Debug |
| `MessagePassing/MessageListener.go` | `HandleSubmitMessageStream` | Handling Type_BFTResult | Debug |
| `MessagePassing/MessageListener.go` | `HandleSubmitMessageStream` | Received BFT result from buddy | Debug |
| `MessagePassing/Streaming.go` | `NewListenerNode` | New submit message connection received | Debug |
| `MessagePassing/Streaming.go` | `NewBuddyNode` | New buddy nodes connection received | Debug |
| `node/node.go` | `NewNode` | Initializing ForListner for regular node | Info, `//hotpath:ok once per process (first stream only)` |
| `node/node.go` | `NewNode` | ForListner initialized successfully | Info, `//hotpath:ok once per process (first stream only)` |
| `node/node.go` | `NewNode` | ForListner already initialized | Debug |
