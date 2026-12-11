package rpc

import (
	"fmt"
	"testing"
)

// BenchmarkRPCBlockByNumber measures one eth_getBlockByNumber (Service read,
// conversion and JSON encoding, fullTx=false) on a block with a testnet-sized
// STARK proof (2.66 MB) and 1, 10 or 100 transactions. The store is an
// in-memory fake whose proof read allocates a copy of the proof, as a database
// read does; database and network time are not included.
func BenchmarkRPCBlockByNumber(b *testing.B) {
	for _, ntx := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("txs=%d", ntx), func(b *testing.B) {
			useStore(b, newBenchStore(ntx, testnetProofSize))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := serviceByNumberJSON(b, 1000, false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
