package rpc

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/export"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

func TestSimulationLimiterRefusesPastItsCap(t *testing.T) {
	limiter := newSimulationLimiter(2)

	require.NoError(t, limiter.acquire())
	require.NoError(t, limiter.acquire())
	requireErrorCode(t, limiter.acquire(), rpcerr.CodeLimitExceeded)

	limiter.release()
	require.NoError(t, limiter.acquire())
}

func TestSimulationLimiterZeroValueIsUnlimited(t *testing.T) {
	var limiter simulationLimiter

	for range 128 {
		require.NoError(t, limiter.acquire())
	}
	limiter.release()
}

func TestEstimateAfterCallsLimitIsHalfTheSimulationLimit(t *testing.T) {
	for _, tc := range []struct {
		maxConcurrent int
		want          int
	}{
		{maxConcurrent: 0, want: 0},
		{maxConcurrent: 1, want: 1},
		{maxConcurrent: 3, want: 1},
		{maxConcurrent: 4, want: 2},
		{maxConcurrent: 240, want: 120},
	} {
		limiter := newEstimateAfterCallsLimiter(tc.maxConcurrent)
		require.Equal(t, tc.want, cap(limiter.slots), "max concurrent %d", tc.maxConcurrent)
	}
}

// eth_estimateGasAfterCalls may hold only half of the shared simulation slots, so the other
// simulation methods keep the rest.
func TestEstimateAfterCallsLimitLeavesRoomForOtherSimulations(t *testing.T) {
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	started := make(chan struct{}, 1)
	gate := make(chan struct{})
	backend := &testBackend{
		chainID: func() uint64 { return 713700 },
		baseFee: func() *big.Int { return new(big.Int) },
		callAt: func(context.Context, *core.Message, abevm.BlockRef) (*core.ExecutionResult, error) {
			return &core.ExecutionResult{ReturnData: []byte{0x01}}, nil
		},
		estimateGasAfterCallsAt: func(context.Context, []*core.Message, *core.Message, uint64, abevm.BlockRef) (uint64, []byte, error) {
			started <- struct{}{}
			<-gate
			return 21_000, nil, nil
		},
	}
	limits := noRPCLimits
	// Half of 2 is 1, so one held eth_estimateGasAfterCalls fills its own cap.
	limits.MaxConcurrentSimulationCalls = 2
	client := dialHandler(t, backend, limits)
	call := map[string]any{"to": to}
	afterCalls := []any{call, []any{call}, "latest"}

	held := make(chan error, 1)
	go func() {
		var got hexutil.Uint64
		held <- client.CallContext(t.Context(), &got, "eth_estimateGasAfterCalls", afterCalls...)
	}()
	<-started

	var got hexutil.Uint64
	err := client.CallContext(t.Context(), &got, "eth_estimateGasAfterCalls", afterCalls...)
	requireErrorCode(t, err, rpcerr.CodeLimitExceeded)

	var result hexutil.Bytes
	require.NoError(t, client.CallContext(t.Context(), &result, "eth_call", call, "latest"))

	close(gate)
	require.NoError(t, <-held)

	require.NoError(t, client.CallContext(t.Context(), &got, "eth_estimateGasAfterCalls", afterCalls...))
}

// The simulation methods draw on one budget, so a call holding the last slot refuses the others.
func TestSimulationLimitIsSharedByEverySimulationMethod(t *testing.T) {
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	started := make(chan struct{})
	gate := make(chan struct{})
	backend := &testBackend{
		chainID: func() uint64 { return 713700 },
		baseFee: func() *big.Int { return new(big.Int) },
		callAt: func(context.Context, *core.Message, abevm.BlockRef) (*core.ExecutionResult, error) {
			close(started)
			<-gate
			return &core.ExecutionResult{}, nil
		},
		estimateGasAt: func(context.Context, *core.Message, uint64, abevm.BlockRef) (uint64, []byte, error) {
			return 21_000, nil, nil
		},
		createAccessListAt: func(context.Context, *core.Message, abevm.BlockRef) (ethtypes.AccessList, *core.ExecutionResult, error) {
			return ethtypes.AccessList{}, &core.ExecutionResult{}, nil
		},
	}
	simulations := newSimulationLimiter(1)
	calls := &callAPI{backend: backend, simulations: simulations}
	estimates := &estimateAPI{backend: backend, simulations: simulations}
	args := export.TransactionArgs{To: &to}
	latest := ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber)

	held := make(chan error, 1)
	go func() {
		_, err := calls.Call(t.Context(), args, latest, nil, nil)
		held <- err
	}()
	<-started

	_, err := calls.Call(t.Context(), args, latest, nil, nil)
	requireErrorCode(t, err, rpcerr.CodeLimitExceeded)
	_, err = calls.CreateAccessList(t.Context(), args, &latest)
	requireErrorCode(t, err, rpcerr.CodeLimitExceeded)
	_, err = estimates.EstimateGas(t.Context(), args, &latest, nil, nil)
	requireErrorCode(t, err, rpcerr.CodeLimitExceeded)
	_, err = estimates.EstimateGasAfterCalls(t.Context(), args, nil, &latest, nil)
	requireErrorCode(t, err, rpcerr.CodeLimitExceeded)

	close(gate)
	require.NoError(t, <-held)

	// The finished call's slot is free again.
	_, err = estimates.EstimateGas(t.Context(), args, &latest, nil, nil)
	require.NoError(t, err)
}
