package locking

import (
	"errors"
	"fmt"
	"testing"
)

// A signer name containing the separators of a naive encoding must not make a
// forged prepare certificate share the cache key of a genuine one, so a timeout
// certificate cannot carry an unverified certificate behind a genuine copy.
func TestPQCMemoKeyIsUnambiguous(t *testing.T) {
	v := verifierFor(map[uint64]Committee{0: seats("m1", "m2", "m3", "m4"), 1: seats("m1", "m2", "m3", "m4")})
	good := makePQC(9, 0, "A", "m1", "m2", "m3")
	forged := *good
	forged.Votes = []Vote{
		{Signer: fmt.Sprintf("m1:%x,m2", good.Votes[0].Sig), Sig: good.Votes[1].Sig},
		{Signer: "m3", Sig: good.Votes[2].Sig},
	}
	if pqcMemoKey(testChain, good) == pqcMemoKey(testChain, &forged) {
		t.Fatal("a forged vote set must not share the genuine certificate's key")
	}
	tc := makeTC(9, 1, makeTimeout("m1", 9, 1, good), makeTimeout("m2", 9, 1, &forged), makeTimeout("m3", 9, 1, nil))
	if _, err := v.VerifyTC(tc); !errors.Is(err, ErrBadVote) {
		t.Fatalf("a TC carrying a certificate that does not verify must be refused, got %v", err)
	}
	// The same certificate twice is still verified once and accepted.
	tc = makeTC(9, 1, makeTimeout("m1", 9, 1, good), makeTimeout("m2", 9, 1, good), makeTimeout("m3", 9, 1, nil))
	if _, err := v.VerifyTC(tc); err != nil {
		t.Fatalf("repeated genuine certificate: %v", err)
	}
}
