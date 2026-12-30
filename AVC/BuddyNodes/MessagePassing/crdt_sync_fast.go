package MessagePassing

// Fast, lossless CRDT sync window (AVC paper W3; "consensus under 5 s" design
// doc-W3). Two local switches, both off by default:
//
//   - consensus.crdt_sync_vote_reshare: every 200 ms a member re-publishes the
//     vote CRDT keys that changed since it last published, and merges the
//     re-shares of the other members, so a vote that reached one member late
//     still reaches all of them.
//   - consensus.crdt_sync_early_exit: the window closes before the cap once
//     (A) every member's first share arrived, (B) every authorized voter has
//     a counted vote or crdt_sync_voter_wait has passed, and (C) every
//     member's latest vote summary equals this member's own; then
//     crdt_sync_grace. Never on (A) alone.
//
// With both off the window runs exactly as before (TriggerCRDTSyncForBuddyNode
// keeps its original loop). A member that sends no summary (an older node)
// never satisfies (C), so its peers' windows run to the cap: a mixed fleet
// behaves as today.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"gossipnode/AVC/BuddyNodes/CRDTSync"
	"gossipnode/AVC/BuddyNodes/MessagePassing/Structs"
	Publisher "gossipnode/Pubsub/Publish"
	"gossipnode/config"
	AVCStruct "gossipnode/config/PubSubMessages"
	"gossipnode/config/settings"
	"gossipnode/metrics"

	"github.com/JupiterMetaLabs/ion"
)

// syncTick is how often the fast window re-checks and re-shares.
const syncTick = 200 * time.Millisecond

// Message keys of the fast window's extra messages (the first share keeps
// "all-crdts").
const (
	syncKeyDelta   = "vote-delta"   // changed vote CRDT keys (re-share)
	syncKeySummary = "vote-summary" // summary only, nothing changed
	syncKeyFinal   = "vote-final"   // full state at the cap (final exchange)
)

// syncSettings is one window's copy of the consensus.crdt_sync_* settings.
type syncSettings struct {
	reshare       bool
	earlyExit     bool
	maxWait       time.Duration
	finalExchange time.Duration
	voterWait     time.Duration
	grace         time.Duration
	enough        bool          // consensus.vote_wait_enough
	enoughGrace   time.Duration // consensus.vote_wait_enough_grace
	missingPct    int           // consensus.vote_wait_missing_percent
	quorumExit    bool          // consensus.crdt_sync_early_exit_quorum (only with earlyExit)
}

// fast reports whether the fast window replaces the original loop.
func (c syncSettings) fast() bool { return c.reshare || c.earlyExit }

// loadSyncSettings reads the settings once per window, with today's values
// where a setting is unset or out of range.
func loadSyncSettings() syncSettings {
	c := syncSettings{
		maxWait:       20 * time.Second,
		finalExchange: time.Second,
		voterWait:     20 * time.Second,
		grace:         300 * time.Millisecond,
		enoughGrace:   500 * time.Millisecond,
		missingPct:    10,
	}
	if !settings.IsLoaded() {
		return c
	}
	s := settings.Get().Consensus
	c.reshare, c.earlyExit = s.CRDTSyncVoteReshare, s.CRDTSyncEarlyExit
	c.quorumExit = s.CRDTSyncEarlyExit && s.CRDTSyncEarlyExitQuorum
	if s.CRDTSyncMaxWait > 0 {
		c.maxWait = s.CRDTSyncMaxWait
	}
	if s.CRDTSyncFinalExchange >= 0 {
		c.finalExchange = s.CRDTSyncFinalExchange
	}
	if s.CRDTSyncVoterWait > 0 {
		c.voterWait = s.CRDTSyncVoterWait
	}
	if s.CRDTSyncGrace >= 0 {
		c.grace = s.CRDTSyncGrace
	}
	c.enough = s.VoteWaitEnough
	c.missingPct = s.VoteWaitMissingPercent
	if s.VoteWaitEnoughGrace >= 0 {
		c.enoughGrace = s.VoteWaitEnoughGrace
	}
	return c
}

