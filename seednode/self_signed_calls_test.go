package seednode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"testing"
	"time"

	"gossipnode/seednode/committee"

	ic "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"google.golang.org/grpc/metadata"
)

func newIdentity(t *testing.T) (ic.PrivKey, string) {
	t.Helper()
	priv, pub, err := ic.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := peer.IDFromPublicKey(pub)
	return priv, pid.String()
}

// verifyOutgoing checks ctx carries a valid signature for method by signer.
func verifyOutgoing(t *testing.T, ctx context.Context, signer, method string) bool {
	t.Helper()
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok || len(md.Get(committee.SeqAuthSignatureHeader)) == 0 {
		return false
	}
	ts, _ := strconv.ParseInt(md.Get(committee.SeqAuthTimestampHeader)[0], 10, 64)
	pid, _ := peer.Decode(signer)
	pub, _ := pid.ExtractPublicKey()
	raw, err := hex.DecodeString(md.Get(committee.SeqAuthSignatureHeader)[0])
	if err != nil {
		return false
	}
	okSig, err := pub.Verify(committee.SequencerAuthChallenge(method, signer, ts), raw)
	return err == nil && okSig && time.Since(time.Unix(ts, 0)) < time.Minute
}

func TestSelfSignedContext(t *testing.T) {
	t.Cleanup(func() { SetSelfSignKey(nil) })
	priv, pid := newIdentity(t)
	_, other := newIdentity(t)

	if verifyOutgoing(t, selfSignedContext(context.Background(), pid, "ReportBlockState:x"), pid, "ReportBlockState:x") {
		t.Fatal("no key registered: the call goes unsigned")
	}
	SetSelfSignKey(priv)
	if !verifyOutgoing(t, selfSignedContext(context.Background(), pid, "ReportBlockState:x"), pid, "ReportBlockState:x") {
		t.Fatal("the report must be signed by this node's key")
	}
	if verifyOutgoing(t, selfSignedContext(context.Background(), other, "ReportBlockState:x"), other, "ReportBlockState:x") {
		t.Fatal("a report for another peer ID must not be signed")
	}
}

func TestSequencerSignedContext(t *testing.T) {
	t.Cleanup(func() { SetSequencerSignKey(nil) })
	priv, pid := newIdentity(t)
	if verifyOutgoing(t, sequencerSignedContext(context.Background(), updateBuddyAuthMethod), pid, updateBuddyAuthMethod) {
		t.Fatal("no sequencer key: unsigned")
	}
	SetSequencerSignKey(priv)
	for _, m := range []string{updateBuddyAuthMethod, removeAllBuddiesAuthMethod} {
		if !verifyOutgoing(t, sequencerSignedContext(context.Background(), m), pid, m) {
			t.Fatalf("%s must be signed by the sequencer key", m)
		}
	}
}

// Golden value shared with the seed (pkg/peer/peer_request_auth_test.go).
func TestBlockStateAuthMethodGolden(t *testing.T) {
	const want = "ReportBlockState:e7ad78cb40a51ba5483cfb42d568dd832c5829bc734ec160d0b14f84bce0f23b"
	if got := BlockStateAuthMethod(12345, []byte{0xaa, 0xbb}, 1700000000); got != want {
		t.Fatalf("BlockStateAuthMethod = %s, want %s (must match the seed)", got, want)
	}
}
