package evmonly_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash/receipttest"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/config"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/littidx"
)

// headTestReceipt returns the receipt of a NewDummyReceiptBuilder() transaction with nonce.
func headTestReceipt(t *testing.T, nonce uint64) receipthash.HashableReceipt {
	t.Helper()
	_, receipt := receipttest.NewDummyReceiptBuilder(nonce).Build(t)
	return receipt
}

func TestHeadPublishesQueryableReceipts(t *testing.T) {
	for _, backend := range []string{"memory", "littidx"} {
		for _, async := range []int{0, 2} {
			t.Run(backend+"/"+map[int]string{0: "sync", 2: "async"}[async], func(t *testing.T) {
				var store receiptdb.GigaReceiptStore
				if backend == "memory" {
					store = evmonly.NewMemoryReceiptStore()
				} else {
					cfg := config.DefaultReceiptStoreConfig()
					cfg.Backend = backend
					cfg.DBDirectory = t.TempDir()
					cfg.KeepRecent = 0
					cfg.AsyncWriteBuffer = async
					var err error
					store, err = littidx.NewReceiptStore(cfg, 0)
					require.NoError(t, err)
				}
				t.Cleanup(func() { require.NoError(t, store.Close()) })
				head := store.Head()
				require.Equal(t, store.LatestVersion(), head.Load())
				height := store.LatestVersion() + 1
				receipt := headTestReceipt(t, 0)
				ctx := sdk.Context{}.WithContext(t.Context())
				receipts := []receipthash.HashableReceipt{receipt}
				require.NoError(t, store.SetReceipts(ctx, height, nil, receipts))
				published, err := head.Wait(t.Context(), func(latest uint64) bool {
					return latest >= height
				})
				require.NoError(t, err)
				require.Equal(t, height, published)
				found, err := store.GetReceipt(ctx, receipt.TxHash())
				require.NoError(t, err)
				stored := found.OrPanic("stored receipt")
				require.Equal(t, height, stored.BlockNumber)
				require.Equal(t, uint64(21_000), stored.Receipt.GasUsed())
				require.NoError(t, store.SetReceipts(ctx, height+1, nil, nil))
				published, err = head.Wait(t.Context(), func(latest uint64) bool {
					return latest >= height+1
				})
				require.NoError(t, err)
				require.Equal(t, height+1, published)
			})
		}
	}
}

func openTestReceiptStore(t *testing.T, backend string, async int, directory string) receiptdb.GigaReceiptStore {
	t.Helper()
	if backend == "memory" {
		return evmonly.NewMemoryReceiptStore()
	}
	cfg := config.DefaultReceiptStoreConfig()
	cfg.Backend = backend
	cfg.DBDirectory = directory
	cfg.KeepRecent = 0
	cfg.AsyncWriteBuffer = async
	store, err := littidx.NewReceiptStore(cfg, 0)
	require.NoError(t, err)
	return store
}

func TestReceiptBlockPresence(t *testing.T) {
	for _, backend := range []string{"memory", "littidx"} {
		for _, async := range []int{0, 2} {
			t.Run(backend+"/"+map[int]string{0: "sync", 2: "async"}[async], func(t *testing.T) {
				directory := t.TempDir()
				store := openTestReceiptStore(t, backend, async, directory)
				defer func() { require.NoError(t, store.Close()) }()
				present, err := store.GetBlockTxHashes(5000)
				require.NoError(t, err)
				require.False(t, present.IsPresent())
				ctx := sdk.Context{}.WithContext(t.Context()).WithBlockHeight(5000)
				receipt := headTestReceipt(t, 0)
				receipts := []receipthash.HashableReceipt{receipt}
				require.NoError(t, store.SetReceipts(ctx, 5000, nil, receipts))
				require.NoError(t, store.SetReceipts(ctx, 5001, nil, nil))
				require.NoError(t, store.Flush())
				pinner, ok := store.(interface{ SetLatestVersion(version uint64) error })
				require.True(t, ok)
				require.NoError(t, pinner.SetLatestVersion(5003))
				check := func() {
					t.Helper()
					held := map[uint64]bool{
						4999: false, 5000: true, 5001: true,
						5002: false, 5003: false, 5004: false,
					}
					for height, want := range held {
						present, err := store.GetBlockTxHashes(height)
						require.NoError(t, err)
						require.Equal(t, want, present.IsPresent(), "block %d", height)
						if height == 5000 && want {
							records := present.OrPanic("stored nonempty block")
							require.Len(t, records, 1)
							require.Equal(t, receipt.TxHash(), records[0])
						} else if height == 5001 && want {
							require.Empty(t, present.OrPanic("stored empty block"))
						}
					}
				}
				check()
				if backend != "memory" {
					require.NoError(t, store.Close())
					store = openTestReceiptStore(t, backend, async, directory)
					check()
				}
				require.NoError(t, store.SetPruningHeight(5001))
				present, err = store.GetBlockTxHashes(5000)
				require.NoError(t, err)
				require.False(t, present.IsPresent())
				present, err = store.GetBlockTxHashes(5001)
				require.NoError(t, err)
				require.True(t, present.IsPresent())
			})
		}
	}
}

func TestReceiptBlockTxHashes(t *testing.T) {
	for _, backend := range []string{"memory", "littidx"} {
		for _, async := range []int{0, 2} {
			t.Run(backend+"/"+map[int]string{0: "sync", 2: "async"}[async], func(t *testing.T) {
				store := openTestReceiptStore(t, backend, async, t.TempDir())
				defer func() { require.NoError(t, store.Close()) }()
				ctx := sdk.Context{}.WithContext(t.Context()).WithBlockHeight(7)
				first := headTestReceipt(t, 0)
				middle := headTestReceipt(t, 1)
				last := headTestReceipt(t, 2)
				require.NoError(t, store.SetReceipts(ctx, 6, nil, nil))
				receipts := []receipthash.HashableReceipt{first, middle, last}
				require.NoError(t, store.SetReceipts(ctx, 7, nil, receipts))
				require.NoError(t, store.Flush())
				for range 2 {
					block, err := store.GetBlockTxHashes(7)
					require.NoError(t, err)
					hashes := block.OrPanic("stored block")
					want := []common.Hash{first.TxHash(), middle.TxHash(), last.TxHash()}
					require.Equal(t, want, hashes)
					// Mutating the result must not alter a later read.
					hashes[0] = common.Hash{255}
				}
				empty, err := store.GetBlockTxHashes(6)
				require.NoError(t, err)
				require.Empty(t, empty.OrPanic("stored empty block"))
			})
		}
	}
}
