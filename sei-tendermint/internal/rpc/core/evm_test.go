package core

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethcore "github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/ethereum/go-ethereum/export"
	"github.com/ethereum/go-ethereum/params"

	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// testEVMApp answers every abevm.Application method with a fixed value and
// records the arguments it was called with.
type testEVMApp struct {
	abevm.Application
	gotMsg       *ethcore.Message
	gotCalls     []*ethcore.Message
	gotGasCap    uint64
	gotHeader    abevm.EvmBlockHeader
	gotHeight    int64
	gotTxs       []abevm.RawTx
	gotOverrides abevm.CallOverrides
}

var _ abevm.Application = (*testEVMApp)(nil)

var (
	testExecutionResult = &ethcore.ExecutionResult{ReturnData: []byte{0x2a}}
	testAccessList      = ethtypes.AccessList{{Address: common.Address{0x01}, StorageKeys: []common.Hash{{0x02}}}}
	testChainConfig     = &params.ChainConfig{ChainID: big.NewInt(713700)}
	testBaseFee         = big.NewInt(7)
	testNextBaseFee     = big.NewInt(8)
	testMinGasPrice     = big.NewInt(1_000_000_000)
	testOverrides       = abevm.CallOverrides{State: export.StateOverride{common.Address{1}: {}}}
)

func (app *testEVMApp) EvmCall(_ context.Context, msg *ethcore.Message, overrides abevm.CallOverrides) (*ethcore.ExecutionResult, error) {
	app.gotOverrides = overrides
	app.gotMsg = msg
	return testExecutionResult, nil
}

func (app *testEVMApp) EvmEstimateGas(_ context.Context, msg *ethcore.Message, gasCap uint64, overrides abevm.CallOverrides) (uint64, []byte, error) {
	app.gotOverrides = overrides
	app.gotMsg, app.gotGasCap = msg, gasCap
	return 21_000, []byte{0x01}, nil
}

func (app *testEVMApp) EvmCallAt(_ context.Context, msg *ethcore.Message, block abevm.EvmBlockHeader, overrides abevm.CallOverrides) (*ethcore.ExecutionResult, error) {
	app.gotOverrides = overrides
	app.gotMsg, app.gotHeader = msg, block
	return testExecutionResult, nil
}

func (app *testEVMApp) EvmEstimateGasAt(_ context.Context, msg *ethcore.Message, gasCap uint64, block abevm.EvmBlockHeader, overrides abevm.CallOverrides) (uint64, []byte, error) {
	app.gotOverrides = overrides
	app.gotMsg, app.gotGasCap, app.gotHeader = msg, gasCap, block
	return 22_000, []byte{0x02}, nil
}

func (app *testEVMApp) EvmEstimateGasAfterCalls(_ context.Context, calls []*ethcore.Message, msg *ethcore.Message, gasCap uint64, overrides abevm.CallOverrides) (uint64, []byte, error) {
	app.gotOverrides = overrides
	app.gotCalls, app.gotMsg, app.gotGasCap = calls, msg, gasCap
	return 42_000, []byte{0x02}, nil
}

func (app *testEVMApp) EvmEstimateGasAfterCallsAt(_ context.Context, calls []*ethcore.Message, msg *ethcore.Message, gasCap uint64, block abevm.EvmBlockHeader, overrides abevm.CallOverrides) (uint64, []byte, error) {
	app.gotOverrides = overrides
	app.gotCalls, app.gotMsg, app.gotGasCap, app.gotHeader = calls, msg, gasCap, block
	return 43_000, []byte{0x03}, nil
}

func (app *testEVMApp) EvmCreateAccessList(_ context.Context, msg *ethcore.Message) (ethtypes.AccessList, *ethcore.ExecutionResult, error) {
	app.gotMsg = msg
	return testAccessList, testExecutionResult, nil
}

func (app *testEVMApp) EvmCreateAccessListAt(_ context.Context, msg *ethcore.Message, block abevm.EvmBlockHeader) (ethtypes.AccessList, *ethcore.ExecutionResult, error) {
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
	app.gotHeight = int64(height.OrPanic("expected a height"))
	return abevm.NewStateHandle(&testStateDB{}, func() {}), nil
}

func (app *testEVMApp) EvmStateBeforeTx(_ context.Context, block abevm.EvmBlockHeader, txs []abevm.RawTx) (*abevm.StateHandle, error) {
	app.gotHeader, app.gotTxs = block, txs
	return abevm.NewStateHandle(&testStateDB{}, func() {}), nil
}

