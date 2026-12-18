package metrics

// Consensus round timing (AVC paper evaluation, work item W1): how long each
// step of a consensus round takes, so the fixed waits can be measured before
// they are replaced. Every label takes only the fixed values listed here, and
// every series is created at init, so none grows with heights, peers or
// blocks. The per-round detail (height, period, block hash, per-voter and
// per-member times) goes in the sequencer's "round timing" log line instead
// of labels. docs/metrics.md lists them.

import "github.com/prometheus/client_golang/prometheus"

// Round steps, observed by jmdn_consensus_step_seconds. setup is measured from
// the start of the round to the moment the vote trigger starts going out;
// every other step from that moment.
const (
	StepSetup            = "setup"             // round start -> vote trigger starts going out
	StepTriggerSent      = "trigger_sent"      // the trigger send to every voter returned
	StepWaitEnd          = "wait_end"          // the sequencer's fixed wait before collecting results ended
	StepFirstResult      = "first_result"      // first committee result received (outcome ok)
	StepLastResult       = "last_result"       // every committee result read returned (ok, refused, error or timeout)
	StepCommitsCollected = "commits_collected" // locked heights: COMMIT round finished
	StepCertVerified     = "cert_verified"     // certificate / quorum check finished (either result)
	StepApplyStart       = "apply_start"       // local apply of the certified block started
	StepApplyEnd         = "apply_end"         // local apply returned successfully
	StepBroadcastEnd     = "broadcast_end"     // block (or rejection notice) broadcast returned
)

// ConsensusSteps is every step value, in round order.
var ConsensusSteps = []string{
	StepSetup, StepTriggerSent, StepWaitEnd, StepFirstResult, StepLastResult, StepCommitsCollected,
	StepCertVerified, StepApplyStart, StepApplyEnd, StepBroadcastEnd,
}

// Round outcomes and failure reasons, the labels of jmdn_consensus_round_seconds.
const (
	OutcomeCertified = "certified"
	OutcomeFailed    = "failed"

	ReasonNone                   = "none"                     // certified
	ReasonSetupFailed            = "setup_failed"             // round setup (peers, subscriptions) failed before the trigger
	ReasonTriggerFailed          = "trigger_failed"           // the vote trigger could not be sent
	ReasonCollectFailed          = "collect_failed"           // result collection could not run
	ReasonShutdown               = "shutdown"                 // the node shut down during the round
	ReasonNoResults              = "no_results"               // no committee result arrived
	ReasonNoPrepareCertificate   = "no_prepare_certificate"   // locked height: the PREPARE round formed no certificate
	ReasonInvalidSignatures      = "invalid_signatures"       // every result failed signature verification
	ReasonCommitteeSourceInvalid = "committee_source_invalid" // the committee source failed (fail closed)
	ReasonNoQuorum               = "no_quorum"                // valid results below the 2f+1 threshold
	ReasonApplyFailed            = "apply_failed"             // certified, but the local apply failed
)

// ConsensusRoundReasons is every failure reason (ReasonNone goes only with
// OutcomeCertified).
var ConsensusRoundReasons = []string{
	ReasonSetupFailed, ReasonTriggerFailed, ReasonCollectFailed, ReasonShutdown,
	ReasonNoResults, ReasonNoPrepareCertificate, ReasonInvalidSignatures,
	ReasonCommitteeSourceInvalid, ReasonNoQuorum, ReasonApplyFailed,
}

// Committee result outcomes, the label of jmdn_consensus_result_seconds.
const (
	ResultOK      = "ok"      // a result was parsed
	ResultRefused = "refused" // the member answered, but no usable result (refusal, unparsable)
	ResultError   = "error"   // the stream could not be opened, written or read
	ResultTimeout = "timeout" // no answer within the read timeout (45 s)
	// ResultCancelled: the read was cancelled because the results already
	// collected passed the certificate check (consensus.result_quorum_grace).
	ResultCancelled = "cancelled"
)

// ConsensusResultOutcomes is every result outcome.
var ConsensusResultOutcomes = []string{ResultOK, ResultRefused, ResultError, ResultTimeout, ResultCancelled}

