package Sequencer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	BLS_Signer "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	"gossipnode/config"
	"gossipnode/config/settings"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
)

// commitAnswer is a member's locking answer carrying a COMMIT.
func commitAnswer(t *testing.T, pid string, agree bool, sig string) map[string]json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(BLS_Signer.BLSresponse{PeerID: pid, Agree: agree, Signature: sig})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]json.RawMessage{"bls": raw}
}

// fakeCommitters answers COMMIT requests per member: after delay with the
// given answer, with an error (refusal), or never (until cancelled).
type fakeCommitters struct {
	t         *testing.T
	delay     map[peer.ID]time.Duration // < 0: never answers
	refuse    map[peer.ID]bool
	claim     map[peer.ID]string // answer under another PeerID
	disagree  map[peer.ID]bool
	mu        sync.Mutex
	cancelled map[peer.ID]bool
}

func newFakeCommitters(t *testing.T) *fakeCommitters {
	return &fakeCommitters{t: t, delay: map[peer.ID]time.Duration{}, refuse: map[peer.ID]bool{},
		claim: map[peer.ID]string{}, disagree: map[peer.ID]bool{}, cancelled: map[peer.ID]bool{}}
}

func (f *fakeCommitters) ask(ctx context.Context, id peer.ID) (map[string]json.RawMessage, error) {
	d := f.delay[id]
	var wait <-chan time.Time
	if d >= 0 {
		wait = time.After(d)
	}
	select {
	case <-wait:
		if f.refuse[id] {
			return nil, errors.New("refused: commit refused")
		}
		pid := id.String()
		if c, ok := f.claim[id]; ok {
			pid = c
		}
		return commitAnswer(f.t, pid, !f.disagree[id], "sig-"+pid), nil
	case <-ctx.Done():
		f.mu.Lock()
		f.cancelled[id] = true
		f.mu.Unlock()
		return nil, ctx.Err()
	}
}

// atLeast certifies once n COMMITs are in (stands in for the BLS certificate).
func atLeast(n int) func([]BLS_Signer.BLSresponse) bool {
	return func(c []BLS_Signer.BLSresponse) bool { return len(c) >= n }
}

func TestCommitFromAnswer(t *testing.T) {
	pid := peer.ID("member-a")
	cases := []struct {
		name string
		ans  map[string]json.RawMessage
		ok   bool
	}{
		{"agreeing signed commit", commitAnswer(t, pid.String(), true, "s"), true},
		{"disagree", commitAnswer(t, pid.String(), false, "s"), false},
		{"no signature", commitAnswer(t, pid.String(), true, ""), false},
		{"names another peer", commitAnswer(t, "member-b", true, "s"), false},
		{"no bls field", map[string]json.RawMessage{}, false},
		{"bad json", map[string]json.RawMessage{"bls": json.RawMessage(`{`)}, false},
		{"nil answer", nil, false},
	}
	for _, c := range cases {
		if got := commitFromAnswer(pid, c.ans) != nil; got != c.ok {
			t.Errorf("%s: got commit=%v, want %v", c.name, got, c.ok)
		}
	}
}

