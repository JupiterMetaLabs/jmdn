// Package roundtiming times the steps of a consensus round on the sequencer
// (AVC paper evaluation, work item W1). It observes the jmdn_consensus_*
// metrics as the round goes and, at the end, returns a Summary the sequencer
// logs as one "round timing" line keyed by height, period and block hash.
//
// A Round is created by Begin and found again by block hash (Lookup), so code
// outside the Sequencer package (the vote ingest) can record against it. Every
// method is safe on a nil *Round and does nothing, so call sites need no
// checks. Nothing here changes how consensus behaves.
package roundtiming

import (
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gossipnode/metrics"
)

// maxActive bounds the registry. The sequencer runs one round at a time, so
// only a round that never reached Finish (a bug) could pile up; past this the
// oldest is dropped.
const maxActive = 16

// maxDetail caps the per-voter and per-member entries kept for the log line.
const maxDetail = 256

var now = time.Now

var (
	activeMu sync.Mutex
	active   = map[string]*Round{}
)

// Round is one consensus round's timing.
type Round struct {
	Height    uint64
	Period    uint64
	BlockHash string

	mu        sync.Mutex
	start     time.Time
	trigger   time.Time
	steps     map[string]time.Duration
	votes     map[string]time.Duration // voter -> first stored vote, since trigger
	waitVotes int                      // distinct votes held when the fixed wait ended (-1: not reached)
	results   []result
	finished  bool
}

type result struct {
	peer    string
	outcome string
	d       time.Duration // since the result request
}

// Begin starts timing a round and registers it under its block hash,
// replacing any round registered under the same hash.
func Begin(height, period uint64, blockHash string) *Round {
	r := &Round{
		Height:    height,
		Period:    period,
		BlockHash: normHash(blockHash),
		start:     now(),
		steps:     map[string]time.Duration{},
		votes:     map[string]time.Duration{},
		waitVotes: -1,
	}
	activeMu.Lock()
	defer activeMu.Unlock()
	if len(active) >= maxActive {
		var oldest *Round
		for _, a := range active {
			if oldest == nil || a.start.Before(oldest.start) {
				oldest = a
			}
		}
		delete(active, oldest.BlockHash)
	}
	active[r.BlockHash] = r
	return r
}

// Lookup returns the unfinished round registered under blockHash, or nil.
func Lookup(blockHash string) *Round {
	activeMu.Lock()
	defer activeMu.Unlock()
	return active[normHash(blockHash)]
}

// NoteVote records that sender's vote for blockHash was stored, if a round for
// that block is being timed on this node and its trigger has been sent. Only
// the first vote of each sender counts. On a committee member with an open
// CRDT sync window for the block (OpenMemberWindow), it also observes the
// vote's delay after the window opened.
func NoteVote(blockHash, sender string) {
	Lookup(blockHash).noteVote(sender)
	noteMemberVote(blockHash)
}

var (
	memberMu      sync.Mutex
	memberWindows = map[string]time.Time{}
)

// OpenMemberWindow records that this committee member opened its CRDT sync
// window for blockHash, and returns the function that closes it. While open,
// every vote stored for the block (NoteVote) is observed in
// jmdn_crdt_sync_late_vote_seconds.
func OpenMemberWindow(blockHash string) (closeWindow func()) {
	h := normHash(blockHash)
	if h == "" {
		return func() {}
	}
	opened := now()
	memberMu.Lock()
	if len(memberWindows) >= maxActive {
		memberWindows = map[string]time.Time{} // only an unclosed window (a bug) could fill it
	}
	memberWindows[h] = opened
	memberMu.Unlock()
	return func() {
		memberMu.Lock()
		if memberWindows[h] == opened {
			delete(memberWindows, h)
		}
		memberMu.Unlock()
	}
}

func noteMemberVote(blockHash string) {
	h := normHash(blockHash)
	memberMu.Lock()
	opened, ok := memberWindows[h]
	memberMu.Unlock()
	if ok {
		metrics.CRDTSyncLateVoteSeconds.Observe(now().Sub(opened).Seconds())
	}
}

func normHash(h string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(h, "0x"), "0X"))
}

// MarkTrigger records that the vote trigger was sent and observes the setup step.
func (r *Round) MarkTrigger() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished || !r.trigger.IsZero() {
		return
	}
	r.trigger = now()
	d := r.trigger.Sub(r.start)
	r.steps[metrics.StepSetup] = d
	metrics.ConsensusStepSeconds.WithLabelValues(metrics.StepSetup).Observe(d.Seconds())
}

// Mark records step at the current time, measured from the trigger. A step is
// recorded once; a step before the trigger, or after Finish, is ignored.
func (r *Round) Mark(step string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.markLocked(step)
}

func (r *Round) markLocked(step string) {
	if r.finished || r.trigger.IsZero() {
		return
	}
	if _, done := r.steps[step]; done {
		return
	}
	d := now().Sub(r.trigger)
	r.steps[step] = d
	metrics.ConsensusStepSeconds.WithLabelValues(step).Observe(d.Seconds())
}

