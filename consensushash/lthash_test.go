package consensushash

import (
	"bytes"
	"math/rand"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func v2acct(addr, bal string, n uint64) []byte {
	return AccountLeafBytes(AccountLeaf{Address: addr, Balance: bal, TxNonce: n, TxCountSent: n})
}

// The empty set, and a set emptied again, have the same fingerprint.
func TestLtHash_EmptyAndAddRemove(t *testing.T) {
	var empty, a LtHash
	a.Add(v2acct("0xaa", "1", 1))
	if a.Sum() == empty.Sum() {
		t.Fatal("adding a leaf must change the fingerprint")
	}
	a.Remove(v2acct("0xaa", "1", 1))
	if a.Sum() != empty.Sum() {
		t.Fatal("add then remove must give the empty set")
	}
}

// Order does not matter: the same set in any order gives the same value.
func TestLtHash_OrderIndependent(t *testing.T) {
	leaves := [][]byte{v2acct("0x01", "5", 1), v2acct("0x02", "7", 2), StorageSlotLeafBytes("0x03", common.HexToHash("0x1"), common.HexToHash("0x2"))}
	var a, b LtHash
	for _, l := range leaves {
		a.Add(l)
	}
	for i := len(leaves) - 1; i >= 0; i-- {
		b.Add(leaves[i])
	}
	if a.Sum() != b.Sum() {
		t.Fatal("order changed the fingerprint")
	}
}

// Property test (design doc-W5): after a random sequence of creates, updates
// and deletes applied incrementally, the accumulator equals a full rebuild
// from the final state.
func TestLtHash_IncrementalEqualsFullRebuild(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	state := map[string][]byte{} // key -> current leaf
	var inc LtHash
	for step := 0; step < 3000; step++ {
		key := []byte{byte(r.Intn(64))}
		addr := common.BytesToAddress(key).Hex()
		old := state[string(key)]
		var next []byte
		switch r.Intn(3) {
		case 0: // delete
			next = nil
		default: // create or update
			next = v2acct(addr, string(rune('0'+r.Intn(10))), uint64(r.Intn(5)))
		}
		inc.Update(old, next)
		if next == nil {
			delete(state, string(key))
		} else {
			state[string(key)] = next
		}
	}
	var full LtHash
	for _, l := range state {
		full.Add(l)
	}
	if inc.Sum() != full.Sum() {
		t.Fatal("incremental accumulator differs from the full rebuild")
	}
}

// A slot written then zeroed equals never written (a zeroed slot has no leaf).
func TestLtHash_ZeroedSlotIsAbsent(t *testing.T) {
	var a, never LtHash
	leaf := StorageSlotLeafBytes("0xc0", common.HexToHash("0x1"), common.HexToHash("0x99"))
	a.Update(nil, leaf) // write
	a.Update(leaf, nil) // zero it
	if a.Sum() != never.Sum() {
		t.Fatal("write then zero must equal never written")
	}
}

// A contract deployed with storage, then deleted (meta and every slot
// removed), equals never deployed.
func TestLtHash_DeletedContractIsAbsent(t *testing.T) {
	var a, never LtHash
	meta := ContractMetaLeafBytes(ContractMetaLeaf{Address: "0xC0", Nonce: 1, CodeHash: common.HexToHash("0xc0de")})
	slots := [][]byte{
		StorageSlotLeafBytes("0xc0", common.HexToHash("0x1"), common.HexToHash("0x5")),
		StorageSlotLeafBytes("0xc0", common.HexToHash("0x2"), common.HexToHash("0x6")),
	}
	a.Add(meta)
	for _, s := range slots {
		a.Add(s)
	}
	a.Remove(meta)
	for _, s := range slots {
		a.Remove(s)
	}
	if a.Sum() != never.Sum() {
		t.Fatal("deploy then delete must equal never deployed")
	}
}

// v2 account leaves are byte for byte v1's account records; addresses are
// case-insensitive; the encoding round-trips.
func TestLtHash_LeafEncodingAndRoundTrip(t *testing.T) {
	if !bytes.Equal(v2acct("0xABcd", "", 3), v2acct("0xabcd", "0", 3)) {
		t.Fatal("address case or empty balance changed the leaf")
	}
	var a LtHash
	a.Add(v2acct("0x01", "1", 1))
	b, err := LtHashFromBytes(a.Bytes())
	if err != nil || b.Sum() != a.Sum() {
		t.Fatalf("round trip: %v", err)
	}
	if _, err := LtHashFromBytes(make([]byte, 10)); err == nil {
		t.Fatal("a short encoding must be rejected")
	}
}

func BenchmarkLtHashAdd(b *testing.B) {
	var a LtHash
	leaf := v2acct("0x0123456789abcdef0123456789abcdef01234567", "1000000000000000000", 42)
	for i := 0; i < b.N; i++ {
		a.Add(leaf)
	}
}