// The 8952 case: everyone has committed except one slow member. Collection
// stops at quorum + grace instead of waiting for it, and cancels its request.
func TestCollectCommits_StopsAtQuorumAndCutsShortTheSlow(t *testing.T) {
	m := ids(7)
	f := newFakeCommitters(t)
	for _, id := range m {
		f.delay[id] = 10 * time.Millisecond
	}
	slow := m[6]
	f.delay[slow] = -1

	start := time.Now()
	commits, cut := collectCommitsWith(context.Background(), m, 50*time.Millisecond, f.ask, atLeast(5), goSpawn, nil)
	if el := time.Since(start); el > time.Second {
		t.Fatalf("took %v, want about grace after quorum", el)
	}
	if len(commits) != 6 {
		t.Fatalf("commits = %d, want 6", len(commits))
	}
	if len(cut) != 1 || cut[0] != slow {
		t.Fatalf("cut short = %v, want [%s]", cut, slow)
	}
	time.Sleep(50 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.cancelled[slow] {
		t.Fatal("the slow member's request was not cancelled")
	}
}

// Without a quorum it waits for every member, as today.
func TestCollectCommits_NoQuorumWaitsForAll(t *testing.T) {
	m := ids(5)
	f := newFakeCommitters(t)
	for i, id := range m {
		f.delay[id] = time.Duration(i*40) * time.Millisecond
	}
	start := time.Now()
	commits, cut := collectCommitsWith(context.Background(), m, 10*time.Millisecond, f.ask, atLeast(99), goSpawn, nil)
	if el := time.Since(start); el < 150*time.Millisecond {
		t.Fatalf("returned after %v, before the last member answered", el)
	}
	if len(commits) != 5 || len(cut) != 0 {
		t.Fatalf("commits=%d cut=%d, want 5 and 0", len(commits), len(cut))
	}
}

// Refusals, disagreeing and impersonating answers never count toward the stop:
// collection keeps waiting until enough real COMMITs are in.
func TestCollectCommits_OnlyRealCommitsCount(t *testing.T) {
	m := ids(7)
	f := newFakeCommitters(t)
	for _, id := range m {
		f.delay[id] = 5 * time.Millisecond
	}
	f.refuse[m[0]], f.refuse[m[1]] = true, true
	f.claim[m[2]] = m[3].String() // answers as someone else
	f.disagree[m[4]] = true
	f.delay[m[6]] = 200 * time.Millisecond // the 3rd real commit, late

	var mu sync.Mutex
	errs := 0
	onErr := func(peer.ID, error) { mu.Lock(); errs++; mu.Unlock() }
	start := time.Now()
	commits, cut := collectCommitsWith(context.Background(), m, 10*time.Millisecond, f.ask, atLeast(3), goSpawn, onErr)
	if el := time.Since(start); el < 190*time.Millisecond {
		t.Fatalf("stopped after %v: a refusal/impersonation/disagree counted toward quorum", el)
	}
	if len(commits) != 3 {
		t.Fatalf("commits = %d, want 3 (m3, m5, m6)", len(commits))
	}
	for _, c := range commits {
		if c.PeerID == m[2].String() || !c.Agree {
			t.Fatalf("bad commit kept: %+v", c)
		}
	}
	if len(cut) != 0 {
		t.Fatalf("cut short = %v, want none", cut)
	}
	mu.Lock()
	defer mu.Unlock()
	if errs != 2 {
		t.Fatalf("onErr called %d times, want 2 (the refusals)", errs)
	}
}

// The grace keeps COMMITs that arrive shortly after the quorum.
func TestCollectCommits_GraceKeepsLateCommit(t *testing.T) {
	m := ids(6)
	f := newFakeCommitters(t)
	for _, id := range m[:4] {
		f.delay[id] = 5 * time.Millisecond
	}
	f.delay[m[4]] = 40 * time.Millisecond
	f.delay[m[5]] = -1
	commits, cut := collectCommitsWith(context.Background(), m, 300*time.Millisecond, f.ask, atLeast(4), goSpawn, nil)
	if len(commits) != 5 {
		t.Fatalf("commits = %d, want 5 (the late one inside the grace)", len(commits))
	}
	if len(cut) != 1 || cut[0] != m[5] {
		t.Fatalf("cut short = %v, want [%s]", cut, m[5])
	}
}

// Shutdown (ctx cancelled) ends collection without waiting for anyone.
func TestCollectCommits_ContextCancelEnds(t *testing.T) {
	m := ids(3)
	f := newFakeCommitters(t)
	for _, id := range m {
		f.delay[id] = -1
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	start := time.Now()
	commits, _ := collectCommitsWith(ctx, m, time.Second, f.ask, atLeast(1), goSpawn, nil)
	if el := time.Since(start); el > time.Second || len(commits) != 0 {
		t.Fatalf("commits=%d after %v, want 0 soon after the cancel", len(commits), el)
	}
}

// Default: no settings loaded / default config → 0 = wait for all (today).
func TestLockingCommitGraceDefaultOff(t *testing.T) {
	if got := lockingCommitGrace(); got != 0 {
		t.Fatalf("lockingCommitGrace() = %v, want 0", got)
	}
	if d := settings.DefaultConfig().Consensus.LockingCommitGrace; d != 0 {
		t.Fatalf("default locking_commit_grace = %v, want 0", d)
	}
}

// A bounded locking request to a member that reads the request and never
// answers ends at lockingRequestTimeout, not at the reader's 45 s timer.
func TestRequestLockingPhaseBoundedRead(t *testing.T) {
	mn := mocknet.New()
	defer mn.Close()
	a, err := mn.GenPeer()
	if err != nil {
		t.Fatal(err)
	}
	b, err := mn.GenPeer()
	if err != nil {
		t.Fatal(err)
	}
	if err := mn.LinkAll(); err != nil {
		t.Fatal(err)
	}
	if err := mn.ConnectAllButSelf(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	defer close(done)
	b.SetStreamHandler(config.SubmitMessageProtocol, func(s network.Stream) {
		// Silent member: reads the request (and the close), never answers.
		_, _ = io.Copy(io.Discard, s)
		<-done
		_ = s.Close()
	})

	old := lockingRequestTimeout
	lockingRequestTimeout = 300 * time.Millisecond
	defer func() { lockingRequestTimeout = old }()

	c := &Consensus{Host: a}
	start := time.Now()
	_, err = c.requestLockingPhaseRead(context.Background(), b.ID(), map[string]interface{}{"phase": "commit"}, true)
	if err == nil {
		t.Fatal("silent member: want an error")
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("bounded read took %v, want about lockingRequestTimeout (300ms)", el)
	}

	// Cancelling the caller's context also ends the read at once.
	ctx, cancel := context.WithCancel(context.Background())
	lockingRequestTimeout = 10 * time.Second
	time.AfterFunc(100*time.Millisecond, cancel)
	start = time.Now()
	if _, err := c.requestLockingPhaseRead(ctx, b.ID(), map[string]interface{}{"phase": "commit"}, true); err == nil {
		t.Fatal("cancelled: want an error")
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("cancelled read took %v, want about 100ms", el)
	}
}
