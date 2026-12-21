package messaging

import (
	"testing"

	"github.com/JupiterMetaLabs/avc/committee"

	"gossipnode/internal/sequencerid"
)

func TestWithoutSequencerSeat(t *testing.T) {
	prev := sequencerUnseatedFromHeight
	t.Cleanup(func() { sequencerUnseatedFromHeight = prev })
	sequencerUnseatedFromHeight = func() uint64 { return 100 }

	snap := committee.Snapshot{Epoch: 3, Members: []committee.Member{{PeerID: "seq"}, {PeerID: "a"}, {PeerID: "b"}}}
	ids := func(s committee.Snapshot) []string {
		out := []string{}
		for _, m := range s.Members {
			out = append(out, m.PeerID)
		}
		return out
	}

	if got := withoutSequencerSeat(snap, 99, "seq"); len(got.Members) != 3 {
		t.Fatalf("below the height the pool must not change, got %v", ids(got))
	}
	got := withoutSequencerSeat(snap, 100, "seq")
	if len(got.Members) != 2 || got.Members[0].PeerID != "a" || got.Members[1].PeerID != "b" || got.Epoch != 3 {
		t.Fatalf("from the height the sequencer must be dropped, got %v", ids(got))
	}
	if len(snap.Members) != 3 {
		t.Fatal("input snapshot must not be modified")
	}
	if got := withoutSequencerSeat(snap, 100, "other"); len(got.Members) != 3 {
		t.Fatalf("sequencer not in pool: unchanged, got %v", ids(got))
	}
	for _, s := range []string{"", sequencerid.Unknown} {
		if got := withoutSequencerSeat(snap, 100, s); len(got.Members) != 3 {
			t.Fatalf("unknown sequencer %q: unchanged, got %v", s, ids(got))
		}
	}
	only := committee.Snapshot{Members: []committee.Member{{PeerID: "seq"}}}
	if got := withoutSequencerSeat(only, 100, "seq"); len(got.Members) != 1 {
		t.Fatal("a pool that would be left empty must stay unchanged")
	}
	sequencerUnseatedFromHeight = func() uint64 { return 0 }
	if got := withoutSequencerSeat(snap, 1000, "seq"); len(got.Members) != 3 {
		t.Fatal("0 = off")
	}
}
