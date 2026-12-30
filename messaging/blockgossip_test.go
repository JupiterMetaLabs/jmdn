package messaging

import (
	"errors"
	"testing"

	"gossipnode/config"
)

// The gossip publisher is injected (SetBlockGossipPublish) and gated by
// EnableBlockGossip. PublishBlockGossip reports whether the mesh got the block.
func TestPublishBlockGossip_Injection(t *testing.T) {
	origFn := blockGossipPublish
	origEnabled := EnableBlockGossip
	t.Cleanup(func() { blockGossipPublish = origFn; EnableBlockGossip = origEnabled })

	var calls int
	var last config.BlockMessage
	SetBlockGossipPublish(func(m config.BlockMessage) error { calls++; last = m; return nil })

	// Enabled + wired → publisher called with the message, reported as published.
	EnableBlockGossip = true
	if !PublishBlockGossip(config.BlockMessage{ID: "abc", Type: "zkblock"}) {
		t.Fatal("a successful publish must report true")
	}
	if calls != 1 || last.ID != "abc" {
		t.Fatalf("expected publisher called once with ID=abc, got calls=%d id=%q", calls, last.ID)
	}

	// Disabled → no publish, reported as not published.
	EnableBlockGossip = false
	if PublishBlockGossip(config.BlockMessage{ID: "def"}) || calls != 1 {
		t.Fatalf("disabled gossip must not publish or report true, calls=%d", calls)
	}

	// Enabled, publish fails → reported as not published.
	EnableBlockGossip = true
	SetBlockGossipPublish(func(config.BlockMessage) error { return errors.New("mesh down") })
	if PublishBlockGossip(config.BlockMessage{ID: "err"}) {
		t.Fatal("a failed publish must report false")
	}

	// Enabled but no publisher wired → no panic, reported as not published.
	SetBlockGossipPublish(nil)
	if PublishBlockGossip(config.BlockMessage{ID: "ghi"}) {
		t.Fatal("an unwired publisher must report false")
	}
}
