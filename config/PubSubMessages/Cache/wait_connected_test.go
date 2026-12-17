package Cache

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

type fakeConn struct{ connectAfter, calls atomic.Int32 }

func (f *fakeConn) Connectedness(peer.ID) network.Connectedness {
	if f.calls.Add(1) > f.connectAfter.Load() {
		return network.Connected
	}
	return network.NotConnected
}

// W3: the poll ends as soon as every peer is connected, and never waits past
// the old fixed 500 ms.
func TestWaitConnected(t *testing.T) {
	fast := &fakeConn{}
	start := time.Now()
	waitConnected(fast, map[peer.ID]bool{"a": true, "b": true}, 500*time.Millisecond, 5*time.Millisecond)
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Fatalf("already connected: waited %v", took)
	}

	never := &fakeConn{}
	never.connectAfter.Store(1 << 30)
	start = time.Now()
	waitConnected(never, map[peer.ID]bool{"a": true}, 50*time.Millisecond, 5*time.Millisecond)
	if took := time.Since(start); took < 50*time.Millisecond || took > 400*time.Millisecond {
		t.Fatalf("never connected: waited %v, want about the 50ms bound", took)
	}
	if reuseRoundSetup() {
		t.Fatal("reuse_round_setup must be off by default")
	}
}
