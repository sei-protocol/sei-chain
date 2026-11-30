package evmonly_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/config"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/littidx"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/pebble"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

func TestHeadPublishesQueryableReceipts(t *testing.T) {
	for _, backend := range []string{"memory", "littidx", "pebble"} {
		for _, async := range []int{0, 2} {
			t.Run(backend+"/"+map[int]string{0: "sync", 2: "async"}[async], func(t *testing.T) {
				var store receiptdb.ReceiptStore
				if backend == "memory" {
					store = evmonly.NewMemoryReceiptStore()
				} else {
					cfg := config.DefaultReceiptStoreConfig()
					cfg.Backend = backend
					cfg.DBDirectory = t.TempDir()
					cfg.KeepRecent = 0
					cfg.AsyncWriteBuffer = async
					open := littidx.NewReceiptStore
					if backend == "pebble" {
						open = pebble.NewReceiptStore
					}
					var err error
					store, err = open(cfg, nil)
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
				}}}))
				published, err := head.Wait(t.Context(), func(latest int64) bool { return latest >= height })
				require.NoError(t, err)
				require.Equal(t, height, published)
				stored, err := store.GetReceiptFromStore(ctx, hash)
				require.NoError(t, err)
				require.Equal(t, uint64(height), stored.BlockNumber)
				require.Equal(t, uint64(21_000), stored.GasUsed)
				require.NoError(t, store.SetReceipts(ctx.WithBlockHeight(height+1), nil))
				published, err = head.Wait(t.Context(), func(latest int64) bool { return latest >= height+1 })
				require.NoError(t, err)
				require.Equal(t, height+1, published)
			})
		}
	}
}
