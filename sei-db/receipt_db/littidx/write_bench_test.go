package littidx

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	dbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
)

// BenchmarkWriteBlock writes blocks of 40,000 receipts, what a block holds at 200k TPS.
func BenchmarkWriteBlock(b *testing.B) {
	const receiptsPerBlock = 40_000
	for name, logs := range map[string]int{"transfer": 0, "erc20": 1} {
		b.Run(name, func(b *testing.B) {
			cfg := dbconfig.DefaultReceiptStoreConfig()
			cfg.DBDirectory = b.TempDir()
			cfg.ExternalPruning = true
			cfg.AsyncWriteBuffer = 0 // so that the write is what is timed
			store, err := newLittReceiptStore(cfg)
			require.NoError(b, err)
			defer func() { require.NoError(b, store.Close()) }()
			block := uint64(0)
			receipts := make([]receipthash.HashableReceipt, receiptsPerBlock)
			for b.Loop() {
				block++
				b.StopTimer()
				for i := range receipts {
					hash := common.BigToHash(new(big.Int).SetUint64(block<<32 | uint64(i)))
					events := make([]receipthash.HashableLog, logs)
					for n := range events {
						events[n] = newTestLog(b, common.Address{1}, common.Hash{2}, hash, common.Hash{3})
					}
					receipts[i] = newTestReceipt(b, hash, 21_000, 100, events...)
				}
				b.StartTimer()
				require.NoError(b, store.SetReceipts(newTestCtxAtHeight(block), block, big.NewInt(1), receipts))
			}
		})
	}
}
