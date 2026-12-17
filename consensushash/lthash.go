// State fingerprint v2: an order-independent lattice hash (LtHash) over the
// same state the v1 fingerprint covers ("consensus under 5 s" design doc-W5).
//
// WHY: v1 (state_fingerprint.go) is one ORDERED keccak stream over every
// account and every contract, so every block must re-read and re-hash the
// whole state (~4.5 M accounts on mainnet; 16-90 s per block on validators).
// An ordered stream cannot be updated incrementally. v2 is a homomorphic
// multiset hash: the fingerprint is the lane-wise sum of one hash per leaf
// (account, contract meta, storage slot). Adding a leaf adds its hash,
// removing subtracts it, updating subtracts the old and adds the new, so a
// block only touches the leaves it changed.
//
// Parameters (design doc-W5 rev 2): 2,048 lanes of 32 bits (8 KiB
// accumulator), addition mod 2^32 per lane; each leaf expanded with
// SHAKE256("jmdn/state-fingerprint/v2" ‖ leaf) to 8,192 bytes, read as 2,048
// little-endian uint32 lanes. The published value is keccak256 of the
// accumulator bytes. A single 256-bit modular sum would be open to
// generalized-birthday attacks on partly attacker-chosen leaves; the wide
// lattice is what makes the sum safe. The design asks a cryptographer to
// confirm these parameters before activation.
//
// Leaves use exactly v1's per-record framing (tag byte, 8-byte big-endian
// length prefixes, fixed-width integers and hashes), so a v1 record and the
// matching v2 leaf describe the same fields in the same encoding. The one
// difference: v1 folds a contract's storage into one storage root per
// contract; v2 makes every non-empty storage slot its own leaf, so a storage
// write updates one leaf instead of rescanning the contract.
package consensushash

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"golang.org/x/crypto/sha3"
)

// StateFingerprintV2Domain is the domain tag of every v2 leaf expansion.
const StateFingerprintV2Domain = "jmdn/state-fingerprint/v2"

const (
	// LtHashLanes is the number of 32-bit lanes of the accumulator.
	LtHashLanes = 2048
	// LtHashBytes is the accumulator's encoded size (8 KiB).
	LtHashBytes = LtHashLanes * 4

	storageSlotRecordTag byte = 0x03
)

// LtHash is the v2 accumulator. The zero value is the hash of the empty set.
type LtHash [LtHashLanes]uint32

// expand returns the 2,048 lanes of one leaf's hash.
func expand(leaf []byte) *LtHash {
	sh := sha3.NewShake256()
	_, _ = sh.Write([]byte(StateFingerprintV2Domain))
	_, _ = sh.Write(leaf)
	var buf [LtHashBytes]byte
	_, _ = sh.Read(buf[:])
	var out LtHash
	for i := range out {
		out[i] = binary.LittleEndian.Uint32(buf[4*i:])
	}
	return &out
}

// Add adds one leaf to the set.
func (a *LtHash) Add(leaf []byte) {
	e := expand(leaf)
	for i := range a {
		a[i] += e[i]
	}
}

// Remove removes one leaf from the set. Removing a leaf that was never added
// leaves the accumulator matching no real state; callers remove only the old
// value of a leaf they hold.
func (a *LtHash) Remove(leaf []byte) {
	e := expand(leaf)
	for i := range a {
		a[i] -= e[i]
	}
}

// Update replaces leaf old with leaf new. A nil old adds new only; a nil new
// removes old only (absent leaves are passed as nil).
func (a *LtHash) Update(old, new []byte) {
	if old != nil && new != nil && string(old) == string(new) {
		return
	}
	if old != nil {
		a.Remove(old)
	}
	if new != nil {
		a.Add(new)
	}
}

// Combine adds every leaf of b to a (lane-wise sum).
func (a *LtHash) Combine(b *LtHash) {
	for i := range a {
		a[i] += b[i]
	}
}

// Bytes returns the accumulator's 8 KiB little-endian encoding.
func (a *LtHash) Bytes() []byte {
	out := make([]byte, LtHashBytes)
	for i, v := range a {
		binary.LittleEndian.PutUint32(out[4*i:], v)
	}
	return out
}

// LtHashFromBytes decodes an accumulator from its 8 KiB encoding.
func LtHashFromBytes(b []byte) (*LtHash, error) {
	if len(b) != LtHashBytes {
		return nil, errors.New("lthash: encoding must be exactly 8192 bytes")
	}
	var a LtHash
	for i := range a {
		a[i] = binary.LittleEndian.Uint32(b[4*i:])
	}
	return &a, nil
}

// Sum is the published v2 fingerprint: keccak256 of the accumulator bytes.
func (a *LtHash) Sum() common.Hash {
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write(a.Bytes())
	var out common.Hash
	h.Sum(out[:0])
	return out
}

// leafWriter builds one leaf with v1's framing.
type leafWriter struct{ b []byte }

func (w *leafWriter) tag(t byte) { w.b = append(w.b, t) }
func (w *leafWriter) varField(v []byte) {
	w.b = binary.BigEndian.AppendUint64(w.b, uint64(len(v)))
	w.b = append(w.b, v...)
}
func (w *leafWriter) u64(v uint64)   { w.b = binary.BigEndian.AppendUint64(w.b, v) }
func (w *leafWriter) fixed(v []byte) { w.b = append(w.b, v...) }

// AccountLeafBytes is the v2 leaf of one plain account: byte for byte the
// record v1's FoldAccount writes (tag 0x01, address lowercased, balance ""
// as "0", tx nonce, sent-tx count).
func AccountLeafBytes(a AccountLeaf) []byte {
	bal := a.Balance
	if bal == "" {
		bal = "0"
	}
	var w leafWriter
	w.tag(accountRecordTag)
	w.varField([]byte(normAddr(a.Address)))
	w.varField([]byte(bal))
	w.u64(a.TxNonce)
	w.u64(a.TxCountSent)
	return w.b
}

// ContractMetaLeaf is a live contract's account state without its storage
// (storage slots are their own leaves in v2).
type ContractMetaLeaf struct {
	Address  string // hex; lowercased before hashing
	Nonce    uint64
	CodeHash common.Hash
}

// ContractMetaLeafBytes is the v2 leaf of one live contract: v1's contract
// record (tag 0x02, address, nonce, code hash) without the storage root.
func ContractMetaLeafBytes(c ContractMetaLeaf) []byte {
	var w leafWriter
	w.tag(contractRecordTag)
	w.varField([]byte(normAddr(c.Address)))
	w.u64(c.Nonce)
	w.fixed(c.CodeHash[:])
	return w.b
}

// StorageSlotLeafBytes is the v2 leaf of one non-empty storage slot of a live
// contract (tag 0x03, address, 32-byte slot, 32-byte value). A zeroed slot
// has no leaf, as v1 treats a zeroed slot as absent.
func StorageSlotLeafBytes(address string, slot, value common.Hash) []byte {
	var w leafWriter
	w.tag(storageSlotRecordTag)
	w.varField([]byte(normAddr(address)))
	w.fixed(slot[:])
	w.fixed(value[:])
	return w.b
}