// earlyExitRule decides when a member may close its sync window early. Pure:
// fed by the window, no I/O, so it is tested on its own.
type earlyExitRule struct {
	members   []string // the other committee members of this window
	start     time.Time
	voterWait time.Duration
	target    syncTarget
	// enough (consensus.vote_wait_enough): (B) also holds once
	// config.EnoughVoters of the expected voters are counted and the window
	// is at least enoughGrace old. (A) and (C) still apply, so members close
	// only on the same vote set.
	enough      bool
	enoughGrace time.Duration
	missingPct  int
	// quorumExit (consensus.crdt_sync_early_exit_quorum): the window may also
	// close once (B) holds, at least ceil(2k/3) of the k members (this one
	// included) report a summary equal to this member's own, and this
	// member's own decision is stable (local.Stable). self is this member's
	// peer ID, never counted twice.
	quorumExit bool
	self       string
	// round returns the round context this window is pinned to and whether
	// it is still current (pinnedRound). The 2/3 threshold is taken from its
	// drawn committee (never from the possibly shorter or stale local list),
	// only its members count, and a summary must carry its consensus hash.
	// nil, unknown, or changed since the window opened -> no quorum exit.
	round func() (roundCtx, bool)
}

// syncTarget is the block the window is for (from the result request).
type syncTarget struct {
	BlockHash string
	Height    uint64
}

func (t syncTarget) known() bool { return t.BlockHash != "" && t.Height > 0 }

// matches reports whether a summary is for this target block.
func (t syncTarget) matches(s *CRDTSync.VoteSummary) bool {
	return s != nil && s.Height == t.Height && strings.EqualFold(s.BlockHash, t.BlockHash)
}

// exitCheck is the rule's inputs at one instant and its verdict.
type exitCheck struct {
	allReported     bool // (A)
	votersDone      bool // (B)
	voterWaitPassed bool // (B) by the voter wait, not by every vote
	enoughIn        bool // (B) by vote_wait_enough, not by every vote
	summariesMatch  bool // (C)
	// Quorum rule (quorumExit only).
	quorumMatch    int  // members, this one included, whose summary equals its own
	quorumNeed     int  // ceil(2k/3), k = members including this one
	decisionStable bool // this member's decision cannot change (local.Stable)
	byQuorum       bool // (B) && quorumMatch >= quorumNeed && decisionStable
}

// holds is today's rule, or the quorum rule when it is on.
func (c exitCheck) holds() bool {
	return (c.allReported && c.votersDone && c.summariesMatch) || c.byQuorum
}

// exitBy names which rule closed (or would close) the window, for the log.
func (c exitCheck) exitBy() string {
	switch {
	case c.allReported && c.votersDone && c.summariesMatch:
		return "all"
	case c.byQuorum:
		return "quorum"
	default:
		return "none"
	}
}

// check evaluates (A), (B) and (C). reported is the set of members whose first
// share arrived; summaries the latest summary of each member; local this
// member's own (nil while unknown).
func (r earlyExitRule) check(now time.Time, reported map[string]bool, summaries map[string]*CRDTSync.VoteSummary, local *CRDTSync.VoteSummary) exitCheck {
	var c exitCheck
	c.allReported = len(r.members) > 0
	for _, m := range r.members {
		if !reported[m] {
			c.allReported = false
			break
		}
	}
	if local == nil || !r.target.known() || !r.target.matches(local) {
		return c // (B) and (C) need this member's own summary for the target
	}
	c.voterWaitPassed = now.Sub(r.start) >= r.voterWait
	c.enoughIn = r.enough && local.Expected > 0 &&
		local.Votes >= config.EnoughVoters(local.Expected, r.missingPct) && now.Sub(r.start) >= r.enoughGrace
	c.votersDone = (local.Expected > 0 && local.Votes >= local.Expected) || c.voterWaitPassed || c.enoughIn
	c.summariesMatch = len(r.members) > 0
	for _, m := range r.members {
		s := summaries[m]
		if !r.target.matches(s) || s.Hash != local.Hash || s.Votes != local.Votes {
			c.summariesMatch = false
			break
		}
	}
	if r.quorumExit {
		// Count only (a) reported, authenticated members (the handler
		// accepts signed messages from known buddies only), (b) seated in
		// this window's pinned round (SelectCommittee), (c) once each, (d)
		// whose summary is for this block and this round (same consensus
		// hash) with the same counted vote set.
		var rc roundCtx
		roundOK := false
		if r.round != nil {
			rc, roundOK = r.round()
		}
		committee := rc.Members
		roundBound := roundOK && local.ConsensusHash != "" && local.ConsensusHash == rc.ConsensusHash
		match := 1 // this member
		seen := make(map[string]bool, len(r.members))
		for _, m := range r.members {
			if m == r.self || seen[m] || !committee[m] {
				continue // self, duplicates and non-members never count
			}
			seen[m] = true
			s := summaries[m]
			if reported[m] && r.target.matches(s) &&
				s.ConsensusHash == rc.ConsensusHash && s.Hash == local.Hash && s.Votes == local.Votes {
				match++
			}
		}
		K := rc.size()
		c.quorumMatch, c.quorumNeed = match, (2*K+2)/3
		c.decisionStable = local.Stable
		c.byQuorum = roundBound && K > 0 && committee[r.self] &&
			c.votersDone && c.quorumMatch >= c.quorumNeed && c.decisionStable
	}
	return c
}

