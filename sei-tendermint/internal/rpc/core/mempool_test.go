package core

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/mempool"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/proxy"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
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
		env := newAutobahnFullnodeEnv(t)
		_, err := env.EvmPendingNonce(t.Context(), address)
		require.ErrorIs(t, err, abevm.ErrPendingNonceUnavailable)
	})

	t.Run("validator", func(t *testing.T) {
		env := newAutobahnBroadcastEnv(t)
		got, err := env.EvmPendingNonce(t.Context(), address)
		require.NoError(t, err)
		require.Equal(t, uint64(7), got)
	})
}

// timeoutApp accepts every tx and reports timeoutHeight for it.
type timeoutApp struct {
	abci.BaseApplication
	timeoutHeight uint64
}

func (app timeoutApp) CheckTx(ctx context.Context, req *abci.RequestCheckTxV2) *abci.ResponseCheckTxV2 {
	res := app.BaseApplication.CheckTx(ctx, req)
	res.TimeoutHeight = utils.Some(app.timeoutHeight)
	return res
}

// BroadcastTx returns the mempool's refusal of a tx that the next block can no longer execute.
func TestBroadcastTxRefusesTxPastTimeout(t *testing.T) {
	const height = 10
	txmp := mempool.NewTxMempool(mempool.TestConfig(), proxy.New(timeoutApp{timeoutHeight: height}), mempool.NopTxConstraintsFetcher)
	txmp.Lock()
	err := txmp.Update(t.Context(), height, nil, nil, mempool.NopTxConstraints(), false)
	txmp.Unlock()
	require.NoError(t, err)
	env := &Environment{Mempool: utils.Some(txmp)}

	_, err = env.BroadcastTx(t.Context(), &coretypes.RequestBroadcastTx{Tx: []byte("tx")})

	require.ErrorIs(t, err, types.ErrTxPastTimeout)
}
