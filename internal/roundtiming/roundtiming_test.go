package roundtiming

import (
	"strings"
	"testing"
	"time"

	"gossipnode/metrics"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// fakeClock replaces now for one test.
type fakeClock struct{ t time.Time }

func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func useFakeClock(t *testing.T) *fakeClock {
	t.Helper()
	c := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	prev := now
	now = func() time.Time { return c.t }
	t.Cleanup(func() {
		now = prev
		activeMu.Lock()
		active = map[string]*Round{}
		activeMu.Unlock()
	})
	return c
}

func sampleCount(t *testing.T, o prometheus.Observer) uint64 {
	t.Helper()
	m, ok := o.(prometheus.Metric)
	if !ok {
		t.Fatalf("observer %T is not a metric", o)
	}
	var pb dto.Metric
	if err := m.Write(&pb); err != nil {
		t.Fatal(err)
	}
	return pb.GetHistogram().GetSampleCount()
}

func stepCount(t *testing.T, step string) uint64 {
	return sampleCount(t, metrics.ConsensusStepSeconds.WithLabelValues(step))
}

// A full round: setup from the start, every other step from the trigger,
// votes and results in the summary, and the round metric observed once.
func TestRound_FullRoundSummary(t *testing.T) {
	c := useFakeClock(t)
	roundsBefore := sampleCount(t, metrics.ConsensusRoundSeconds.WithLabelValues(metrics.OutcomeCertified, metrics.ReasonNone))
	setupBefore := stepCount(t, metrics.StepSetup)
	arrivalsBefore := sampleCount(t, metrics.ConsensusVoteArrivalSeconds)

	r := Begin(12, 1, "0xABCDEF")
	c.advance(7 * time.Second)
	r.MarkTrigger()

	c.advance(500 * time.Millisecond)
	NoteVote("abcdef", "v1") // hash matched without 0x, any case
	c.advance(500 * time.Millisecond)
	NoteVote("0xabcdef", "v2")
	NoteVote("0xabcdef", "v1") // second vote of v1: ignored
	c.advance(14 * time.Second)
	r.MarkWaitEnd() // at 15 s
	NoteVote("0xabcdef", "v3")

	r.NoteResult("m1", metrics.ResultOK, 2*time.Second)
	c.advance(time.Second)
	r.NoteResult("m2", metrics.ResultTimeout, 45*time.Second)
	r.Mark(metrics.StepLastResult)
	r.Mark(metrics.StepCertVerified)
	r.Mark(metrics.StepCertVerified) // recorded once

	s, ok := r.Finish(metrics.OutcomeCertified, metrics.ReasonNone)
	if !ok {
		t.Fatal("Finish: ok=false")
	}
	if s.Height != 12 || s.Period != 1 || s.BlockHash != "abcdef" {
		t.Fatalf("identity: %+v", s)
	}
	if s.StepsMS[metrics.StepSetup] != 7000 {
		t.Fatalf("setup %d ms, want 7000 (from the round start)", s.StepsMS[metrics.StepSetup])
	}
	if s.StepsMS[metrics.StepWaitEnd] != 15000 {
		t.Fatalf("wait_end %d ms, want 15000 (from the trigger)", s.StepsMS[metrics.StepWaitEnd])
	}
	if s.StepsMS[metrics.StepFirstResult] != 15000 || s.StepsMS[metrics.StepLastResult] != 16000 {
		t.Fatalf("result steps: %v", s.StepsMS)
	}
	if s.TotalMS != 23000 {
		t.Fatalf("total %d ms, want 23000", s.TotalMS)
	}
	if s.Votes != 3 || s.VotesAtWait != 2 {
		t.Fatalf("votes %d at wait %d, want 3 and 2", s.Votes, s.VotesAtWait)
	}
	if s.VoteP50MS != 1000 || s.VoteMaxMS != 15000 {
		t.Fatalf("vote percentiles p50=%d max=%d", s.VoteP50MS, s.VoteMaxMS)
	}
	if s.VoteDetail != "v1:500,v2:1000,v3:15000" {
		t.Fatalf("vote detail %q", s.VoteDetail)
	}
	if s.Results[metrics.ResultOK] != 1 || s.Results[metrics.ResultTimeout] != 1 {
		t.Fatalf("results %v", s.Results)
	}
	if !strings.Contains(s.ResultDetail, "m2:timeout:45000") {
		t.Fatalf("result detail %q", s.ResultDetail)
	}

	if got := sampleCount(t, metrics.ConsensusRoundSeconds.WithLabelValues(metrics.OutcomeCertified, metrics.ReasonNone)) - roundsBefore; got != 1 {
		t.Fatalf("round histogram rose by %d, want 1", got)
	}
	if got := stepCount(t, metrics.StepSetup) - setupBefore; got != 1 {
		t.Fatalf("setup step rose by %d, want 1", got)
	}
	if got := sampleCount(t, metrics.ConsensusVoteArrivalSeconds) - arrivalsBefore; got != 3 {
		t.Fatalf("vote arrivals rose by %d, want 3", got)
	}
	if Lookup("abcdef") != nil {
		t.Fatal("a finished round must leave the registry")
	}
	if _, again := r.Finish(metrics.OutcomeFailed, metrics.ReasonNoQuorum); again {
		t.Fatal("a second Finish must do nothing")
	}
}

// Before the trigger nothing but setup can be recorded, and a vote for a
// block no round is timing is ignored.
func TestRound_BeforeTriggerAndUnknownBlock(t *testing.T) {
	c := useFakeClock(t)
	r := Begin(5, 0, "0x01")
	NoteVote("0x01", "early")
	r.Mark(metrics.StepWaitEnd)
	r.MarkWaitEnd()
	NoteVote("0x02", "other-block")
	c.advance(time.Second)
	s, _ := r.Finish(metrics.OutcomeFailed, metrics.ReasonTriggerFailed)
	if s.Votes != 0 || len(s.StepsMS) != 0 || s.VotesAtWait != -1 {
		t.Fatalf("nothing should be recorded before the trigger: %+v", s)
	}
}

// Every method is a no-op on a nil round.
func TestRound_NilSafe(t *testing.T) {
	var r *Round
	r.MarkTrigger()
	r.Mark(metrics.StepApplyEnd)
	r.MarkWaitEnd()
	r.NoteResult("p", metrics.ResultOK, time.Second)
	if _, ok := r.Finish(metrics.OutcomeCertified, metrics.ReasonNone); ok {
		t.Fatal("Finish on nil must report ok=false")
	}
	NoteVote("0xnone", "p")
}

// A round that never finishes cannot make the registry grow without bound.
func TestRegistry_Bounded(t *testing.T) {
	c := useFakeClock(t)
	first := Begin(1, 0, "0xfirst")
	for i := 0; i < maxActive+5; i++ {
		c.advance(time.Millisecond)
		Begin(uint64(i+2), 0, "0x"+string(rune('a'+i%26))+itoa(int64(i)))
	}
	activeMu.Lock()
	n := len(active)
	activeMu.Unlock()
	if n > maxActive {
		t.Fatalf("registry holds %d rounds, cap %d", n, maxActive)
	}
	if Lookup("0xfirst") != nil {
		t.Fatal("the oldest round should have been dropped")
	}
	_ = first
}

func TestPct(t *testing.T) {
	for _, tc := range []struct{ n, p, want int }{
		{1, 50, 0}, {1, 95, 0}, {2, 50, 0}, {3, 50, 1}, {10, 95, 9}, {20, 95, 18}, {100, 50, 49},
	} {
		if got := pct(tc.n, tc.p); got != tc.want {
			t.Errorf("pct(%d,%d)=%d want %d", tc.n, tc.p, got, tc.want)
		}
	}
}

// W3: on a committee member, votes stored while its sync window for the block
// is open are observed with their delay after the window opened; none after
// the window closed, and none for another block.
func TestMemberWindow_LateVotes(t *testing.T) {
	c := useFakeClock(t)
	before := sampleCount(t, metrics.CRDTSyncLateVoteSeconds)

	closeWin := OpenMemberWindow("0xAB")
	c.advance(1500 * time.Millisecond)
	NoteVote("ab", "v1")   // same block, other spelling
	NoteVote("0xcd", "v2") // another block: not observed
	closeWin()
	NoteVote("0xab", "v3") // window closed: not observed

	if got := sampleCount(t, metrics.CRDTSyncLateVoteSeconds) - before; got != 1 {
		t.Fatalf("late votes observed: %d, want 1", got)
	}
	memberMu.Lock()
	n := len(memberWindows)
	memberMu.Unlock()
	if n != 0 {
		t.Fatalf("%d member windows left open", n)
	}
}

// HasVotesFrom: complete only once every expected voter (except the skipped
// one) has a vote since the trigger.
func TestRound_HasVotesFrom(t *testing.T) {
	c := useFakeClock(t)
	r := Begin(1, 0, "0xee")
	voters := map[string]string{"seq": "", "v1": "", "v2": ""}
	if r.HasVotesFrom(voters, "seq") {
		t.Fatal("complete before the trigger")
	}
	r.MarkTrigger()
	c.advance(time.Millisecond)
	NoteVote("0xee", "v1")
	if r.HasVotesFrom(voters, "seq") {
		t.Fatal("complete with v2 missing")
	}
	NoteVote("0xee", "v2")
	if !r.HasVotesFrom(voters, "seq") {
		t.Fatal("every voter except the sequencer voted: want complete")
	}
	if r.HasVotesFrom(nil, "seq") {
		t.Fatal("an empty voter set must never count as complete")
	}
}
