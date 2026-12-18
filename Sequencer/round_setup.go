package Sequencer

// Round setup reuse (AVC paper W3; "consensus under 5 s" design doc-W1). One
// local switch, consensus.reuse_round_setup, off by default: with it off the
// setup runs exactly as before.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gossipnode/Sequencer/common"
	"gossipnode/config/GRO"
	"gossipnode/config/settings"
	"gossipnode/seednode"

	"github.com/JupiterMetaLabs/ion"
	"github.com/libp2p/go-libp2p/core/peer"
)

// reuseRoundSetup is consensus.reuse_round_setup (off when settings are not
// loaded).
func reuseRoundSetup() bool {
	return settings.IsLoaded() && settings.Get().Consensus.ReuseRoundSetup
}

// waitForCount returns once count() reaches want, or after max, checking
// every step. It replaces a fixed sleep that waited for late responses.
func waitForCount(count func() int, want int, max, step time.Duration) {
	deadline := time.Now().Add(max)
	for count() < want && time.Now().Before(deadline) {
		time.Sleep(step)
	}
}

// logBuddyHeadsInBackground fetches the committee's latest block heights from
// the seed node (signed ListBuddy) and logs them, off the round's critical
// path. Best-effort, as the inline fetch it replaces: on any error it logs
// and returns.
func logBuddyHeadsInBackground(mainPeers []peer.ID) {
	peers := append([]peer.ID(nil), mainPeers...)
	fn := func(ctx context.Context) error {
		sc, err := seednode.NewClient(settings.Get().Network.SeedNode)
		if err != nil {
			logger().Info(ctx, "buddy head enrichment skipped: seed client init failed (best-effort)",
				ion.String("error", err.Error()),
				ion.String("function", "Consensus.logBuddyHeadsInBackground"))
			return nil
		}
		defer func() { _ = sc.Close() }()
		headCtx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
		defer cancel()
		heads, herr := sc.ListBuddyHeads(headCtx)
		if herr != nil {
			logger().Info(ctx, "buddy head enrichment failed (best-effort)",
				ion.String("error", herr.Error()),
				ion.String("function", "Consensus.logBuddyHeadsInBackground"))
			return nil
		}
		lines := make([]string, 0, len(peers))
		for _, p := range peers {
			if h, ok := heads[p.String()]; ok {
				lines = append(lines, fmt.Sprintf("%s:%d", p.String(), h))
			} else {
				lines = append(lines, p.String()+":?")
			}
		}
		logger().Info(ctx, "Committee latest blocks (fetched in the background)",
			ion.String("heads", strings.Join(lines, ",")),
			ion.String("function", "Consensus.logBuddyHeadsInBackground"))
		return nil
	}
	if err := goOnConsensusGRO(fn); err != nil {
		logger().Info(context.Background(), "buddy head enrichment skipped: could not start background fetch",
			ion.String("error", err.Error()),
			ion.String("function", "Consensus.logBuddyHeadsInBackground"))
	}
}

// goOnConsensusGRO runs fn on the sequencer's local GRO, so shutdown waits
// for it.
func goOnConsensusGRO(fn func(context.Context) error) error {
	if common.LocalGRO == nil {
		g, err := common.InitializeGRO(GRO.SequencerConsensusLocal)
		if err != nil {
			return err
		}
		common.LocalGRO = g
	}
	return common.LocalGRO.Go(GRO.SequencerConsensusThread, fn)
}
