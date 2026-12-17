package littidx

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

func TestBlockHeaderSurvivesReopenAndFollowsRetention(t *testing.T) {
	dir := t.TempDir()
	store := openPipelinedStore(t, dir)
	first := abevm.EvmBlockHeader{
		Height: 5, Timestamp: 1_700_000_000_123_456_789,
		BaseFee: *uint256.NewInt(100), GasLimit: 30_000_000,
	}
	require.Error(t, store.SetBlock(t.Context(), first, 0, nil))
	first.TxRoot = ethtypes.EmptyTxsHash
	second := first
	second.Height++
	second.ParentHash = first.Hash()
	second.TxRoot = common.Hash{1}
	hashes := []common.Hash{{2}, {1}}

	require.NoError(t, store.SetBlock(t.Context(), first, 0, nil))
	require.NoError(t, store.SetBlock(t.Context(), second, 150, []receipttypes.ReceiptRecord{
		{TxHash: hashes[0], Receipt: &evmtypes.Receipt{BlockNumber: uint64(second.Height)}},
		{TxHash: hashes[1], Receipt: &evmtypes.Receipt{BlockNumber: uint64(second.Height), TransactionIndex: 1}},
	}))
	require.NoError(t, store.Close())

	reopened := openPipelinedStore(t, dir)
	for _, header := range []abevm.EvmBlockHeader{first, second} {
		byHeight, err := reopened.GetBlockHeader(t.Context(), header.Height)
		require.NoError(t, err)
		require.Equal(t, header, byHeight.OrPanic("stored EVM header"))
		byHash, err := reopened.GetBlockHeaderByHash(t.Context(), header.Hash())
		require.NoError(t, err)
		require.Equal(t, byHeight, byHash)
	}
	empty, err := reopened.GetBlockHeaderWithTxHashes(t.Context(), first.Height)
	require.NoError(t, err)
	require.Empty(t, empty.OrPanic("empty block").TxHashes)
	byHeight, err := reopened.GetBlockHeaderWithTxHashes(t.Context(), second.Height)
	require.NoError(t, err)
	summary := byHeight.OrPanic("stored block")
	require.Equal(t, second, summary.EvmBlockHeader)
	require.Equal(t, hashes, summary.TxHashes)
	require.Equal(t, uint64(150), summary.TxBytes)
	byHash, err := reopened.GetBlockHeaderWithTxHashesByHash(t.Context(), second.Hash())
	require.NoError(t, err)
	require.Equal(t, byHeight, byHash)

	require.NoError(t, reopened.PruneHistory(uint64(second.Height)))
	pruned, err := reopened.GetBlockHeaderByHash(t.Context(), first.Hash())
	require.NoError(t, err)
	require.False(t, pruned.IsPresent())
	prunedSummary, err := reopened.GetBlockHeaderWithTxHashesByHash(t.Context(), first.Hash())
	require.NoError(t, err)
	require.False(t, prunedSummary.IsPresent())

	require.NoError(t, rollBackIndex(reopened.index, uint64(first.Height)))
	rolledBack, err := reopened.GetBlockHeaderByHash(t.Context(), second.Hash())
	require.NoError(t, err)
	require.False(t, rolledBack.IsPresent())
}