// deltaTracker remembers what this member last published, per key, so a
// re-share carries only the keys that changed since.
type deltaTracker struct {
	last map[string][32]byte
}

func newDeltaTracker(published map[string]json.RawMessage) *deltaTracker {
	t := &deltaTracker{last: make(map[string][32]byte, len(published))}
	for k, v := range published {
		t.last[k] = sha256.Sum256(v)
	}
	return t
}

// delta returns the keys of all whose value differs from what was last
// recorded, and records them.
func (t *deltaTracker) delta(all map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage)
	for k, v := range all {
		h := sha256.Sum256(v)
		if prev, ok := t.last[k]; !ok || prev != h {
			out[k] = v
			t.last[k] = h
		}
	}
	return out
}

// syncPeerState is what the subscription callback records about the other
// members, shared with the window loop.
type syncPeerState struct {
	mu        *sync.Mutex
	reported  map[string]bool
	summaries map[string]*CRDTSync.VoteSummary
}

func (p syncPeerState) snapshot() (map[string]bool, map[string]*CRDTSync.VoteSummary) {
	p.mu.Lock()
	defer p.mu.Unlock()
	rep := make(map[string]bool, len(p.reported))
	for k, v := range p.reported {
		rep[k] = v
	}
	sums := make(map[string]*CRDTSync.VoteSummary, len(p.summaries))
	for k, v := range p.summaries {
		sums[k] = v
	}
	return rep, sums
}

// localVoteSummary is this member's summary of the target block's counted
// votes, or nil while it cannot be computed yet (no local block, no voter set).
// Its ConsensusHash is the window's PINNED round (round), never a fresh cache
// read; "" when there is no pin yet or the round changed, so the summary then
// cannot count toward (or open) a quorum exit.
func localVoteSummary(listenerNode *AVCStruct.BuddyNode, target syncTarget, round func() (roundCtx, bool)) *CRDTSync.VoteSummary {
	if !target.known() {
		return nil
	}
	s, err := Structs.VerifiedVoteSummary(listenerNode, target.BlockHash, target.Height)
	if err != nil {
		return nil
	}
	return &CRDTSync.VoteSummary{Height: target.Height, BlockHash: target.BlockHash, Votes: s.Votes, Expected: s.Expected, Hash: s.Hash, Stable: s.Stable, Margin: s.Margin, ConsensusHash: pinnedConsensusHash(round)}
}

