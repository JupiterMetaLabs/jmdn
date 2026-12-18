package metrics

import "github.com/prometheus/client_golang/prometheus"

// CommitteeSeats is the committee size of the round the sequencer is running
// (W2 growing committee): max_validators in a normal round, more after failed
// periods once consensus.committee_growth_from_height is reached. Set by the
// sequencer at the start of each round; 0 on other nodes. docs/metrics.md.
var CommitteeSeats = factory.NewGauge(prometheus.GaugeOpts{
	Name: "jmdn_committee_seats",
	Help: "Committee size of the sequencer's current round (W2 growing committee); 0 on nodes that are not the sequencer",
})
