package core

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
)

func TestBroadcastTxCommitWithoutAutobahnUsesMempool(t *testing.T) {
	// Setup: RPC env with no GigaRouter (Comet path).
	env := &Environment{}

	// Test: BroadcastTxCommit with no local mempool either.
	_, err := env.BroadcastTxCommit(t.Context(), &coretypes.RequestBroadcastTx{Tx: []byte("tx")})

	// Verify: the missing mempool returns an error.
	require.Error(t, err)
}

func TestEvmPendingNonceFollowsMempool(t *testing.T) {
	address := common.HexToAddress("0x1000000000000000000000000000000000000001")

	t.Run("fullnode", func(t *testing.T) {
		env := newAutobahnFullnodeBackend(t)
		_, err := env.EvmPendingNonce(t.Context(), address)
		require.ErrorIs(t, err, abevm.ErrPendingNonceUnavailable)
	})

	t.Run("validator", func(t *testing.T) {
		env := newAutobahnBroadcastBackend(t)
		got, err := env.EvmPendingNonce(t.Context(), address)
		require.NoError(t, err)
		require.Equal(t, uint64(7), got)
	})
}
