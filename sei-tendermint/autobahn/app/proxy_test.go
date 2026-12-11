package app

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/export"
	"github.com/ethereum/go-ethereum/params"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// testEVMApp answers every Application method with a fixed value and
// records the arguments it was called with.
type testEVMApp struct {
	Application
	gotMsg       *core.Message
	gotCalls     []*core.Message
	gotGasCap    uint64
	gotHeader    abevm.EvmBlockHeader
	gotHeight    utils.Option[abevm.EvmHeight]
	gotTxs       []abevm.RawTx
	gotOverrides abevm.CallOverrides
	released     int
}

var _ Application = (*testEVMApp)(nil)

var (
	testExecutionResult = &core.ExecutionResult{ReturnData: []byte{0x2a}}
	testAccessList      = ethtypes.AccessList{{Address: common.Address{0x01}, StorageKeys: []common.Hash{{0x02}}}}
	testChainConfig     = &params.ChainConfig{ChainID: big.NewInt(713700)}
	testBaseFee         = big.NewInt(7)
	testNextBaseFee     = big.NewInt(8)
	testMinGasPrice     = big.NewInt(1_000_000_000)
	testOverrides       = abevm.CallOverrides{State: export.StateOverride{common.Address{1}: {}}}
)

func (app *testEVMApp) EvmCall(_ context.Context, msg *core.Message, overrides abevm.CallOverrides) (*core.ExecutionResult, error) {
	app.gotOverrides = overrides
	app.gotMsg = msg
	return testExecutionResult, nil
}

func (app *testEVMApp) EvmEstimateGas(_ context.Context, msg *core.Message, gasCap uint64, overrides abevm.CallOverrides) (uint64, []byte, error) {
	app.gotOverrides = overrides
	app.gotMsg, app.gotGasCap = msg, gasCap
	return 21_000, []byte{0x01}, nil
}

func (app *testEVMApp) EvmCallAt(_ context.Context, msg *core.Message, block abevm.EvmBlockHeader, overrides abevm.CallOverrides) (*core.ExecutionResult, error) {
	app.gotOverrides = overrides
	app.gotMsg, app.gotHeader = msg, block
	return testExecutionResult, nil
}

func (app *testEVMApp) EvmEstimateGasAt(_ context.Context, msg *core.Message, gasCap uint64, block abevm.EvmBlockHeader, overrides abevm.CallOverrides) (uint64, []byte, error) {
	app.gotOverrides = overrides
	app.gotMsg, app.gotGasCap, app.gotHeader = msg, gasCap, block
	return 22_000, []byte{0x02}, nil
}

func (app *testEVMApp) EvmEstimateGasAfterCalls(_ context.Context, calls []*core.Message, msg *core.Message, gasCap uint64, overrides abevm.CallOverrides) (uint64, []byte, error) {
	app.gotOverrides = overrides
	app.gotCalls, app.gotMsg, app.gotGasCap = calls, msg, gasCap
	return 42_000, []byte{0x02}, nil
}

func (app *testEVMApp) EvmEstimateGasAfterCallsAt(_ context.Context, calls []*core.Message, msg *core.Message, gasCap uint64, block abevm.EvmBlockHeader, overrides abevm.CallOverrides) (uint64, []byte, error) {
	app.gotOverrides = overrides
	app.gotCalls, app.gotMsg, app.gotGasCap, app.gotHeader = calls, msg, gasCap, block
	return 43_000, []byte{0x03}, nil
}

func (app *testEVMApp) EvmCreateAccessList(_ context.Context, msg *core.Message) (ethtypes.AccessList, *core.ExecutionResult, error) {
	app.gotMsg = msg
	return testAccessList, testExecutionResult, nil
}

func (app *testEVMApp) EvmCreateAccessListAt(_ context.Context, msg *core.Message, block abevm.EvmBlockHeader) (ethtypes.AccessList, *core.ExecutionResult, error) {
	app.gotMsg, app.gotHeader = msg, block
	return testAccessList, testExecutionResult, nil
}

func (app *testEVMApp) EvmCommittedNonce(common.Address) uint64 { return 6 }

