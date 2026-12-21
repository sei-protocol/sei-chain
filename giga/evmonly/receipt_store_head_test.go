package evmonly_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/config"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/littidx"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// testReceiptSender is the account that sends every transaction of a test receipt.
var testReceiptSender = common.HexToAddress("0x5e5de4").Hex()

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
					store, err = littidx.NewReceiptStore(cfg)
					require.NoError(t, err)
				}
				t.Cleanup(func() { require.NoError(t, store.Close()) })
				head := store.Head()
				require.Equal(t, store.LatestVersion(), head.Load())
				height := store.LatestVersion() + 1
				hash := common.Hash{1}
				ctx := sdk.Context{}.WithContext(t.Context()).WithBlockHeight(height)
				require.NoError(t, store.SetReceipts(ctx, []receipttypes.ReceiptRecord{{TxHash: hash, Receipt: &evmtypes.Receipt{
					TxHashHex: hash.Hex(), BlockNumber: uint64(height), GasUsed: 21_000,
					CumulativeGasUsed: 21_000, From: testReceiptSender,
					LogsBloom: make([]byte, ethtypes.BloomByteLength),
				}}}))
				published, err := head.Wait(t.Context(), func(latest int64) bool { return latest >= height })
				require.NoError(t, err)
				require.Equal(t, height, published)
				found, err := store.GetReceipt(ctx, hash)
				require.NoError(t, err)
				stored := found.OrPanic("stored receipt")
				require.Equal(t, uint64(height), stored.BlockNumber)
				require.Equal(t, uint64(21_000), stored.Receipt.GasUsed())
				require.NoError(t, store.SetReceipts(ctx.WithBlockHeight(height+1), nil))
				published, err = head.Wait(t.Context(), func(latest int64) bool { return latest >= height+1 })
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
	store, err := littidx.NewReceiptStore(cfg)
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
				hash := common.Hash{1}
				require.NoError(t, store.SetReceipts(ctx.WithBlockHeight(5000), []receipttypes.ReceiptRecord{{TxHash: hash, Receipt: &evmtypes.Receipt{
					TxHashHex: hash.Hex(), BlockNumber: 5000, From: testReceiptSender,
					LogsBloom: make([]byte, ethtypes.BloomByteLength),
				}}}))
				require.NoError(t, store.SetReceipts(ctx.WithBlockHeight(5001), nil))
				require.NoError(t, store.Flush())
				pinner, ok := store.(receiptdb.VersionPinner)
				require.True(t, ok)
				require.NoError(t, pinner.SetLatestVersion(5003))
				check := func() {
					t.Helper()
					for height, want := range map[int64]bool{4999: false, 5000: true, 5001: true, 5002: false, 5003: false, 5004: false} {
						present, err := store.GetBlockTxHashes(height)
						require.NoError(t, err)
						require.Equal(t, want, present.IsPresent(), "block %d", height)
						if height == 5000 && want {
							records := present.OrPanic("stored nonempty block")
							require.Len(t, records, 1)
							require.Equal(t, hash, records[0])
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
				require.NoError(t, store.PruneHistory(5001))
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
				record := func(index byte) receipttypes.ReceiptRecord {
					hash := common.Hash{index + 1}
					return receipttypes.ReceiptRecord{TxHash: hash, Receipt: &evmtypes.Receipt{
						TxHashHex: hash.Hex(), BlockNumber: 7, TransactionIndex: uint32(index), GasUsed: 21_000,
						CumulativeGasUsed: uint64(index+1) * 21_000, From: testReceiptSender,
						LogsBloom: make([]byte, ethtypes.BloomByteLength),
					}}
				}
				first, middle, last := record(0), record(1), record(2)
				require.NoError(t, store.SetReceipts(ctx.WithBlockHeight(6), nil))
				require.NoError(t, store.SetReceipts(ctx, []receipttypes.ReceiptRecord{last, first, middle}))
				require.NoError(t, store.Flush())
				for range 2 {
					block, err := store.GetBlockTxHashes(7)
					require.NoError(t, err)
					hashes := block.OrPanic("stored block")
					require.Equal(t, []common.Hash{first.TxHash, middle.TxHash, last.TxHash}, hashes)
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
