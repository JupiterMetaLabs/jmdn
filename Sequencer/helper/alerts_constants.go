package helper

const (
	Alert_Consensus_InsufficientPeers                      = "Consensus Insufficient Peers"
	Alert_Consensus_FailedToPopulatePeerList               = "Failed to Populate Peer List"
	Alert_Consensus_BuiltFinalBuddiesList                  = "Built Final Buddies List"
	Alert_Consensus_FailedToSetZKBlockData                 = "Failed to Set ZK Block Data"
	Alert_Consensus_FailedToValidateConsensusConfiguration = "Failed to Validate Consensus Configuration"
	Alert_Consensus_FailedToSetGossipnode                  = "Failed to Set Gossipnode"
	Alert_Consensus_FailedToCreatePubsubChannel            = "Failed to Create Pubsub Channel"
	Alert_Consensus_FailedToRequestSubscriptionPermission  = "Failed to Request Subscription Permission"
	Alert_Consensus_ZKBlockDataNotSet                      = "Failed: ZK Block Data Not Set"
	Alert_Consensus_FailedToBroadcastVoteTrigger           = "Failed to Broadcast Vote Trigger"
	//
	Alert_BFT_Consensus_NoBLSResultsCollected = "BFT Consensus No BLS Results Collected"
	Alert_BFT_Consensus_Reached               = "BFT Consensus Reached"
	Alert_BFT_Consensus_Failed                = "BFT Consensus Failed"
	//
	Alert_Consensus_ProcessBlockFailed_ZKBlockDataNotSet           = "Process Block Failed: ZKBlockData not initialized"
	Alert_Consensus_ProcessBlockFailed_FailedToProcessBlockLocally = "Process Block Failed: Failed to process block locally"
	Alert_Consensus_ProcessBlockSuccess_BlockProcessedLocally      = "Process Block Success: Block processed locally"
	Alert_Consensus_ProcessBlockFailed_ConsensusNotReached         = "Process Block Failed: Consensus not reached"
	// Consensus-not-reached is a valid BFT outcome; this alert name reflects that it's not an error
	Alert_Consensus_BlockRejectedByConsensus = "Consensus: Block rejected by vote quorum"
	// Security alerts: raised during vote aggregation when a
	// committee response is either a legacy (unbound) vote or signed by a key that
	// is not in the authorized committee registry. Both include the offending
	// peer ID in the alert labels/description.
	Alert_Consensus_LegacyVoteReceived  = "SECURITY: Legacy (unbound) BLS vote received"
	Alert_Consensus_UnauthorizedVoteKey = "SECURITY: Vote from unauthorized committee key"
	// Raised when a locked height has a timeout certificate but its period
	// cannot advance (period cap reached, or already ahead): the height can no
	// longer commit and would otherwise stall silently.
	Alert_Consensus_LockedHeightStalled = "Consensus: Locked height stalled (period cap)"
)