// HasVotesFrom reports whether a vote from every peer in voters (except skip)
// has been stored since the trigger. Empty voters never count as complete.
func (r *Round) HasVotesFrom(voters map[string]string, skip string) bool {
	if r == nil || len(voters) == 0 {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.trigger.IsZero() {
		return false
	}
	n := 0
	for id := range voters {
		if id == skip {
			continue
		}
		if _, ok := r.votes[id]; !ok {
			return false
		}
		n++
	}
	return n > 0
}

// VotesFromCount reports how many peers in voters (except skip) have a vote
// stored since the trigger, and how many it expects. Before the trigger, or
// with no voters, both are 0.
func (r *Round) VotesFromCount(voters map[string]string, skip string) (have, expected int) {
	if r == nil || len(voters) == 0 {
		return 0, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.trigger.IsZero() {
		return 0, 0
	}
	for id := range voters {
		if id == skip {
			continue
		}
		expected++
		if _, ok := r.votes[id]; ok {
			have++
		}
	}
	return have, expected
}

// MarkWaitEnd records the end of the fixed wait before result collection and
// how many distinct votes were held then.
func (r *Round) MarkWaitEnd() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished || r.trigger.IsZero() || r.waitVotes >= 0 {
		return
	}
	r.markLocked(metrics.StepWaitEnd)
	r.waitVotes = len(r.votes)
	metrics.ConsensusVotesAtWaitEnd.Observe(float64(r.waitVotes))
}

func (r *Round) noteVote(sender string) {
	if r == nil || sender == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished || r.trigger.IsZero() {
		return
	}
	if _, seen := r.votes[sender]; seen || len(r.votes) >= maxDetail {
		return
	}
	d := now().Sub(r.trigger)
	r.votes[sender] = d
	metrics.ConsensusVoteArrivalSeconds.Observe(d.Seconds())
}

// NoteResult records one committee member's result read: outcome is one of
// metrics.ConsensusResultOutcomes, d the time since the request was sent. The
// first ok result also marks the first_result step.
func (r *Round) NoteResult(peer, outcome string, d time.Duration) {
	if r == nil {
		return
	}
	metrics.ConsensusResultSeconds.WithLabelValues(outcome).Observe(d.Seconds())
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished {
		return
	}
	if len(r.results) < maxDetail {
		r.results = append(r.results, result{peer: peer, outcome: outcome, d: d})
	}
	if outcome == metrics.ResultOK {
		r.markLocked(metrics.StepFirstResult)
	}
}

// Summary is what the "round timing" log line carries.
type Summary struct {
	Height    uint64
	Period    uint64
	BlockHash string
	Outcome   string
	Reason    string
	TotalMS   int64
	// StepsMS holds every recorded step: setup from the round start, the
	// rest from the vote trigger.
	StepsMS map[string]int64
	// Votes: distinct validators whose vote was stored, the arrival
	// percentiles (ms since the trigger), and the count when the wait ended
	// (-1 if the wait never ended).
	Votes        int
	VoteP50MS    int64
	VoteP95MS    int64
	VoteMaxMS    int64
	VotesAtWait  int
	VoteDetail   string // "peer:ms,..." in arrival order
	Results      map[string]int
	ResultDetail string // "peer:outcome:ms,..." in request-return order
}

// Finish ends the round: it observes jmdn_consensus_round_seconds, removes the
// round from the registry and returns the summary to log. ok is false if the
// round was nil or already finished.
func (r *Round) Finish(outcome, reason string) (s Summary, ok bool) {
	if r == nil {
		return Summary{}, false
	}
	r.mu.Lock()
	if r.finished {
		r.mu.Unlock()
		return Summary{}, false
	}
	r.finished = true
	total := now().Sub(r.start)
	s = r.summaryLocked(outcome, reason, total)
	r.mu.Unlock()

	metrics.ConsensusRoundSeconds.WithLabelValues(outcome, reason).Observe(total.Seconds())
	activeMu.Lock()
	if active[r.BlockHash] == r {
		delete(active, r.BlockHash)
	}
	activeMu.Unlock()
	return s, true
}

func (r *Round) summaryLocked(outcome, reason string, total time.Duration) Summary {
	s := Summary{
		Height:      r.Height,
		Period:      r.Period,
		BlockHash:   r.BlockHash,
		Outcome:     outcome,
		Reason:      reason,
		TotalMS:     total.Milliseconds(),
		StepsMS:     make(map[string]int64, len(r.steps)),
		Votes:       len(r.votes),
		VotesAtWait: r.waitVotes,
		Results:     map[string]int{},
	}
	for k, v := range r.steps {
		s.StepsMS[k] = v.Milliseconds()
	}

	type vt struct {
		peer string
		d    time.Duration
	}
	vs := make([]vt, 0, len(r.votes))
	for p, d := range r.votes {
		vs = append(vs, vt{p, d})
	}
	sort.Slice(vs, func(i, j int) bool {
		if vs[i].d != vs[j].d {
			return vs[i].d < vs[j].d
		}
		return vs[i].peer < vs[j].peer
	})
	if n := len(vs); n > 0 {
		s.VoteP50MS = vs[pct(n, 50)].d.Milliseconds()
		s.VoteP95MS = vs[pct(n, 95)].d.Milliseconds()
		s.VoteMaxMS = vs[n-1].d.Milliseconds()
	}
	var b strings.Builder
	for i, v := range vs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(v.peer)
		b.WriteByte(':')
		b.WriteString(itoa(v.d.Milliseconds()))
	}
	s.VoteDetail = b.String()

	b.Reset()
	for i, res := range r.results {
		s.Results[res.outcome]++
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(res.peer)
		b.WriteByte(':')
		b.WriteString(res.outcome)
		b.WriteByte(':')
		b.WriteString(itoa(res.d.Milliseconds()))
	}
	s.ResultDetail = b.String()
	return s
}

// pct is the nearest-rank index of the p-th percentile among n sorted values.
func pct(n, p int) int {
	i := (n*p + 99) / 100 // ceil(n*p/100)
	if i < 1 {
		i = 1
	}
	return i - 1
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }
