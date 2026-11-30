package locking

import (
	"bytes"
	"errors"
	"testing"
)

func TestMessagesAreDomainSeparated(t *testing.T) {
	p := PrepareMessage(1, 10, 2, "0xabc", "0xch")
	c := CommitMessage(1, 10, 2, "0xabc", "0xch")
	if bytes.Equal(p, c) {
		t.Fatal("prepare and commit messages must differ")
	}
	for _, m := range [][]byte{p, c, TimeoutMessage(1, 10, 2, nil)} {
		if bytes.HasPrefix(m, []byte("zkvote:")) {
			t.Fatalf("must not share the v3 vote domain: %s", m)
		}
	}
	if bytes.Equal(PrepareMessage(1, 10, 2, "0xabc", "0xch"), PrepareMessage(2, 10, 2, "0xabc", "0xch")) {
		t.Fatal("chain id must be bound")
	}
	q := makePQC(10, 1, "A", "m1")
	if bytes.Equal(TimeoutMessage(1, 10, 2, nil), TimeoutMessage(1, 10, 2, q)) {
		t.Fatal("the reported prepare certificate must be bound into the timeout")
	}
}

func TestActive(t *testing.T) {
	for _, c := range []struct {
		h, from uint64
		want    bool
	}{{100, 0, false}, {99, 100, false}, {100, 100, true}, {101, 100, true}} {
		if got := Active(c.h, c.from); got != c.want {
			t.Fatalf("Active(%d, %d) = %v", c.h, c.from, got)
		}
	}
}

func TestQuorum(t *testing.T) {
	for n, want := range map[int]int{1: 1, 3: 2, 4: 3, 7: 5, 10: 7} {
		names := make([]string, n)
		for i := range names {
			names[i] = string(rune('a' + i))
		}
		if got := seats(names...).Quorum(); got != want {
			t.Fatalf("n=%d: quorum %d, want %d", n, got, want)
		}
	}
}

func TestVerifyPQC(t *testing.T) {
	v := verifierFor(map[uint64]Committee{1: seats("m1", "m2", "m3", "m4")})
	if err := v.VerifyPQC(makePQC(9, 1, "A", "m1", "m2", "m3")); err != nil {
		t.Fatalf("3 of 4 must verify: %v", err)
	}
	if err := v.VerifyPQC(makePQC(9, 1, "A", "m1", "m2")); !errors.Is(err, ErrNoQuorum) {
		t.Fatalf("2 of 4 must be below quorum, got %v", err)
	}
	if err := v.VerifyPQC(makePQC(9, 1, "A", "m1", "m2", "m5")); !errors.Is(err, ErrBadVote) {
		t.Fatalf("a non-member must be refused, got %v", err)
	}
	dup := makePQC(9, 1, "A", "m1", "m2", "m3")
	dup.Votes = append(dup.Votes, dup.Votes[0])
	if err := v.VerifyPQC(dup); !errors.Is(err, ErrBadVote) {
		t.Fatalf("a repeated member must be refused, got %v", err)
	}
	// A commit signature does not count as a prepare signature.
	q := makePQC(9, 1, "A", "m1", "m2")
	q.Votes = append(q.Votes, Vote{Signer: "m3", Sig: fakeSign("m3", CommitMessage(testChain, 9, 1, "A", q.ConsensusHash))})
	if err := v.VerifyPQC(q); !errors.Is(err, ErrBadVote) {
		t.Fatalf("a commit signature must not verify as a prepare, got %v", err)
	}
	// Moving a certificate to another block breaks it.
	moved := makePQC(9, 1, "A", "m1", "m2", "m3")
	moved.BlockHash = "B"
	if err := v.VerifyPQC(moved); err == nil {
		t.Fatal("a certificate moved to another block must not verify")
	}
}

