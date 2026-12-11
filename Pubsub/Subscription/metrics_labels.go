package Subscription

import "gossipnode/config"

// topicLabel maps a pubsub topic to the value of the "topic" label on the
// jmdn_pubsub_* metrics. It is a fixed enum: any topic not listed is "other",
// so a new or peer-chosen topic name can never mint a series.
func topicLabel(topic string) string {
	switch topic {
	case config.PubSub_ConsensusChannel:
		return "consensus"
	case config.PubSub_L1CommitChannel:
		return "l1_commit"
	case config.Pubsub_CRDTSync:
		return "crdt_sync"
	case config.PubSub_BlockPropagation:
		return "block_propagation"
	default:
		return "other"
	}
}
