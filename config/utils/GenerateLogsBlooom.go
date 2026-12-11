package utils

import (
	"gossipnode/config"

	"github.com/ethereum/go-ethereum/crypto"
)

// GenerateLogsBloom returns JMDN's 256-byte (2048-bit) logs bloom over each
// log's address and topics, three Keccak-256-derived bits per value.
//
// It is NOT Ethereum's bloom (go-ethereum types.CreateBloom / types.Bloom.Add)
// and the two differ for any receipt with logs: addToBloom zero-pads the
// 20-byte address to 32 bytes before hashing, and takes its bit indices and
// bit order differently. An empty log list gives 256 zero bytes in both. The
// value is served as-is in receipt and block logsBloom and feeds the receipts
// root (GenerateReceiptRoot), so it must not change without a migration note:
// clients recompute those from the served logsBloom.
func GenerateLogsBloom(logs []config.Log) []byte {
	// Initialize 256-byte bloom filter (2048 bits)
	logsBloom := make([]byte, 256)

	// Process each log entry
	for _, log := range logs {
		// Add the log's address to the bloom filter
		addToBloom(logsBloom, log.Address.Bytes())

		// Add each topic to the bloom filter
		for _, topic := range log.Topics {
			addToBloom(logsBloom, topic.Bytes())
		}
	}

	return logsBloom
}

// addToBloom sets three bits of bloom for data: data is zero-padded (or
// truncated) to 32 bytes, hashed with Keccak-256, and three 11-bit indices are
// read from the first five hash bytes. Ethereum instead hashes the value
// unpadded and reads its indices from hash byte pairs (0,1), (2,3), (4,5), so
// the result differs from Ethereum's bloom; see GenerateLogsBloom.
func addToBloom(bloom []byte, data []byte) {
	// Ensure we have exactly 32 bytes (256 bits)
	if len(data) != 32 {
		// Pad or truncate to 32 bytes
		padded := make([]byte, 32)
		copy(padded, data)
		data = padded
	}

	hash := crypto.Keccak256(data)

	// Three 11-bit indices (0-2047) from consecutive hash bits (JMDN's layout,
	// not Ethereum's).
	index1 := (uint16(hash[0])<<3 | uint16(hash[1])>>5) & 0x7FF                      // 11 bits
	index2 := (uint16(hash[1])<<6 | uint16(hash[2])>>2) & 0x7FF                      // 11 bits
	index3 := (uint16(hash[2])<<9 | uint16(hash[3])<<1 | uint16(hash[4])>>7) & 0x7FF // 11 bits

	// Set the corresponding bits in the bloom filter
	setBit(bloom, index1)
	setBit(bloom, index2)
	setBit(bloom, index3)
}

// setBit sets a specific bit in the bloom filter
func setBit(bloom []byte, bitIndex uint16) {
	if bitIndex >= 2048 { // 256 bytes * 8 bits = 2048 bits
		return
	}

	byteIndex := bitIndex / 8
	bitOffset := bitIndex % 8

	bloom[byteIndex] |= 1 << (7 - bitOffset)
}

// GenerateBlockLogsBloom creates a block-level logs bloom filter from all receipts
// This combines all individual transaction receipt bloom filters using OR operation
// (so it is JMDN's bloom too, not Ethereum's; see GenerateLogsBloom).
func GenerateBlockLogsBloom(receipts []*config.Receipt) []byte {
	// Initialize 256-byte bloom filter (2048 bits)
	blockBloom := make([]byte, 256)

	// Combine all receipt bloom filters using OR operation
	for _, receipt := range receipts {
		if len(receipt.LogsBloom) == 256 {
			for i := 0; i < 256; i++ {
				blockBloom[i] |= receipt.LogsBloom[i]
			}
		}
	}

	return blockBloom
}