func (app *testEVMApp) EvmChainID() abevm.ChainID           { return 713700 }
func (app *testEVMApp) EvmChainConfig() *params.ChainConfig { return testChainConfig }
func (app *testEVMApp) EvmBaseFee() *big.Int                { return testBaseFee }
func (app *testEVMApp) EvmNextBaseFee() *big.Int            { return testNextBaseFee }
func (app *testEVMApp) EvmGasLimit() uint64                 { return 35_000_000 }
func (app *testEVMApp) EvmMinGasPrice() *big.Int            { return testMinGasPrice }

func (app *testEVMApp) EvmBlockContext(block abevm.EvmBlockHeader, _ vm.StateDB) (vm.BlockContext, error) {
	app.gotHeader = block
	return vm.BlockContext{BlockNumber: new(big.Int).SetUint64(uint64(block.Height))}, nil
}

func (app *testEVMApp) EvmStateAt(_ context.Context, height utils.Option[abevm.EvmHeight]) (*abevm.StateHandle, error) {
	app.gotHeight = height
	return abevm.NewStateHandle(&testStateDB{}, func() { app.released++ }), nil
}

func (app *testEVMApp) EvmStateBeforeTx(_ context.Context, block abevm.EvmBlockHeader, txs []abevm.RawTx) (*abevm.StateHandle, error) {
	app.gotHeader, app.gotTxs = block, txs
	return abevm.NewStateHandle(&testStateDB{}, func() { app.released++ }), nil
}

func TestEvmCommittedNonce(t *testing.T) {
	addr := common.Address{7}
	evm := NewProxy(&testEVMApp{})
	require.Equal(t, uint64(6), evm.EvmCommittedNonce(addr))
}

