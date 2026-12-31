package Service

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"
)

// eth_sendRawTransaction accepts RLP/typed-envelope transactions only; a
// JSON-encoded transaction is rejected before any validation runs.
func TestSendRawTx_RejectsJSONPayload(t *testing.T) {
	s := &ServiceImpl{}
	raw := "0x" + hex.EncodeToString([]byte(`{"hash":"0x01"}`))
	_, err := s.SendRawTx(context.Background(), raw)
	if err == nil || !strings.Contains(err.Error(), "RLP") {
		t.Fatalf("want an RLP parse error, got %v", err)
	}
}

// Bytes that are not a signed transaction keep their client-facing texts; the
// refusal is logged once at WARN (logRawTxRejected), not at ERROR.
func TestSendRawTx_MalformedInputTextsUnchanged(t *testing.T) {
	s := &ServiceImpl{}
	_, err := s.SendRawTx(context.Background(), "0xzz")
	if err == nil || !strings.HasPrefix(err.Error(), "failed to decode hex string: ") {
		t.Fatalf("hex: %v", err)
	}
	_, err = s.SendRawTx(context.Background(), "0x01")
	if err == nil || !strings.HasPrefix(err.Error(), "failed to parse RLP transaction: ") {
		t.Fatalf("rlp: %v", err)
	}
}
