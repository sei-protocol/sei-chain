package rpc

import (
	"context"
	"testing"
	"time"

	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// Trace replay runs a block at the time it executed at, to the nanosecond, not the whole second its
// header carries.
func TestTraceBackendReplaysAtTheBlockNanoseconds(t *testing.T) {
	backend := pastBlocksBackend(5)
	var got []abevm.BlockRef
	backend.blockContext = func(ref abevm.BlockRef, _ vm.StateDB) (vm.BlockContext, error) {
		got = append(got, ref)
		return vm.BlockContext{}, nil
	}
	backend.stateBeforeTx = func(_ context.Context, ref abevm.BlockRef, _ []abevm.RawTx) (vm.SeiStateDB, func(), error) {
		got = append(got, ref)
		return nil, func() {}, nil
	}
	traces := newTraceBackend(backend, &blockAPI{backend: backend}, nil)
	block := func(height int64) *ethtypes.Block {
		served, err := traces.forCalls().BlockByNumber(t.Context(), ethrpc.BlockNumber(height))
		require.NoError(t, err)
		return served
	}

	_, err := traces.GetBlockContext(t.Context(), block(3), nil, nil)
	require.NoError(t, err)
	_, _, _, release, err := traces.StateAtTransaction(t.Context(), block(3), 0)
	require.NoError(t, err)
	release()
	_, release, err = traces.StateAtBlock(t.Context(), block(2), nil, false, false)
	require.NoError(t, err)
	release()

	want := uint64(traceBlockTime.Add(3 * time.Second).UnixNano()) //nolint:gosec // G115: test times are positive.
	require.Len(t, got, 4)
	for _, ref := range got {
		require.Equal(t, uint64(3), uint64(ref.Height))
		require.Equal(t, want, uint64(ref.Timestamp.UnixNano()))
	}
}
