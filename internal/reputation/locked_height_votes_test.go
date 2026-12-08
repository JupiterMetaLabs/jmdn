package reputation

import "testing"

// TestClassifyRound_PrepareDissenterNotAbsent pins the semantics the locked-
// height reputation fix in Sequencer/Consensus.go (#1) relies on.
//
// At a locked height the certificate responses are the COMMITs, which drop
// every member who voted no in (or never reached) the prepare round. If
// reputation is classified against those commit responses, an honest prepare-
// round dissenter has "no response" and is marked Absent — a penalized fault.
// The fix classifies against the prepare-round responses instead, where the
// dissenter is present with agree=false and is scored as correct dissent.
//
// This test shows both: the committee is {p_yes, p_no, p_absent}; p_no
// dissented in the prepare round and did not commit.
func TestClassifyRound_PrepareDissenterNotAbsent(t *testing.T) {
	committee := []string{"p_yes", "p_no", "p_absent"}

	// What the pre-fix code saw: COMMIT responses only (p_no absent from them).
	commitVotes := map[string]bool{"p_yes": true}
	// What the fix feeds in: the prepare-round responses (p_no present as no).
	prepareVotes := map[string]bool{"p_yes": true, "p_no": false}

	// Round finalized (a commit quorum formed on the yes side).
	finalizedPreFix := ClassifyRound(committee, commitVotes, true)
	if finalizedPreFix["p_no"] != Absent {
		t.Fatalf("pre-fix (commit votes): expected p_no Absent, got %s", finalizedPreFix["p_no"])
	}

	finalizedFix := ClassifyRound(committee, prepareVotes, true)
	if got := finalizedFix["p_no"]; got == Absent {
		t.Fatalf("fix (prepare votes): p_no must not be Absent on a finalized round, got %s", got)
	} else if got != MinorityDissent {
		t.Fatalf("fix (prepare votes): p_no should be MinorityDissent on a finalized round, got %s", got)
	}

	// Round did not finalize: the dissenter was correct and must be rewarded,
	// not marked Absent.
	notFinalFix := ClassifyRound(committee, prepareVotes, false)
	if got := notFinalFix["p_no"]; got != RejectNotFinalized {
		t.Fatalf("fix (prepare votes, not finalized): p_no should be RejectNotFinalized, got %s", got)
	}

	// A genuinely silent member is still Absent in both views.
	if finalizedFix["p_absent"] != Absent {
		t.Fatalf("p_absent (no response) must be Absent, got %s", finalizedFix["p_absent"])
	}
}
