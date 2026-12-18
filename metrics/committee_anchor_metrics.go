package metrics

import "github.com/prometheus/client_golang/prometheus"

// One snapshot per anchor (W2 A6) leaves the sequencer two residual choices;
// both are counted so they can be alerted on. docs/metrics.md.
var (
	// CommitteeAnchorRecarriedTotal counts anchor blocks, from the vote-rules
	// or locking height, that re-carried the previous anchor's snapshot instead of the
	// snapshot of their own hour (allowed when the seed node is down).
	CommitteeAnchorRecarriedTotal = factory.NewCounter(prometheus.CounterOpts{
		Name: "jmdn_committee_anchor_recarried_total",
		Help: "Anchor blocks (from the vote-rules or locking height) that re-carried the previous committee snapshot instead of their own hour's",
	})
	// CommitteeAnchorHourEdgeTotal counts anchor blocks, from the vote-rules
	// or locking height, whose timestamp lies within the allowed future drift after an
	// hour boundary, so the sequencer could have chosen the hour (and with it
	// the snapshot) by its choice of timestamp.
	CommitteeAnchorHourEdgeTotal = factory.NewCounter(prometheus.CounterOpts{
		Name: "jmdn_committee_anchor_hour_edge_total",
		Help: "Anchor blocks (from the vote-rules or locking height) whose timestamp is within the allowed future drift after an hour boundary",
	})
)
