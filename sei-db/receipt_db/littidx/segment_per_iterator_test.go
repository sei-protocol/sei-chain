package littidx_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	storetypes "github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/testutil"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	dbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/littidx"
	"github.com/stretchr/testify/require"
)

// TestReadAfterWriteSegmentCount pins how many litt segments block reads leave behind when each follows
// a write. Opening a litt iterator seals a non-empty mutable segment, so every IterateReceipts or
// GetBlockTxHashes call after a write creates a new segment, while point reads create none. A fix that
// stops iterator opens from sealing must flip the iterator rows to one segment.
func TestReadAfterWriteSegmentCount(t *testing.T) {
	const blocks = 20
	tests := []struct {
		name         string
		read         func(t *testing.T, store receiptdb.ReceiptStore, ctx sdk.Context, block uint64, txHash common.Hash)
		wantSegments int
	}{
		{
			name: "GetReceipt",
			read: func(t *testing.T, store receiptdb.ReceiptStore, ctx sdk.Context, _ uint64, txHash common.Hash) {
				_, err := store.GetReceipt(ctx, txHash)
				require.NoError(t, err)
			},
			wantSegments: 1,
		},
		{
			name: "GetBlockTxHashes",
			read: func(t *testing.T, store receiptdb.ReceiptStore, _ sdk.Context, block uint64, txHash common.Hash) {
				hashes, err := store.GetBlockTxHashes(int64(block)) //nolint:gosec // small test heights
				require.NoError(t, err)
				require.Equal(t, []common.Hash{txHash}, hashes.OrPanic("block"))
			},
			wantSegments: blocks + 1,
		},
		{
			name: "IterateReceipts",
			read: func(t *testing.T, store receiptdb.ReceiptStore, _ sdk.Context, block uint64, txHash common.Hash) {
				it, err := store.IterateReceipts(block)
				require.NoError(t, err)
				defer func() { require.NoError(t, it.Close()) }()
				ok, err := it.Next()
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, txHash, it.TxHash())
			},
			wantSegments: blocks + 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := dbconfig.DefaultReceiptStoreConfig()
			cfg.DBDirectory = t.TempDir()
			storeKey := storetypes.NewKVStoreKey("evm")
			ctx := testutil.DefaultContext(storeKey, storetypes.NewTransientStoreKey("evm_transient"))
			store, err := littidx.NewReceiptStore(cfg, storeKey)
			require.NoError(t, err)

			addr := common.HexToAddress("0x1111111111111111111111111111111111111111")
			for block := uint64(1); block <= blocks; block++ {
				record := litReceipt(block, 0, addr, common.Hash{1})
				writeLitBlock(t, store, ctx, block, record)
				tt.read(t, store, ctx, block, record.TxHash)
			}
			require.NoError(t, store.Close())
			require.Equal(t, tt.wantSegments, countLittSegments(t, cfg.DBDirectory))
		})
	}
}

// countLittSegments returns the number of litt segments under dir, one metadata file each.
func countLittSegments(t *testing.T, dir string) int {
	t.Helper()
	count := 0
	require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".metadata") {
			count++
		}
		return err
	}))
	return count
}
