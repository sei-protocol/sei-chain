package littidx

import (
	"testing"

	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

func TestBlockMetadataSurvivesReopenAndFollowsRetention(t *testing.T) {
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

	for _, header := range []abevm.EvmBlockHeader{first, second} {
		require.NoError(t, store.SetBlock(t.Context(), header, 0, nil))
	}
	require.NoError(t, store.Close())

	reopened := openPipelinedStore(t, dir)
	for _, header := range []abevm.EvmBlockHeader{first, second} {
		byHeight, err := reopened.GetBlockMetadata(t.Context(), header.Height)
		require.NoError(t, err)
		require.Equal(t, header, byHeight.OrPanic("stored EVM header"))
		byHash, err := reopened.GetBlockMetadataByHash(t.Context(), header.Hash())
		require.NoError(t, err)
		require.Equal(t, byHeight, byHash)
	}
	require.NoError(t, reopened.PruneHistory(uint64(second.Height)))
	pruned, err := reopened.GetBlockMetadataByHash(t.Context(), first.Hash())
	require.NoError(t, err)
	require.False(t, pruned.IsPresent())

	require.NoError(t, rollBackIndex(reopened.index, uint64(first.Height)))
	rolledBack, err := reopened.GetBlockMetadataByHash(t.Context(), second.Hash())
	require.NoError(t, err)
	require.False(t, rolledBack.IsPresent())
}