func TestVerifyCommit(t *testing.T) {
	v := verifierFor(map[uint64]Committee{2: seats("m1", "m2", "m3", "m4")})
	ch := consensusHash("A", 2)
	var votes []Vote
	for _, s := range []string{"m2", "m3", "m4"} {
		votes = append(votes, Vote{Signer: s, Sig: fakeSign(s, CommitMessage(testChain, 9, 2, "A", ch))})
	}
	if err := v.VerifyCommit(9, 2, "A", ch, votes); err != nil {
		t.Fatalf("3 of 4 commits must verify: %v", err)
	}
	if err := v.VerifyCommit(9, 1, "A", ch, votes); err == nil {
		t.Fatal("commits for period 2 must not verify at period 1")
	}
}

func TestVerifyTC(t *testing.T) {
	cs := map[uint64]Committee{
		0: seats("m1", "m2", "m3", "m4"),
		1: seats("m2", "m3", "m4", "m5"),
	}
	v := verifierFor(cs)
	q0 := makePQC(9, 0, "A", "m1", "m2", "m3")

	high, err := v.VerifyTC(makeTC(9, 1, makeTimeout("m2", 9, 1, q0), makeTimeout("m3", 9, 1, nil), makeTimeout("m5", 9, 1, nil)))
	if err != nil {
		t.Fatalf("valid TC: %v", err)
	}
	if high == nil || high.BlockHash != "A" || high.Period != 0 {
		t.Fatalf("highest prepare certificate must be A@0, got %+v", high)
	}

	if _, err := v.VerifyTC(makeTC(9, 1, makeTimeout("m2", 9, 1, nil), makeTimeout("m3", 9, 1, nil))); !errors.Is(err, ErrNoQuorum) {
		t.Fatalf("2 of 4 timeouts must be below quorum, got %v", err)
	}

	// A prepare certificate swapped into someone's timeout breaks its signature.
	to := makeTimeout("m3", 9, 1, nil)
	to.HighPQC = q0
	if _, err := v.VerifyTC(makeTC(9, 1, makeTimeout("m2", 9, 1, nil), to, makeTimeout("m5", 9, 1, nil))); !errors.Is(err, ErrBadVote) {
		t.Fatalf("an attached certificate the signer did not report must be refused, got %v", err)
	}

	// A carried certificate that does not verify fails the TC.
	bad := makePQC(9, 0, "B", "m1", "m2")
	if _, err := v.VerifyTC(makeTC(9, 1, makeTimeout("m2", 9, 1, bad), makeTimeout("m3", 9, 1, nil), makeTimeout("m5", 9, 1, nil))); !errors.Is(err, ErrNoQuorum) {
		t.Fatalf("a carried certificate below quorum must fail the TC, got %v", err)
	}

	// A carried certificate above the TC's own period is refused.
	cs[2] = seats("m1", "m2", "m3", "m4")
	q2 := makePQC(9, 2, "A", "m1", "m2", "m3")
	if _, err := v.VerifyTC(makeTC(9, 1, makeTimeout("m2", 9, 1, q2), makeTimeout("m3", 9, 1, nil), makeTimeout("m5", 9, 1, nil))); !errors.Is(err, ErrWrongRound) {
		t.Fatalf("a certificate above the TC period must be refused, got %v", err)
	}

	// Two different certificates at the highest period: fail closed.
	qa := makePQC(9, 0, "A", "m1", "m2", "m3")
	qb := makePQC(9, 0, "B", "m1", "m2", "m4")
	if _, err := v.VerifyTC(makeTC(9, 1, makeTimeout("m2", 9, 1, qa), makeTimeout("m3", 9, 1, qb), makeTimeout("m5", 9, 1, nil))); !errors.Is(err, ErrConflictingHQ) {
		t.Fatalf("conflicting certificates must be refused, got %v", err)
	}

	// A timeout for another period cannot be mixed in.
	if _, err := v.VerifyTC(makeTC(9, 1, makeTimeout("m2", 9, 1, nil), makeTimeout("m3", 9, 0, nil), makeTimeout("m5", 9, 1, nil))); !errors.Is(err, ErrWrongRound) {
		t.Fatalf("a timeout for another period must be refused, got %v", err)
	}
}
