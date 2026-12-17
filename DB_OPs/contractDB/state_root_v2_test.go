package contractDB

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"gossipnode/consensushash"
)

// Fingerprint v2 (LtHash) contract fold: a live contract contributes its meta
// leaf and one leaf per non-empty slot; zeroed slots and tombstoned contracts
// (with all their slots) contribute nothing, as in v1.
func TestFoldAllContractsV2_MatchesLeafSet(t *testing.T) {
	s := newTestStore(t)
	live := common.HexToAddress("0x00000000000000000000000000000000000000aa")
	dead := common.HexToAddress("0x00000000000000000000000000000000000000bb")
	code := []byte{0x60, 0x00}

	if err := s.PutDerived(kvKeyCode(live), code); err != nil {
		t.Fatal(err)
	}
	if err := s.PutDerived(kvKeyNonce(live), []byte("3")); err != nil {
		t.Fatal(err)
	}
	putSlot(t, s, live, common.HexToHash("0x01"), common.HexToHash("0x11"))
	putSlot(t, s, live, common.HexToHash("0x02"), common.HexToHash("0x22"))
	if err := s.PutDerived(kvKeyStorage(live, common.HexToHash("0x03")), []byte{}); err != nil { // zeroed slot
		t.Fatal(err)
	}
	if err := s.PutDerived(kvKeyCode(dead), []byte{}); err != nil { // tombstoned contract
		t.Fatal(err)
	}
	putSlot(t, s, dead, common.HexToHash("0x01"), common.HexToHash("0x99"))

	var got consensushash.LtHash
	if err := FoldAllContractsV2(s, &got); err != nil {
		t.Fatal(err)
	}

	var want consensushash.LtHash
	want.Add(consensushash.ContractMetaLeafBytes(consensushash.ContractMetaLeaf{Address: live.Hex(), Nonce: 3, CodeHash: crypto.Keccak256Hash(code)}))
	want.Add(consensushash.StorageSlotLeafBytes(live.Hex(), common.HexToHash("0x01"), common.HexToHash("0x11")))
	want.Add(consensushash.StorageSlotLeafBytes(live.Hex(), common.HexToHash("0x02"), common.HexToHash("0x22")))
	if got.Sum() != want.Sum() {
		t.Fatal("v2 contract fold does not match the expected leaf set")
	}
}
