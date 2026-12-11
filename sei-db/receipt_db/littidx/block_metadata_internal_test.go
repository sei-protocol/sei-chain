package littidx

import (
	"fmt"
	"sync"
	"testing"
	"time"

	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

	"github.com/ethereum/go-ethereum/common"
	errorutils "github.com/sei-protocol/sei-chain/sei-db/common/errors"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/stretchr/testify/require"
)

func littMetadataFixture(height abevm.EvmHeight) receiptdb.BlockMetadata {
	block := receiptdb.BlockMetadata{EvmBlockHeader: abevm.EvmBlockHeader{GasLimit: 100_000, Height: height, Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 123_456_789).UTC()))}, RoadHeight: 3}
	block.Hash = block.EvmBlockHeader.Hash()
	return block
}

func TestBlockMetadataPublishesWithReceipts(t *testing.T) {
	s := openPipelinedStore(t, t.TempDir())
	index := &heldIndex{KeyValueDB: s.index, entered: make(chan struct{}, 1), release: make(chan struct{})}
	s.index = index
	release := sync.OnceFunc(func() { close(index.release) })
	defer release()
	block := littMetadataFixture(10)
	require.NoError(t, s.SetBlock(t.Context(), block, nil))
	<-index.entered
	require.Zero(t, s.LatestVersion())
	found, err := s.GetBlockMetadata(t.Context(), block.Height)
	require.NoError(t, err)
	require.False(t, found.IsPresent())
	found, err = s.GetBlockMetadataByHash(t.Context(), block.Hash)
	require.NoError(t, err)
	require.False(t, found.IsPresent())
	hashes, err := s.GetBlockTxHashes(block.Height)
	require.NoError(t, err)
	require.False(t, hashes.IsPresent())
	release()
	require.NoError(t, s.Flush())
	require.Equal(t, block.Height, s.Head().Load())
	found, err = s.GetBlockMetadataByHash(t.Context(), block.Hash)
	require.NoError(t, err)
	stored, ok := found.Get()
	require.True(t, ok)
	require.Equal(t, block.Hash, stored.Hash)
}

func TestBlockMetadataPruningAndTransactionLocation(t *testing.T) {
	s, closeStore := setupLittCtxStore(t)
	defer closeStore()
	block := littMetadataFixture(10)
	block.GasUsed = 1
	txHash, receipt := littCtxTestReceipt(10, 0, common.Address{}, common.Hash{}, 0)
	receipt.GasUsed = 1
	require.NoError(t, s.SetBlock(t.Context(), block, []receipttypes.ReceiptRecord{
		{TxHash: txHash, Receipt: receipt, TxOffset: 11, TxLength: 13},
	}))
	require.NoError(t, s.SetBlock(t.Context(), littMetadataFixture(11), nil))
	require.NoError(t, s.Flush())
	raw, exists, err := s.receipts.Get(txHash[:])
	require.NoError(t, err)
	require.True(t, exists)
	data, err := decodeReceiptData(raw)
	require.NoError(t, err)
	require.Equal(t, TxHeader{BlockNumber: uint64(block.RoadHeight), Offset: 11, Length: 13}, data.Header)
	stored, err := s.GetReceipt(t.Context(), txHash)
	require.NoError(t, err)
	require.Equal(t, uint64(block.Height), stored.BlockNumber)
	require.NoError(t, s.PruneHistory(11))
	_, err = s.index.Get(blockMetadataKey(10))
	require.True(t, errorutils.IsNotFound(err))
	_, err = s.index.Get(blockHashKey(block.Hash))
	require.True(t, errorutils.IsNotFound(err))
	found, err := s.GetBlockMetadata(t.Context(), 11)
	require.NoError(t, err)
	require.True(t, found.IsPresent())
}

func TestBlockMetadataRollbackRemovesHashAliases(t *testing.T) {
	for _, async := range []int{0, 2} {
		t.Run(fmt.Sprint(async), func(t *testing.T) {
			cfg := littIdxCfg(t.TempDir())
			cfg.KeepRecent = 0
			cfg.AsyncWriteBuffer = async
			store, err := NewReceiptStore(cfg)
			require.NoError(t, err)
			for height := abevm.EvmHeight(10); height <= 12; height++ {
				require.NoError(t, store.SetBlock(t.Context(), littMetadataFixture(height), nil))
			}
			require.NoError(t, store.Close())
			require.NoError(t, PruneAfter(cfg, 11))
			store, err = NewReceiptStore(cfg)
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			oldBlock := littMetadataFixture(12)
			found, err := store.GetBlockMetadataByHash(t.Context(), oldBlock.Hash)
			require.NoError(t, err)
			require.False(t, found.IsPresent())
			replacement := oldBlock
			replacement.ParentHash = common.Hash{42}
			replacement.Hash = replacement.EvmBlockHeader.Hash()
			require.NoError(t, store.SetBlock(t.Context(), replacement, nil))
			require.NoError(t, store.Flush())
			found, err = store.GetBlockMetadataByHash(t.Context(), oldBlock.Hash)
			require.NoError(t, err)
			require.False(t, found.IsPresent())
			found, err = store.GetBlockMetadataByHash(t.Context(), replacement.Hash)
			require.NoError(t, err)
			block, ok := found.Get()
			require.True(t, ok)
			require.Equal(t, replacement.Hash, block.Hash)
		})
	}
}
