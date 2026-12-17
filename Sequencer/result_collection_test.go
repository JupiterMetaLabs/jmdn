package Sequencer

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	BLS_Signer "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"

	"github.com/libp2p/go-libp2p/core/peer"
)

// fakeMembers answers result requests: each member answers after its delay
// (or blocks until cancelled when the delay is negative).
type fakeMembers struct {
	delay     map[peer.ID]time.Duration
	claim     map[peer.ID]string // answer under another PeerID
	mu        sync.Mutex
	cancelled map[peer.ID]bool
}

func (f *fakeMembers) request(ctx context.Context, id peer.ID) *BLS_Signer.BLSresponse {
	d := f.delay[id]
	var wait <-chan time.Time
	if d >= 0 {
		wait = time.After(d)
	}
	select {
	case <-wait:
		pid := id.String()
		if c, ok := f.claim[id]; ok {
			pid = c
		}
		return &BLS_Signer.BLSresponse{PeerID: pid, Agree: true}
	case <-ctx.Done():
		f.mu.Lock()
		f.cancelled[id] = true
		f.mu.Unlock()
		return nil
	}
}

func goSpawn(fn func(context.Context) error) { go func() { _ = fn(context.Background()) }() }

func ids(n int) []peer.ID {
	out := make([]peer.ID, n)
	for i := range out {
		out[i] = peer.ID(string(rune('a' + i)))
	}
	return out
}

// W3: once the answers so far certify, collection waits only the grace and
// then cancels the members still silent, instead of waiting their 45 s.
func TestCollectResults_StopsAtQuorumAndCancelsTheRest(t *testing.T) {
	m := ids(7)
	f := &fakeMembers{delay: map[peer.ID]time.Duration{}, cancelled: map[peer.ID]bool{}}
	for i, id := range m {
		if i < 5 {
			f.delay[id] = 10 * time.Millisecond
		} else {
			f.delay[id] = -1 // never answers
		}
	}
	certify := func(r []BLS_Signer.BLSresponse) bool { return len(r) >= 5 }

	start := time.Now()
	got, unfinished := collectResults(context.Background(), m, 50*time.Millisecond, f.request, certify, goSpawn)
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("collection took %v; it must stop at quorum plus the grace", took)
	}
	if len(got) != 5 {
		t.Fatalf("got %d results, want the 5 that answered", len(got))
	}
	if len(unfinished) != 2 || unfinished[0] != m[5] || unfinished[1] != m[6] {
		t.Fatalf("cut short: %v, want the 2 silent members", unfinished)
	}
	deadline := time.Now().Add(time.Second)
	for {
		f.mu.Lock()
		n := len(f.cancelled)
		f.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d silent members cancelled, want 2", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Answers that never certify: collection waits for every member, as today.
func TestCollectResults_NoQuorumWaitsForAll(t *testing.T) {
	m := ids(4)
	f := &fakeMembers{delay: map[peer.ID]time.Duration{}, cancelled: map[peer.ID]bool{}}
	for i, id := range m {
		f.delay[id] = time.Duration(i*20) * time.Millisecond
	}
	got, unfinished := collectResults(context.Background(), m, 10*time.Millisecond, f.request,
		func([]BLS_Signer.BLSresponse) bool { return false }, goSpawn)
	if len(got) != 4 || len(unfinished) != 0 {
		t.Fatalf("got %d results, %d cut short; want all 4 answered, none cut short", len(got), len(unfinished))
	}
}

// Answers arriving during the grace are kept; an answer naming another peer
// is dropped.
func TestCollectResults_GraceKeepsLateAnswersAndDropsImpersonation(t *testing.T) {
	m := ids(4)
	f := &fakeMembers{
		delay:     map[peer.ID]time.Duration{m[0]: 0, m[1]: 0, m[2]: 30 * time.Millisecond, m[3]: 0},
		claim:     map[peer.ID]string{m[3]: "someone-else"},
		cancelled: map[peer.ID]bool{},
	}
	got, _ := collectResults(context.Background(), m, 200*time.Millisecond, f.request,
		func(r []BLS_Signer.BLSresponse) bool { return len(r) >= 2 }, goSpawn)
	if len(got) != 3 {
		t.Fatalf("got %d results, want 3 (two quick, one in the grace; the impersonation dropped)", len(got))
	}
	for _, r := range got {
		if r.PeerID == "someone-else" {
			t.Fatal("an answer under another peer's ID must be dropped")
		}
	}
}

// Defaults: with no settings loaded, today's 15 s wait and no early stop.
func TestRoundTimingSettingsDefaults(t *testing.T) {
	if got := voteCollectionWait(); got != 15*time.Second {
		t.Fatalf("voteCollectionWait() = %v, want 15s", got)
	}
	if got := resultQuorumGrace(); got != 0 {
		t.Fatalf("resultQuorumGrace() = %v, want 0 (wait for all)", got)
	}
}

// The sequencer's wait ends as soon as every expected vote is in, and at the
// limit otherwise.
func TestWaitVotes(t *testing.T) {
	var ready atomic.Bool
	go func() { time.Sleep(30 * time.Millisecond); ready.Store(true) }()
	start := time.Now()
	waitVotes(context.Background(), 5*time.Second, 5*time.Millisecond, ready.Load)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("all votes in after 30ms, but waited %v", took)
	}
	start = time.Now()
	waitVotes(context.Background(), 40*time.Millisecond, 5*time.Millisecond, func() bool { return false })
	if took := time.Since(start); took < 40*time.Millisecond {
		t.Fatalf("returned after %v, before the limit", took)
	}
	if !voteCollectionEarly() {
		t.Fatal("vote_collection_early must default on")
	}
}

// Reputation never classifies a member whose read was cut short by the stop
// at quorum; everyone else is classified as before.
func TestCutShortExcludedFromReputation(t *testing.T) {
	c := &Consensus{}
	a, b, cc := peer.ID("a").String(), peer.ID("b").String(), peer.ID("c").String()
	committee := []string{a, b, cc}
	if kept, cut := c.cutShortExcluded(committee); cut != 0 || len(kept) != 3 {
		t.Fatalf("nothing cut short: kept %v cut %d", kept, cut)
	}
	c.noteCutShort([]peer.ID{"b"})
	kept, cut := c.cutShortExcluded(committee)
	if cut != 1 || len(kept) != 2 || kept[0] != a || kept[1] != cc {
		t.Fatalf("kept %v cut %d, want [a c] and 1", kept, cut)
	}
}