// publishSyncMessage publishes one sync message on the window's topic.
func publishSyncMessage(ctx context.Context, pubSubNode *AVCStruct.BuddyNode, topicName string, listenerNode *AVCStruct.BuddyNode, key string, data map[string]json.RawMessage, summary *CRDTSync.VoteSummary) error {
	msg := CRDTSync.Message{
		Type:      config.Type_CRDT_SYNC,
		NodeID:    listenerNode.PeerID.String(),
		Key:       key,
		SyncData:  data,
		Timestamp: time.Now().UTC(),
		Summary:   summary,
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return Publisher.Publish(ctx, pubSubNode.PubSub, topicName,
		AVCStruct.NewMessageBuilder(nil).
			SetSender(listenerNode.PeerID).
			SetMessage(string(b)).
			SetTimestamp(time.Now().UTC().Unix()).
			SetACK(AVCStruct.NewACKBuilder().True_ACK_Message(listenerNode.PeerID, config.Type_CRDT_SYNC)),
		nil)
}

// fastWindow is one fast sync window's state.
type fastWindow struct {
	ctx          context.Context
	cfg          syncSettings
	listenerNode *AVCStruct.BuddyNode
	pubSubNode   *AVCStruct.BuddyNode
	topicName    string
	target       syncTarget
	rule         earlyExitRule
	peers        syncPeerState
	syncMessages chan CRDTSync.Message
	tracker      *deltaTracker
	local        *CRDTSync.VoteSummary

	// merge applies one received message (mergeCRDTData plus the counters of
	// the caller); returns whether it merged.
	merge func(CRDTSync.Message) bool
	// onAllReported is called when (A) first holds.
	onAllReported func()

	deltasSent int

	// refreshHook replaces refresh in tests (nil in production).
	refreshHook func()
}

// windowResult is how a fast window ended, for its log line.
type windowResult struct {
	early   bool
	elapsed time.Duration
	last    exitCheck
}

// run is the fast window's loop. It returns when the early-exit rule held and
// the grace passed, or at the cap (after the final exchange when re-share is
// on).
func (w *fastWindow) run() windowResult {
	start := w.rule.start
	tick := time.NewTicker(syncTick)
	defer tick.Stop()
	capTimer := time.NewTimer(w.cfg.maxWait)
	defer capTimer.Stop()
	var grace <-chan time.Time
	var last exitCheck
	allReportedSeen := false

	refresh := func() {
		data := buildLocalSyncData(w.listenerNode)
		changed := w.tracker.delta(data)
		prev := w.local
		if len(changed) > 0 || w.local == nil {
			w.local = localVoteSummary(w.listenerNode, w.target, w.rule.round)
		}
		summaryChanged := w.local != nil && (prev == nil || prev.Hash != w.local.Hash || prev.Votes != w.local.Votes)
		switch {
		case w.cfg.reshare && len(changed) > 0:
			if err := publishSyncMessage(w.ctx, w.pubSubNode, w.topicName, w.listenerNode, syncKeyDelta, changed, w.local); err == nil {
				w.deltasSent++
				metrics.CRDTSyncResharesTotal.WithLabelValues(metrics.CRDTReshareSent).Inc()
			}
		case w.cfg.earlyExit && summaryChanged:
			if err := publishSyncMessage(w.ctx, w.pubSubNode, w.topicName, w.listenerNode, syncKeySummary, nil, w.local); err == nil {
				w.deltasSent++
				metrics.CRDTSyncResharesTotal.WithLabelValues(metrics.CRDTReshareSent).Inc()
			}
		}
	}

	doRefresh := refresh
	if w.refreshHook != nil {
		doRefresh = w.refreshHook // tests: no node behind the window
	}

	evaluate := func() {
		reported, summaries := w.peers.snapshot()
		last = w.rule.check(time.Now(), reported, summaries, w.local)
		if last.allReported && !allReportedSeen {
			allReportedSeen = true
			if w.onAllReported != nil {
				w.onAllReported()
			}
		}
		if w.cfg.earlyExit && grace == nil && last.holds() {
			grace = time.After(w.cfg.grace)
		}
	}

	for {
		select {
		case m := <-w.syncMessages:
			w.merge(m)
			evaluate()
		case <-tick.C:
			doRefresh()
			evaluate()
		case <-grace:
			// Quorum rule on: re-check before closing; a conflicting
			// summary, a changed vote set or an unstable decision during the
			// grace keeps the window open. Off: close exactly as before.
			if w.cfg.quorumExit {
				doRefresh()
				if w.refreshHook == nil {
					// Recompute unconditionally (refresh only does it when
					// the vote data changed): the round or the voter set may
					// have changed without a vote-data change.
					w.local = localVoteSummary(w.listenerNode, w.target, w.rule.round)
				}
				reported, summaries := w.peers.snapshot()
				last = w.rule.check(time.Now(), reported, summaries, w.local)
				if !last.holds() {
					grace = nil
					continue
				}
			}
			return windowResult{early: true, elapsed: time.Since(start), last: last}
		case <-capTimer.C:
			if w.cfg.reshare {
				w.finalExchange()
			}
			evaluate()
			return windowResult{early: false, elapsed: time.Since(start), last: last}
		}
	}
}

// finalExchange publishes this member's full vote state once more and keeps
// merging for cfg.finalExchange, so a re-share lost earlier is made good
// before the window closes at the cap.
func (w *fastWindow) finalExchange() {
	data := buildLocalSyncData(w.listenerNode)
	w.tracker.delta(data) // everything below is now published
	w.local = localVoteSummary(w.listenerNode, w.target, w.rule.round)
	if len(data) > 0 {
		if err := publishSyncMessage(w.ctx, w.pubSubNode, w.topicName, w.listenerNode, syncKeyFinal, data, w.local); err == nil {
			w.deltasSent++
			metrics.CRDTSyncResharesTotal.WithLabelValues(metrics.CRDTReshareSent).Inc()
		}
	}
	end := time.NewTimer(w.cfg.finalExchange)
	defer end.Stop()
	for {
		select {
		case m := <-w.syncMessages:
			w.merge(m)
		case <-end.C:
			return
		}
	}
}

// exitByLabel is "all" / "quorum" for an early close, "cap" otherwise.
func exitByLabel(res windowResult) string {
	if !res.early {
		return "cap"
	}
	return res.last.exitBy()
}

// logFastWindow writes the per-window line of a fast window.
func logFastWindow(listenerNode *AVCStruct.BuddyNode, target syncTarget, res windowResult, membersSynced, membersExpected int, local *CRDTSync.VoteSummary, deltasSent, deltasReceived, deltasDropped int) {
	votesIn, votesExpected, hash := -1, -1, ""
	if local != nil {
		votesIn, votesExpected, hash = local.Votes, local.Expected, local.Hash
	}
	logger().Info(context.Background(), "CRDT sync window closed",
		ion.String("self", listenerNode.PeerID.String()),
		ion.String("target_block_hash", target.BlockHash),
		ion.Uint64("height", target.Height),
		ion.Bool("stopped_early", res.early),
		ion.Float64("elapsed_seconds", res.elapsed.Seconds()),
		ion.String("members_synced", fmt.Sprintf("%d/%d", membersSynced, membersExpected)),
		ion.String("votes_in", fmt.Sprintf("%d/%d", votesIn, votesExpected)),
		ion.Bool("voter_wait_expired", res.last.voterWaitPassed),
		ion.Bool("enough_votes", res.last.enoughIn),
		ion.Bool("summaries_match", res.last.summariesMatch),
		ion.String("exit_by", exitByLabel(res)),
		ion.String("quorum_match", fmt.Sprintf("%d/%d", res.last.quorumMatch, res.last.quorumNeed)),
		ion.Bool("decision_stable", res.last.decisionStable),
		ion.Int("stable_margin", localMargin(local)),
		ion.Int("deltas_sent", deltasSent),
		ion.Int("deltas_received", deltasReceived),
		ion.Int("deltas_dropped", deltasDropped),
		ion.String("summary_hash", hash))
	end := metrics.CRDTWindowEndCap
	if res.early {
		end = metrics.CRDTWindowEndEarly
	}
	metrics.CRDTSyncWindowSeconds.WithLabelValues(end).Observe(res.elapsed.Seconds())
	logger().Debug(context.Background(), "CRDT sync window detail", ion.Bool("all_reported", res.last.allReported), ion.Bool("voters_done", res.last.votersDone))
}

// localMargin is the E behind this member's stability verdict, or -1 when
// there is no local summary.
func localMargin(local *CRDTSync.VoteSummary) int {
	if local == nil {
		return -1
	}
	return local.Margin
}
