package nodeboot

import (
	"os"
	"testing"

	"gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	"gossipnode/AVC/BuddyNodes/MessagePassing/Structs"
	"gossipnode/Security"
	"gossipnode/config/settings"
	"gossipnode/internal/reputation"
	"gossipnode/messaging"
	"gossipnode/seednode"
)

// initFlags holds each package-level flag as package init left it, before any
// test in this package (several set them) runs.
var initFlags = map[string]bool{
	"JMDN_COMMITTEE_SNAPSHOT_ANCHOR":   messaging.CommitteeSnapshotAnchorEnabled,
	"JMDN_COMMITTEE_V2":                messaging.CommitteeV2Enabled,
	"JMDN_REJECT_LEGACY_VOTES":         messaging.RejectLegacyVotes,
	"JMDN_ENFORCE_COMMITTEE_REGISTRY":  messaging.EnforceCommitteeRegistry,
	"JMDN_ENFORCE_BLOCK_LINKAGE":       messaging.EnforceBlockLinkage,
	"JMDN_ENFORCE_BODY_BINDING":        messaging.EnforceBodyBinding,
	"JMDN_AVC_AGG_CERT":                messaging.AggCertEnabled,
	"JMDN_ENFORCE_SLOT_RECOVERY_GATE":  messaging.EnforceSlotRecoveryGate,
	"JMDN_EMIT_BLOCK_BOUND_VOTES":      BLS_Signer.EmitBlockBoundVotes,
	"JMDN_VALIDATOR_VOTER_SET":         Structs.ValidatorVoterSetEnabled,
	"JMDN_VALIDATOR_VOTE_INGEST":       Structs.ValidatorVoteIngestEnabled,
	"JMDN_EMIT_COMMITTEE_BLS":          seednode.EmitCommitteeBLS,
	"JMDN_ALLOW_NEW_RECEIVER_ACCOUNTS": Security.AllowNewReceiverAccounts,
	"JMDN_BLOCK_GOSSIP":                messaging.EnableBlockGossip,
	"JMDN_TRUST_SEQUENCER_CERT":        messaging.TrustSequencerCertificate,
	"JMDN_FINALIZE_CERT_ONLY":          messaging.FinalizeCertOnly,
	"JMDN_REPUTATION_OBSERVE":          reputation.Enabled,
}

// With its JMDN_* env var unset, each package-level flag starts at the same
// value as settings.DefaultConfig(), so code that runs without
// ApplyConsensusFlags (tooling, tests) sees the shipped default. The two
// exceptions keep the off value of their legacy env parser and are switched
// on from the YAML by ApplyConsensusFlags (TestConsensusFlags_DefaultsMatchLegacyEnvDefaults).
func TestPackageFlagDefaultsMatchSettings(t *testing.T) {
	d := settings.DefaultConfig()
	f := d.Consensus.Flags
	want := map[string]bool{
		"JMDN_COMMITTEE_SNAPSHOT_ANCHOR":   f.CommitteeSnapshotAnchor,
		"JMDN_COMMITTEE_V2":                f.CommitteeV2,
		"JMDN_REJECT_LEGACY_VOTES":         f.RejectLegacyVotes,
		"JMDN_ENFORCE_COMMITTEE_REGISTRY":  f.EnforceCommitteeRegistry,
		"JMDN_ENFORCE_BLOCK_LINKAGE":       f.EnforceBlockLinkage,
		"JMDN_ENFORCE_BODY_BINDING":        f.EnforceBodyBinding,
		"JMDN_AVC_AGG_CERT":                f.AggCert,
		"JMDN_ENFORCE_SLOT_RECOVERY_GATE":  f.EnforceSlotRecoveryGate,
		"JMDN_EMIT_BLOCK_BOUND_VOTES":      f.EmitBlockBoundVotes,
		"JMDN_VALIDATOR_VOTER_SET":         f.ValidatorVoterSet,
		"JMDN_VALIDATOR_VOTE_INGEST":       f.ValidatorVoteIngest,
		"JMDN_EMIT_COMMITTEE_BLS":          f.EmitCommitteeBLS,
		"JMDN_ALLOW_NEW_RECEIVER_ACCOUNTS": f.AllowNewReceiverAccounts,
		"JMDN_BLOCK_GOSSIP":                f.BlockGossip,
		"JMDN_TRUST_SEQUENCER_CERT":        f.TrustSequencerCertificate,
		"JMDN_FINALIZE_CERT_ONLY":          f.FinalizeCertOnly,
		"JMDN_REPUTATION_OBSERVE":          d.Reputation.Observe,
	}
	exempt := map[string]bool{"JMDN_COMMITTEE_V2": true, "JMDN_AVC_AGG_CERT": true}
	for env, w := range want {
		got, ok := initFlags[env]
		if !ok {
			t.Fatalf("%s: no init value recorded", env)
		}
		if _, set := os.LookupEnv(env); set {
			continue
		}
		if exempt[env] {
			if got == w {
				t.Errorf("%s: package default now equals the settings default (%v); drop it from the exemptions", env, w)
			}
			continue
		}
		if got != w {
			t.Errorf("%s: package default %v, settings default %v", env, got, w)
		}
	}
}