// Locking phases and roles, the labels of jmdn_locking_phase_seconds.
const (
	LockingPhasePrepare = "prepare"
	LockingPhaseCommit  = "commit"
	LockingPhaseTimeout = "timeout"
	LockingPhaseBody    = "body"
	LockingPhaseOther   = "other"

	LockingRoleSequencer = "sequencer"
	LockingRoleMember    = "member"
)

// LockingPhases is every phase value.
var LockingPhases = []string{LockingPhasePrepare, LockingPhaseCommit, LockingPhaseTimeout, LockingPhaseBody, LockingPhaseOther}

// LockingPhaseLabel maps a wire phase name to its label, "other" for anything
// unknown, so a peer cannot create series.
func LockingPhaseLabel(phase string) string {
	switch phase {
	case LockingPhasePrepare, LockingPhaseCommit, LockingPhaseTimeout, LockingPhaseBody:
		return phase
	default:
		return LockingPhaseOther
	}
}

// Locking refusal reasons, the reason label of jmdn_locking_refusals_total.
// The ledger's own reasons use locking.Refusal's names (internal/locking);
// the rest are the member's checks before the ledger is asked.
const (
	RefusalConflict          = "conflict"
	RefusalTimedOut          = "timed_out"
	RefusalLocked            = "locked"
	RefusalUnjustified       = "unjustified"
	RefusalHeightCommitted   = "height_committed"
	RefusalLedgerUnavailable = "ledger_unavailable"
	RefusalLockedAbove       = "locked_above_period"
	RefusalPeriodCap         = "period_cap"           // period above MaxPeriodAt
	RefusalNotLocking        = "not_locking_height"   // height not under the locking rule
	RefusalVerifier          = "verifier_unavailable" // no committee verifier for the height
	RefusalBadCertificate    = "bad_certificate"      // TC or PQC missing or failed to verify
	RefusalNoLocalBlock      = "no_local_block"       // commit: no local copy of the proposal
	RefusalProposalMismatch  = "proposal_mismatch"    // commit: PQC does not match the local proposal
	RefusalSignFailed        = "sign_failed"          // signing the answer failed
	RefusalFieldsChanged     = "fields_changed"       // re-proposal changed a consensus field other than the period
	RefusalNoSequencerPin    = "no_sequencer_pin"     // no known sequencer to accept locking requests from
	RefusalNotSequencer      = "not_sequencer"        // the request did not come from the sequencer
	RefusalWrongRule         = "wrong_rule"           // request phase does not match the rule active at its height
	RefusalBadRequest        = "bad_request"          // unknown phase
	RefusalOther             = "other"
)

// LockingRefusalReasons is every reason value.
var LockingRefusalReasons = []string{
	RefusalConflict, RefusalTimedOut, RefusalLocked, RefusalUnjustified,
	RefusalHeightCommitted, RefusalLedgerUnavailable, RefusalLockedAbove,
	RefusalPeriodCap, RefusalNotLocking, RefusalVerifier, RefusalBadCertificate,
	RefusalNoLocalBlock, RefusalProposalMismatch, RefusalSignFailed, RefusalFieldsChanged,
	RefusalNoSequencerPin, RefusalNotSequencer, RefusalWrongRule, RefusalBadRequest,
	RefusalOther,
}

// Period change sources, the via label of jmdn_consensus_period_changes_total.
const (
	PeriodViaTC   = "tc"   // locking rule: moved with a timeout certificate
	PeriodViaHint = "hint" // below the locking height: moved on refusal hints after a failed round
)

// CRDT sync window results, the label of jmdn_crdt_sync_windows_total.
const (
	CRDTWindowComplete       = "complete"        // every committee member had reported when the window closed
	CRDTWindowMembersMissing = "members_missing" // the window closed with members still missing
)

// How a CRDT sync window ended, the label of jmdn_crdt_sync_window_seconds.
const (
	CRDTWindowEndEarly = "early" // the early-exit rule held (consensus.crdt_sync_early_exit)
	CRDTWindowEndCap   = "cap"   // consensus.crdt_sync_max_wait was reached
)

// CRDT re-share message directions, the label of jmdn_crdt_sync_reshares_total.
const (
	CRDTReshareSent     = "sent"     // this member published a re-share
	CRDTReshareReceived = "received" // a re-share from another member was merged
	CRDTReshareDropped  = "dropped"  // a received re-share was dropped (receive queue full)
)