func TestEVMProxyDelegatesToTheApplication(t *testing.T) {
	// Setup: an Application wrapped by the proxy.
	app := &testEVMApp{}
	evm := NewProxy(app)
	msg := &core.Message{GasLimit: 21_000}

	t.Run("call", func(t *testing.T) {
		// Test: EvmCall.
		got, err := evm.EvmCall(t.Context(), msg, testOverrides)

		// Verify: the app's result is returned for the message passed in.
		require.NoError(t, err)
		require.True(t, testExecutionResult == got)
		require.True(t, msg == app.gotMsg)
		require.Equal(t, testOverrides, app.gotOverrides)
	})

	t.Run("estimate gas", func(t *testing.T) {
		// Test: EvmEstimateGas with a gas cap.
		got, revert, err := evm.EvmEstimateGas(t.Context(), msg, 10_000_000, testOverrides)

		// Verify: the app's estimate and revert data are returned for the message and cap.
		require.NoError(t, err)
		require.Equal(t, uint64(21_000), got)
		require.Equal(t, []byte{0x01}, revert)
		require.True(t, msg == app.gotMsg)
		require.Equal(t, testOverrides, app.gotOverrides)
		require.Equal(t, uint64(10_000_000), app.gotGasCap)
	})

	t.Run("past block call", func(t *testing.T) {
		block := abevm.EvmBlockHeader{Height: 5, Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(0, 123_000_000_456))), ParentHash: common.Hash{9}, BaseFee: *uint256.NewInt(10)}

		// Test: EvmCallAt.
		got, err := evm.EvmCallAt(t.Context(), msg, block, testOverrides)

		// Verify: the app's result is returned for the message and block passed in, whose mix digest is
		// its PREVRANDAO.
		require.NoError(t, err)
		require.True(t, testExecutionResult == got)
		require.True(t, msg == app.gotMsg)
		require.Equal(t, testOverrides, app.gotOverrides)
		require.Equal(t, block, app.gotHeader)
	})

	t.Run("past block gas estimate", func(t *testing.T) {
		block := abevm.EvmBlockHeader{Height: 6}

		// Test: EvmEstimateGasAt with a gas cap.
		got, revert, err := evm.EvmEstimateGasAt(t.Context(), msg, 9_000_000, block, testOverrides)

		// Verify: the app's estimate and revert data are returned for the message, cap and block.
		require.NoError(t, err)
		require.Equal(t, uint64(22_000), got)
		require.Equal(t, []byte{0x02}, revert)
		require.True(t, msg == app.gotMsg)
		require.Equal(t, testOverrides, app.gotOverrides)
		require.Equal(t, uint64(9_000_000), app.gotGasCap)
		require.Equal(t, block, app.gotHeader)
	})

	t.Run("estimate gas after calls", func(t *testing.T) {
		// Test: EvmEstimateGasAfterCalls with one prior call and a gas cap.
		calls := []*core.Message{{GasLimit: 30_000}}
		got, revert, err := evm.EvmEstimateGasAfterCalls(t.Context(), calls, msg, 10_000_000, testOverrides)

		// Verify: the app's estimate and revert data are returned for the calls, message and cap.
		require.NoError(t, err)
		require.Equal(t, uint64(42_000), got)
		require.Equal(t, []byte{0x02}, revert)
		require.Equal(t, calls, app.gotCalls)
		require.True(t, msg == app.gotMsg)
		require.Equal(t, testOverrides, app.gotOverrides)
		require.Equal(t, uint64(10_000_000), app.gotGasCap)
	})

	t.Run("past block estimate gas after calls", func(t *testing.T) {
		block := abevm.EvmBlockHeader{Height: 7}
		calls := []*core.Message{{GasLimit: 30_000}}

		// Test: EvmEstimateGasAfterCallsAt with one prior call and a gas cap.
		got, revert, err := evm.EvmEstimateGasAfterCallsAt(t.Context(), calls, msg, 10_000_000, block, testOverrides)

		// Verify: the app's estimate and revert data are returned for the calls, message, cap and block.
		require.NoError(t, err)
		require.Equal(t, uint64(43_000), got)
		require.Equal(t, []byte{0x03}, revert)
		require.Equal(t, calls, app.gotCalls)
		require.True(t, msg == app.gotMsg)
		require.Equal(t, testOverrides, app.gotOverrides)
		require.Equal(t, uint64(10_000_000), app.gotGasCap)
		require.Equal(t, block, app.gotHeader)
	})

	t.Run("create access list", func(t *testing.T) {
		// Test: EvmCreateAccessList.
		accessList, result, err := evm.EvmCreateAccessList(t.Context(), msg)

		// Verify: the app's access list and result are returned for the message passed in.
		require.NoError(t, err)
		require.Equal(t, testAccessList, accessList)
		require.True(t, testExecutionResult == result)
		require.True(t, msg == app.gotMsg)
	})

	t.Run("past block create access list", func(t *testing.T) {
		block := abevm.EvmBlockHeader{Height: 8}

		// Test: EvmCreateAccessListAt.
		accessList, result, err := evm.EvmCreateAccessListAt(t.Context(), msg, block)

		// Verify: the app's access list and result are returned for the message and block passed in.
		require.NoError(t, err)
		require.Equal(t, testAccessList, accessList)
		require.True(t, testExecutionResult == result)
		require.True(t, msg == app.gotMsg)
		require.Equal(t, block, app.gotHeader)
	})

	t.Run("execution parameters", func(t *testing.T) {
		// Verify: chain ID, chain config, base fees, gas limit and min gas price come from the app.
		require.Equal(t, abevm.ChainID(713700), evm.EvmChainID())
		require.True(t, testChainConfig == evm.EvmChainConfig())
		require.True(t, testBaseFee == evm.EvmBaseFee())
		require.True(t, testNextBaseFee == evm.EvmNextBaseFee())
		require.Equal(t, uint64(35_000_000), evm.EvmGasLimit())
		require.True(t, testMinGasPrice == evm.EvmMinGasPrice())
	})

	t.Run("trace reads", func(t *testing.T) {
		block := abevm.EvmBlockHeader{Height: 5, Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(0, 123_000_000_456))), ParentHash: common.Hash{9}}
		txs := []abevm.RawTx{{1}, {2}}

		// Test: the block context, the state after a block, and the state before a transaction.
		blockCtx, err := evm.EvmBlockContext(block, nil)
		require.NoError(t, err)
		_, release, err := evm.EvmStateAt(t.Context(), utils.Some(abevm.EvmHeight(4)))
		require.NoError(t, err)
		require.NotNil(t, release)
		release()
		require.Equal(t, utils.Some(abevm.EvmHeight(4)), app.gotHeight)
		_, release, err = evm.EvmStateBeforeTx(t.Context(), block, txs)

		// Verify: each is the app's answer for the arguments passed in.
		require.NoError(t, err)
		require.NotNil(t, release)
		require.Equal(t, uint64(block.Height), blockCtx.BlockNumber.Uint64())
		require.Equal(t, block, app.gotHeader)
		require.Equal(t, txs, app.gotTxs)
		release()
		require.Equal(t, 2, app.released)
	})
}

type testStateDB struct{ vm.SeiStateDB }
