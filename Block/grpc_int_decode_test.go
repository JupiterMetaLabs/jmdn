package Block

import (
	"math/big"
	"testing"

	pb "gossipnode/Block/proto"
)

// Protobuf integer fields are big-endian bytes. Values whose bytes are also
// printable ASCII must decode as integers, not as text.
func TestNewIntFromBytes_BigEndianOnly(t *testing.T) {
	for _, v := range []int64{0, 1, 48, 100, 0x2d31, 0x3130, 0x7e7e7e, 1_000_000_000_000_000_000} {
		b := big.NewInt(v).Bytes()
		if got := newIntFromBytes(b); got.Int64() != v {
			t.Fatalf("%d (bytes %x): decoded %s", v, b, got)
		}
	}
	if got := newIntFromBytes(nil); got == nil || got.Sign() != 0 {
		t.Fatalf("empty: %v, want 0", got)
	}
}

// A zero-value transaction (empty Value bytes) gets a zero Value, never nil.
func TestConvertProtoToTransaction_ZeroValueNotNil(t *testing.T) {
	tx, err := convertProtoToTransaction(&pb.Transaction{From: make([]byte, 20)})
	if err != nil {
		t.Fatal(err)
	}
	if tx.Value == nil || tx.Value.Sign() != 0 {
		t.Fatalf("Value = %v, want 0", tx.Value)
	}
	if tx.To != nil {
		t.Fatalf("To = %v, want nil (contract creation)", tx.To)
	}
}