// consensusDurationBuckets are the apply buckets (0.001 s to 120 s): a round's
// steps range from milliseconds to the fixed 15 s, 30 s and 45 s waits.
var consensusDurationBuckets = blockApplyDurationBuckets

// voteCountBuckets cover committees of 4 to 31 and pools up to a few hundred.
var voteCountBuckets = []float64{0, 1, 2, 3, 4, 5, 7, 10, 13, 20, 31, 50, 100, 200, 500}

// ConsensusStepSeconds is the time from the vote trigger to each step of a
// round (setup: from the round start to the trigger). Sequencer only.
var ConsensusStepSeconds = factory.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "jmdn_consensus_step_seconds",
	Help:    "Sequencer: time from the vote trigger going out to each step of a consensus round (step=\"setup\": from the round start to the trigger going out)",
	Buckets: consensusDurationBuckets,
}, []string{"step"})

// ConsensusRoundSeconds is the whole round, from its start to its end
// (certified and applied and broadcast, or given up). Sequencer only.
var ConsensusRoundSeconds = factory.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "jmdn_consensus_round_seconds",
	Help:    "Sequencer: wall time of a consensus round from its start to its end, by outcome and failure reason (reason=\"none\" when certified)",
	Buckets: consensusDurationBuckets,
}, []string{"outcome", "reason"})

// ConsensusVoteArrivalSeconds is the time from the vote trigger until a
// validator's vote is stored in this node's vote set, once per stored vote.
// Observed only on the node that sent the trigger (the sequencer).
var ConsensusVoteArrivalSeconds = factory.NewHistogram(prometheus.HistogramOpts{
	Name:    "jmdn_consensus_vote_arrival_seconds",
	Help:    "Sequencer: time from the vote trigger until a validator's vote is stored in the sequencer's vote set, once per stored vote",
	Buckets: consensusDurationBuckets,
})

// ConsensusVotesAtWaitEnd is the number of distinct validators whose vote the
// sequencer held when its fixed wait ended, once per round.
var ConsensusVotesAtWaitEnd = factory.NewHistogram(prometheus.HistogramOpts{
	Name:    "jmdn_consensus_votes_at_wait_end",
	Help:    "Sequencer: distinct validators whose vote was stored when the fixed wait before result collection ended, once per round",
	Buckets: voteCountBuckets,
})

// ConsensusResultSeconds is the time from asking a committee member for its
// result to the read returning, once per member and round, by outcome.
var ConsensusResultSeconds = factory.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "jmdn_consensus_result_seconds",
	Help:    "Sequencer: time from requesting a committee member's vote result to the read returning, once per member and round, by outcome",
	Buckets: consensusDurationBuckets,
}, []string{"outcome"})

// LockingPhaseSeconds times the locking rule's phases: on the sequencer the
// whole fan-out of one phase to the committee, on a member the handling of
// one request (accepted or refused).
var LockingPhaseSeconds = factory.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "jmdn_locking_phase_seconds",
	Help:    "Locking rule phases: role=\"sequencer\" the fan-out of one phase to the committee, role=\"member\" the handling of one request",
	Buckets: consensusDurationBuckets,
}, []string{"phase", "role"})

// LockingRefusalsTotal counts locking requests a member refused, by phase and reason.
var LockingRefusalsTotal = factory.NewCounterVec(prometheus.CounterOpts{
	Name: "jmdn_locking_refusals_total",
	Help: "Committee member: locking-rule requests refused, by phase and reason",
}, []string{"phase", "reason"})

// ConsensusPeriodChangesTotal counts period changes of a height on the sequencer.
var ConsensusPeriodChangesTotal = factory.NewCounterVec(prometheus.CounterOpts{
	Name: "jmdn_consensus_period_changes_total",
	Help: "Sequencer: a height moved to a later period, via a timeout certificate (via=\"tc\") or refusal hints (via=\"hint\")",
}, []string{"via"})

// CRDTSyncAllReportedSeconds is the time from a committee member opening its
// CRDT sync window until every other member had reported, once per window in
// which all reported.
var CRDTSyncAllReportedSeconds = factory.NewHistogram(prometheus.HistogramOpts{
	Name:    "jmdn_crdt_sync_all_reported_seconds",
	Help:    "Committee member: time from opening the CRDT sync window until every committee member had reported, once per window in which all did",
	Buckets: consensusDurationBuckets,
})