func TestGigaRPCBackendServesTheApplication(t *testing.T) {
	// Setup: a GigaRPCBackend around a proxied EVMApplication, as node startup builds it.
	app := &testEVMApp{}
	evm := abevm.NewProxy(app)
	env := &GigaRPCBackend{Proxy: evm}
	msg := &ethcore.Message{GasLimit: 21_000}

	t.Run("call", func(t *testing.T) {
		// Test: EvmCall.
		got, err := env.EvmCall(t.Context(), msg, testOverrides)

		// Verify: the app's result is returned for the message passed in.
		require.NoError(t, err)
		require.Equal(t, testExecutionResult, got)
		require.Equal(t, msg, app.gotMsg)
		require.Equal(t, abevm.CallOverrides(testOverrides), app.gotOverrides)
	})

	t.Run("estimate gas", func(t *testing.T) {
		// Test: EvmEstimateGas with a gas cap.
		got, revert, err := env.EvmEstimateGas(t.Context(), msg, 10_000_000, testOverrides)

		// Verify: the app's estimate and revert data are returned for the message and cap.
		require.NoError(t, err)
		require.Equal(t, uint64(21_000), got)
		require.Equal(t, []byte{0x01}, revert)
		require.Equal(t, msg, app.gotMsg)
		require.Equal(t, abevm.CallOverrides(testOverrides), app.gotOverrides)
		require.Equal(t, uint64(10_000_000), app.gotGasCap)
	})

	t.Run("past block call", func(t *testing.T) {
		block := abevm.EvmBlockHeader{Height: 5}

		// Test: EvmCallAt.
		got, err := env.EvmCallAt(t.Context(), msg, block, testOverrides)

		// Verify: the app's result is returned for the message and block passed in.
		require.NoError(t, err)
		require.Equal(t, testExecutionResult, got)
		require.Equal(t, msg, app.gotMsg)
		require.Equal(t, testOverrides, app.gotOverrides)
		require.Equal(t, block, app.gotHeader)
	})

	t.Run("past block gas estimate", func(t *testing.T) {
		block := abevm.EvmBlockHeader{Height: 6}

		// Test: EvmEstimateGasAt with a gas cap.
		got, revert, err := env.EvmEstimateGasAt(t.Context(), msg, 9_000_000, block, testOverrides)

		// Verify: the app's estimate and revert data are returned for the message, cap and block.
		require.NoError(t, err)
		require.Equal(t, uint64(22_000), got)
		require.Equal(t, []byte{0x02}, revert)
		require.Equal(t, msg, app.gotMsg)
		require.Equal(t, abevm.CallOverrides(testOverrides), app.gotOverrides)
		require.Equal(t, uint64(9_000_000), app.gotGasCap)
		require.Equal(t, block, app.gotHeader)
	})

	t.Run("estimate gas after calls", func(t *testing.T) {
		// Test: EvmEstimateGasAfterCalls with one prior call and a gas cap.
		calls := []*ethcore.Message{{GasLimit: 30_000}}
		got, revert, err := env.EvmEstimateGasAfterCalls(t.Context(), calls, msg, 10_000_000, testOverrides)

		// Verify: the app's estimate and revert data are returned for the calls, message and cap.
		require.NoError(t, err)
		require.Equal(t, uint64(42_000), got)
		require.Equal(t, []byte{0x02}, revert)
		require.Equal(t, calls, app.gotCalls)
		require.Equal(t, msg, app.gotMsg)
		require.Equal(t, abevm.CallOverrides(testOverrides), app.gotOverrides)
		require.Equal(t, uint64(10_000_000), app.gotGasCap)
	})

	t.Run("past block estimate gas after calls", func(t *testing.T) {
		block := abevm.EvmBlockHeader{Height: 7}
		calls := []*ethcore.Message{{GasLimit: 30_000}}

		// Test: EvmEstimateGasAfterCallsAt with one prior call and a gas cap.
		got, revert, err := env.EvmEstimateGasAfterCallsAt(t.Context(), calls, msg, 10_000_000, block, testOverrides)

		// Verify: the app's estimate and revert data are returned for the calls, message, cap and block.
		require.NoError(t, err)
		require.Equal(t, uint64(43_000), got)
		require.Equal(t, []byte{0x03}, revert)
		require.Equal(t, calls, app.gotCalls)
		require.Equal(t, msg, app.gotMsg)
		require.Equal(t, abevm.CallOverrides(testOverrides), app.gotOverrides)
		require.Equal(t, uint64(10_000_000), app.gotGasCap)
		require.Equal(t, block, app.gotHeader)
	})

	t.Run("create access list", func(t *testing.T) {
		// Test: EvmCreateAccessList.
		accessList, result, err := env.EvmCreateAccessList(t.Context(), msg)

		// Verify: the app's access list and result are returned for the message passed in.
		require.NoError(t, err)
		require.Equal(t, testAccessList, accessList)
		require.Equal(t, testExecutionResult, result)
		require.Equal(t, msg, app.gotMsg)
	})

	t.Run("past block create access list", func(t *testing.T) {
		block := abevm.EvmBlockHeader{Height: 8}

		// Test: EvmCreateAccessListAt.
		accessList, result, err := env.EvmCreateAccessListAt(t.Context(), msg, block)

		// Verify: the app's access list and result are returned for the message and block passed in.
		require.NoError(t, err)
		require.Equal(t, testAccessList, accessList)
		require.Equal(t, testExecutionResult, result)
		require.Equal(t, msg, app.gotMsg)
		require.Equal(t, block, app.gotHeader)
	})

	t.Run("execution parameters", func(t *testing.T) {
		// Test: the chain ID, chain config, base fee, gas limit and min gas price accessors.
		chainID := env.EvmChainID()
		chainConfig := env.EvmChainConfig()
		baseFee := env.EvmBaseFee()
		gasLimit := env.EvmGasLimit()
		minGasPrice := env.EvmMinGasPrice()

		// Verify: each returns the app's value.
		require.Equal(t, abevm.ChainID(713700), chainID)
		require.Equal(t, testChainConfig, chainConfig)
		require.Equal(t, testBaseFee, baseFee)
		require.Equal(t, uint64(35_000_000), gasLimit)
		require.Equal(t, testMinGasPrice, minGasPrice)
	})

	t.Run("trace reads", func(t *testing.T) {
		block := abevm.EvmBlockHeader{Height: 5}
		txs := []abevm.RawTx{{1}, {2}}

		// Test: the block context, the state after a block, and the state before a transaction.
		blockCtx, blockCtxErr := env.EvmBlockContext(block, nil)
		_, releaseAt, stateAtErr := env.EvmStateAt(t.Context(), utils.Some[abevm.EvmHeight](4))
		gotHeight := app.gotHeight
		_, releaseBefore, stateBeforeErr := env.EvmStateBeforeTx(t.Context(), block, txs)

		// Verify: each is the app's answer for the arguments passed in.
		require.NoError(t, blockCtxErr)
		require.Equal(t, uint64(block.Height), blockCtx.BlockNumber.Uint64())
		require.NoError(t, stateAtErr)
		require.True(t, releaseAt != nil)
		require.Equal(t, int64(4), gotHeight)
		require.NoError(t, stateBeforeErr)
		require.True(t, releaseBefore != nil)
		require.Equal(t, block, app.gotHeader)
		require.Equal(t, txs, app.gotTxs)
	})
}

// A GigaRPCBackend with no Receipts answers every receipt and log read with
// receiptdb.ErrNotConfigured, or the equivalent not-yet-indexed value, rather than panicking.
func TestGigaRPCBackendReceiptMethodsWithoutAReceiptStore(t *testing.T) {
	backend := GigaRPCBackend{}

	_, err := backend.GetReceipt(t.Context(), common.Hash{1})
	require.ErrorIs(t, err, receiptdb.ErrNotConfigured)

	_, err = backend.GetBlockReceipts(1)
	require.ErrorIs(t, err, receiptdb.ErrNotConfigured)

	_, err = backend.GetBlockStats(t.Context(), 1)
	require.ErrorIs(t, err, receiptdb.ErrNotConfigured)

	require.False(t, backend.LatestReceiptVersion().IsPresent())
	require.Equal(t, abevm.EvmHeight(0), backend.EarliestReceiptVersion())
	require.Equal(t, abevm.EvmHeight(0), backend.ReceiptHead().Load())

	_, err = backend.FilterLogs(t.Context(), 0, 1, filters.FilterCriteria{}, nil)
	require.ErrorIs(t, err, receiptdb.ErrNotConfigured)
}

type testStateDB struct{ vm.SeiStateDB }
