package settings

import (
	"testing"
	"time"

	"github.com/spf13/viper"
)

// W3: the round-timing settings in jmdn_default.yaml parse (durations such
// as "300ms") to exactly the code defaults, and those defaults are today's
// behaviour except the cap: a 15 s wait, no early stop, both member switches off, and a 20 s cap (was 30 s).
func TestRoundTimingSettings_YAMLMatchesDefaults(t *testing.T) {
	d := DefaultConfig().Consensus
	want := map[string]time.Duration{
		"vote_collection_wait":     15 * time.Second,
		"result_quorum_grace":      0,
		"crdt_sync_max_wait":       20 * time.Second,
		"crdt_sync_final_exchange": time.Second,
		"crdt_sync_voter_wait":     20 * time.Second,
		"crdt_sync_grace":          300 * time.Millisecond,
	}
	got := map[string]time.Duration{
		"vote_collection_wait":     d.VoteCollectionWait,
		"result_quorum_grace":      d.ResultQuorumGrace,
		"crdt_sync_max_wait":       d.CRDTSyncMaxWait,
		"crdt_sync_final_exchange": d.CRDTSyncFinalExchange,
		"crdt_sync_voter_wait":     d.CRDTSyncVoterWait,
		"crdt_sync_grace":          d.CRDTSyncGrace,
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("default %s = %v, want %v (today's behaviour)", k, got[k], w)
		}
	}
	if !d.VoteCollectionEarly {
		t.Error("vote_collection_early must default on")
	}
	if d.CRDTSyncVoteReshare || d.CRDTSyncEarlyExit {
		t.Error("member switches must default to off")
	}

	v := viper.New()
	v.SetConfigFile(repoFile(t, "jmdn_default.yaml"))
	if err := v.ReadInConfig(); err != nil {
		t.Fatal(err)
	}
	var cfg NodeConfig
	if err := v.Unmarshal(&cfg); err != nil {
		t.Fatal(err)
	}
	c := cfg.Consensus
	if c.VoteCollectionWait != d.VoteCollectionWait || c.ResultQuorumGrace != d.ResultQuorumGrace ||
		c.CRDTSyncMaxWait != d.CRDTSyncMaxWait || c.CRDTSyncFinalExchange != d.CRDTSyncFinalExchange ||
		c.CRDTSyncVoterWait != d.CRDTSyncVoterWait || c.CRDTSyncGrace != d.CRDTSyncGrace ||
		c.CRDTSyncVoteReshare != d.CRDTSyncVoteReshare || c.CRDTSyncEarlyExit != d.CRDTSyncEarlyExit ||
		c.VoteCollectionEarly != d.VoteCollectionEarly {
		t.Fatalf("jmdn_default.yaml does not match the defaults:\nyaml     %+v\ndefaults %+v", c, d)
	}
}