// CRDTSyncWindowsTotal counts CRDT sync windows by whether every member had
// reported when the window closed.
var CRDTSyncWindowsTotal = factory.NewCounterVec(prometheus.CounterOpts{
	Name: "jmdn_crdt_sync_windows_total",
	Help: "Committee member: CRDT sync windows closed, by whether every committee member had reported",
}, []string{"result"})

// CRDTSyncWindowSeconds is how long a committee member's CRDT sync window
// stayed open (from the first share to the close, excluding the final drain),
// by how it ended.
var CRDTSyncWindowSeconds = factory.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "jmdn_crdt_sync_window_seconds",
	Help:    "Committee member: time the CRDT sync window stayed open, by how it ended (end=\"early\" or \"cap\")",
	Buckets: consensusDurationBuckets,
}, []string{"end"})

// CRDTSyncLateVoteSeconds is, on a committee member, the time from opening the
// CRDT sync window for a block to a validator's vote for that block arriving
// at this member directly (not as another member's re-share). Only votes that
// arrive after the window opened are observed: these are the late votes the
// voter wait (consensus.crdt_sync_voter_wait) is sized for.
var CRDTSyncLateVoteSeconds = factory.NewHistogram(prometheus.HistogramOpts{
	Name:    "jmdn_crdt_sync_late_vote_seconds",
	Help:    "Committee member: time from opening the CRDT sync window to a validator's vote arriving directly, for votes that arrive after the window opened",
	Buckets: consensusDurationBuckets,
})

// CRDTSyncResharesTotal counts vote re-share messages
// (consensus.crdt_sync_vote_reshare) by direction.
var CRDTSyncResharesTotal = factory.NewCounterVec(prometheus.CounterOpts{
	Name: "jmdn_crdt_sync_reshares_total",
	Help: "Committee member: CRDT vote re-share messages sent, received (merged) and dropped",
}, []string{"direction"})

func init() {
	for _, e := range []string{CRDTWindowEndEarly, CRDTWindowEndCap} {
		CRDTSyncWindowSeconds.WithLabelValues(e)
	}
	for _, d := range []string{CRDTReshareSent, CRDTReshareReceived, CRDTReshareDropped} {
		CRDTSyncResharesTotal.WithLabelValues(d)
	}
	for _, s := range ConsensusSteps {
		ConsensusStepSeconds.WithLabelValues(s)
	}
	ConsensusRoundSeconds.WithLabelValues(OutcomeCertified, ReasonNone)
	for _, r := range ConsensusRoundReasons {
		ConsensusRoundSeconds.WithLabelValues(OutcomeFailed, r)
	}
	for _, o := range ConsensusResultOutcomes {
		ConsensusResultSeconds.WithLabelValues(o)
	}
	for _, p := range LockingPhases {
		for _, role := range []string{LockingRoleSequencer, LockingRoleMember} {
			LockingPhaseSeconds.WithLabelValues(p, role)
		}
		for _, r := range LockingRefusalReasons {
			LockingRefusalsTotal.WithLabelValues(p, r)
		}
	}
	for _, v := range []string{PeriodViaTC, PeriodViaHint} {
		ConsensusPeriodChangesTotal.WithLabelValues(v)
	}
	for _, r := range []string{CRDTWindowComplete, CRDTWindowMembersMissing} {
		CRDTSyncWindowsTotal.WithLabelValues(r)
	}
}

// W2 vote rules (consensus.vote_rules_v2_from_height): committee member
// decisions under the 2/3-of-pool rule, and validators excluded for YES votes
// on two different blocks at one (height, period).
var (
	VoteDecisionsTotal = factory.NewCounterVec(prometheus.CounterOpts{
		Name: "jmdn_vote_decisions_total",
		Help: "Committee member: block decisions under the 2/3-of-pool vote rule (decision=accept|reject|none)",
	}, []string{"decision"})
	VoteDoubleVotesTotal = factory.NewCounter(prometheus.CounterOpts{
		Name: "jmdn_vote_double_votes_total",
		Help: "Committee member: validators excluded for YES votes on two different blocks at the same height and period",
	})
)

func init() {
	for _, d := range []string{"accept", "reject", "none"} {
		VoteDecisionsTotal.WithLabelValues(d)
	}
}
