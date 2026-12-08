package BLS_Signer

import (
	"strings"
	"testing"
)

func TestBlockVoteMessage_DomainByHeight(t *testing.T) {
	prev := lockingFromHeightFn
	lockingFromHeightFn = func() uint64 { return 100 }
	t.Cleanup(func() { lockingFromHeightFn = prev })

	below, err := BlockVoteMessage(1, 99, "0xAB", "0xCD", 1)
	if err != nil {
		t.Fatal(err)
	}
	v3, _ := CanonicalVoteMessageV3(1, 99, "0xAB", "0xCD", 1)
	if string(below) != string(v3) {
		t.Fatalf("below the locking height the vote is the v3 vote, got %s", below)
	}
	at, err := BlockVoteMessage(1, 100, "0xAB", "0xCD", 1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(at), TallyVotePrefix+":") || strings.HasPrefix(string(at), BlockBoundVotePrefix) {
		t.Fatalf("at a locked height the vote is tally-only, got %s", at)
	}
	if _, err := BlockVoteMessage(1, 100, "", "0xCD", 1); err == nil {
		t.Fatal("empty bindings must be refused")
	}
}
