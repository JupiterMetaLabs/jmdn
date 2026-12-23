package roundtiming

import (
	"testing"
	"time"
)

func TestRound_VotesFromCount(t *testing.T) {
	c := useFakeClock(t)
	r := Begin(2, 0, "0xef")
	voters := map[string]string{"seq": "", "v1": "", "v2": "", "v3": ""}
	if h, e := r.VotesFromCount(voters, "seq"); h != 0 || e != 0 {
		t.Fatalf("before the trigger: got %d/%d, want 0/0", h, e)
	}
	r.MarkTrigger()
	c.advance(time.Millisecond)
	NoteVote("0xef", "v1")
	NoteVote("0xef", "v3")
	if h, e := r.VotesFromCount(voters, "seq"); h != 2 || e != 3 {
		t.Fatalf("got %d/%d, want 2/3 (sequencer not expected)", h, e)
	}
	if h, e := r.VotesFromCount(nil, "seq"); h != 0 || e != 0 {
		t.Fatalf("no voters: got %d/%d, want 0/0", h, e)
	}
}
