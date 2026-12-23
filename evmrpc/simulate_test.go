package evmrpc_test

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/big"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/export"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/sei-protocol/sei-chain/app"
	"github.com/sei-protocol/sei-chain/app/legacyabci"
	"github.com/sei-protocol/sei-chain/evmrpc"
	"github.com/sei-protocol/sei-chain/example/contracts/simplestorage"
	bam "github.com/sei-protocol/sei-chain/sei-cosmos/baseapp"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	cosmostestutil "github.com/sei-protocol/sei-chain/sei-cosmos/testutil"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	txtypes "github.com/sei-protocol/sei-chain/sei-cosmos/types/tx"
	banktypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/bank/types"
	govtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/gov/types"
	dbtypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/bytes"
	tenderminttypes "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
	testkeeper "github.com/sei-protocol/sei-chain/testutil/keeper"
	"github.com/sei-protocol/sei-chain/x/evm/state"
	"github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/sei-protocol/sei-chain/x/evm/types/ethtx"
	"github.com/stretchr/testify/require"
	dbm "github.com/tendermint/tm-db"
	"google.golang.org/protobuf/encoding/protowire"
)

func primeReceiptStore(t *testing.T, store receiptdb.ReceiptStore, latest int64) {
	t.Helper()
	require.NoError(t, pinReceiptVersions(store, latest))
}

// bcAlwaysFailClient fails every Block call (header resolution uses a single block fetch).
type bcAlwaysFailClient struct{ *MockClient }

func (bc bcAlwaysFailClient) Block(ctx context.Context, h *int64) (*coretypes.ResultBlock, error) {
	return nil, fmt.Errorf("fail bc")
}

func TestEstimateGas(t *testing.T) {
	Ctx = Ctx.WithBlockHeight(1)
	// transfer
	_, from := testkeeper.MockAddressPair()
	_, to := testkeeper.MockAddressPair()
	txArgs := map[string]any{
		"from":    from.Hex(),
		"to":      to.Hex(),
		"value":   "0x10",
		"nonce":   "0x1",
		"chainId": fmt.Sprintf("%#x", EVMKeeper.ChainID(Ctx)),
	}
	amts := sdk.NewCoins(sdk.NewCoin(EVMKeeper.GetBaseDenom(Ctx), sdk.NewInt(20)))
	EVMKeeper.BankKeeper().MintCoins(Ctx, types.ModuleName, amts)
	EVMKeeper.BankKeeper().SendCoinsFromModuleToAccount(Ctx, types.ModuleName, sdk.AccAddress(from[:]), amts)
	resObj := sendRequestGood(t, "estimateGas", txArgs, nil, map[string]any{})
	result := resObj["result"].(string)
	require.Equal(t, "0x5208", result) // 21000
	resObj = sendRequestGood(t, "estimateGas", txArgs, "latest", map[string]any{})
	result = resObj["result"].(string)
	require.Equal(t, "0x5208", result) // 21000
	resObj = sendRequestGood(t, "estimateGas", txArgs, "0x1", map[string]any{})
	result = resObj["result"].(string)
	require.Equal(t, "0x5208", result) // 21000

	// contract call
	_, contractAddr := testkeeper.MockAddressPair()
	code, err := os.ReadFile("../example/contracts/simplestorage/SimpleStorage.bin")
	require.Nil(t, err)
	bz, err := hex.DecodeString(string(code))
	require.Nil(t, err)
	abi, err := simplestorage.SimplestorageMetaData.GetAbi()
	require.Nil(t, err)
	input, err := abi.Pack("set", big.NewInt(20))
	require.Nil(t, err)
	EVMKeeper.SetCode(Ctx, contractAddr, bz)
	txArgs = map[string]any{
		"from":    from.Hex(),
		"to":      contractAddr.Hex(),
		"value":   "0x0",
		"nonce":   "0x2",
		"chainId": fmt.Sprintf("%#x", EVMKeeper.ChainID(Ctx)),
		"input":   fmt.Sprintf("%#x", input),
	}
	resObj = sendRequestGood(t, "estimateGas", txArgs, nil, map[string]any{})
	result = resObj["result"].(string)
	require.Equal(t, "0x54ac", result) // 21497

	Ctx = Ctx.WithBlockHeight(8)
}

func TestChainConfigReflectsSstoreParam(t *testing.T) {
	testApp := app.Setup(t, false, false, false)
	baseCtx := testApp.GetContextForDeliverTx([]byte{})

	oldCtx, _ := baseCtx.CacheContext()
	oldCtx = oldCtx.WithBlockHeight(100).WithIsTracing(true)

	newCtx, _ := baseCtx.CacheContext()
	newCtx = newCtx.WithBlockHeight(200).WithIsTracing(true)
	params := testApp.EvmKeeper.GetParams(newCtx)
	params.SeiSstoreSetGasEip2200 = 72000
	testApp.EvmKeeper.SetParams(newCtx, params)
	primeReceiptStore(t, testApp.EvmKeeper.ReceiptStore(), newCtx.BlockHeight())

	oldHeight := oldCtx.BlockHeight()
	ctxProvider := func(height int64) sdk.Context {
		switch {
		case height == evmrpc.LatestCtxHeight:
			return newCtx
		case height >= newCtx.BlockHeight():
			return newCtx
		case height == oldHeight:
			return oldCtx
		default:
			return newCtx
		}
	}

	encodingCfg := app.MakeEncodingConfig()
	tmClient := &MockClient{}
	watermarks := evmrpc.NewWatermarkManager(tmClient, ctxProvider, nil, testApp.EvmKeeper.ReceiptStore())
	backend := evmrpc.NewBackend(
		ctxProvider,
		&testApp.EvmKeeper,
		legacyabci.BeginBlockKeepers{},
		func(int64) client.TxConfig { return encodingCfg.TxConfig },
		tmClient,
		&SConfig,
		testApp.BaseApp,
		testApp.TracerAnteHandler,
		evmrpc.NewBlockCache(3000),
		&sync.Mutex{},
		watermarks,
	)

	oldCfg := backend.ChainConfigAtHeight(oldHeight)
	require.NotNil(t, oldCfg.SeiSstoreSetGasEIP2200)
	require.Equal(t, types.DefaultSeiSstoreSetGasEIP2200, *oldCfg.SeiSstoreSetGasEIP2200)

	latestCfg := backend.ChainConfig()
	require.NotNil(t, latestCfg.SeiSstoreSetGasEIP2200)
	require.Equal(t, uint64(72000), *latestCfg.SeiSstoreSetGasEIP2200)
}

func TestEstimateGasAfterCalls(t *testing.T) {
	Ctx = Ctx.WithBlockHeight(1)
	// estimate get after set
	_, from := testkeeper.MockAddressPair()
	amts := sdk.NewCoins(sdk.NewCoin(EVMKeeper.GetBaseDenom(Ctx), sdk.NewInt(20)))
	EVMKeeper.BankKeeper().MintCoins(Ctx, types.ModuleName, amts)
	EVMKeeper.BankKeeper().SendCoinsFromModuleToAccount(Ctx, types.ModuleName, sdk.AccAddress(from[:]), amts)
	_, contractAddr := testkeeper.MockAddressPair()
	code, err := os.ReadFile("../example/contracts/simplestorage/SimpleStorage.bin")
	require.Nil(t, err)
	bz, err := hex.DecodeString(string(code))
	require.Nil(t, err)
	abi, err := simplestorage.SimplestorageMetaData.GetAbi()
	require.Nil(t, err)
	call, err := abi.Pack("set", big.NewInt(20))
	require.Nil(t, err)
	input, err := abi.Pack("get")
	require.Nil(t, err)
	EVMKeeper.SetCode(Ctx, contractAddr, bz)
	txArgs := map[string]any{
		"from":    from.Hex(),
		"to":      contractAddr.Hex(),
		"value":   "0x0",
		"nonce":   "0x2",
		"chainId": fmt.Sprintf("%#x", EVMKeeper.ChainID(Ctx)),
		"input":   fmt.Sprintf("%#x", input),
	}
	callArgs := map[string]any{
		"from":    from.Hex(),
		"to":      contractAddr.Hex(),
		"value":   "0x0",
		"nonce":   "0x2",
		"chainId": fmt.Sprintf("%#x", EVMKeeper.ChainID(Ctx)),
		"input":   fmt.Sprintf("%#x", call),
	}
	resObj := sendRequestGood(t, "estimateGasAfterCalls", txArgs, []any{callArgs}, nil, map[string]any{})
	result := resObj["result"].(string)
	require.Equal(t, "0x536d", result) // 21357 for get

	Ctx = Ctx.WithBlockHeight(8)
}

func TestEstimateGasAfterCallsMaxCalls(t *testing.T) {
	testCtx := Ctx.WithBlockHeight(1)
	ctxProvider := func(height int64) sdk.Context {
		if height == evmrpc.LatestCtxHeight {
			return testCtx.WithIsTracing(true)
		}
		return testCtx.WithBlockHeight(height).WithIsTracing(true)
	}

	const maxCalls = 2
	config := &evmrpc.SimulateConfig{
		GasCap:              1000000,
		EVMTimeout:          5 * time.Second,
		MaxEstimateGasCalls: maxCalls,
	}

	testApp := testkeeper.TestApp(t)
	watermarks := evmrpc.NewWatermarkManager(&MockClient{}, ctxProvider, nil, EVMKeeper.ReceiptStore())
	simAPI := evmrpc.NewSimulationAPI(
		ctxProvider,
		EVMKeeper,
		legacyabci.BeginBlockKeepers{},
		func(int64) client.TxConfig { return TxConfig },
		&MockClient{},
		config,
		testApp.BaseApp,
		testApp.TracerAnteHandler,
		evmrpc.ConnectionTypeHTTP,
		evmrpc.NewBlockCache(3000),
		&sync.Mutex{},
		watermarks,
	)

	_, from := testkeeper.MockAddressPair()
	_, to := testkeeper.MockAddressPair()
	args := export.TransactionArgs{From: &from, To: &to}
	call := export.TransactionArgs{From: &from, To: &to}

	// Over the cap: rejected early with the "too many calls" error.
	oversized := make([]export.TransactionArgs, maxCalls+1)
	for i := range oversized {
		oversized[i] = call
	}
	_, err := simAPI.EstimateGasAfterCalls(t.Context(), args, oversized, nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "too many calls")

	// At the cap: the size guard is passed.
	atCap := make([]export.TransactionArgs, maxCalls)
	for i := range atCap {
		atCap[i] = call
	}
	_, err = simAPI.EstimateGasAfterCalls(t.Context(), args, atCap, nil, nil)
	require.Nil(t, err)
}

func TestCreateAccessList(t *testing.T) {
	Ctx = Ctx.WithBlockHeight(1)

	_, from := testkeeper.MockAddressPair()
	_, contractAddr := testkeeper.MockAddressPair()
	code, err := os.ReadFile("../example/contracts/simplestorage/SimpleStorage.bin")
	require.Nil(t, err)
	bz, err := hex.DecodeString(string(code))
	require.Nil(t, err)
	abi, err := simplestorage.SimplestorageMetaData.GetAbi()
	require.Nil(t, err)
	input, err := abi.Pack("set", big.NewInt(20))
	require.Nil(t, err)
	EVMKeeper.SetCode(Ctx, contractAddr, bz)
	txArgs := map[string]any{
		"from":    from.Hex(),
		"to":      contractAddr.Hex(),
		"value":   "0x0",
		"nonce":   "0x1",
		"chainId": fmt.Sprintf("%#x", EVMKeeper.ChainID(Ctx)),
		"input":   fmt.Sprintf("%#x", input),
	}
	amts := sdk.NewCoins(sdk.NewCoin(EVMKeeper.GetBaseDenom(Ctx), sdk.NewInt(2000000)))
	EVMKeeper.BankKeeper().MintCoins(Ctx, types.ModuleName, amts)
	EVMKeeper.BankKeeper().SendCoinsFromModuleToAccount(Ctx, types.ModuleName, sdk.AccAddress(from[:]), amts)
	resObj := sendRequestGood(t, "createAccessList", txArgs, "latest")
	result := resObj["result"].(map[string]any)
	require.Equal(t, []any{}, result["accessList"]) // the code uses MSTORE which does not trace access list

	resObj = sendRequestBad(t, "createAccessList", txArgs, "0x1")
	result = resObj["error"].(map[string]any)
	require.Equal(t, "error block", result["message"])

	Ctx = Ctx.WithBlockHeight(8)
}

func TestCall(t *testing.T) {
	Ctx = Ctx.WithBlockHeight(1)

	_, from := testkeeper.MockAddressPair()
	_, contractAddr := testkeeper.MockAddressPair()
	code, err := os.ReadFile("../example/contracts/simplestorage/SimpleStorage.bin")
	require.Nil(t, err)
	bz, err := hex.DecodeString(string(code))
	require.Nil(t, err)
	abi, err := simplestorage.SimplestorageMetaData.GetAbi()
	require.Nil(t, err)
	input, err := abi.Pack("set", big.NewInt(20))
	require.Nil(t, err)
	EVMKeeper.SetCode(Ctx, contractAddr, bz)
	txArgs := map[string]any{
		"from":    from.Hex(),
		"to":      contractAddr.Hex(),
		"value":   "0x0",
		"nonce":   "0x2",
		"chainId": fmt.Sprintf("%#x", EVMKeeper.ChainID(Ctx)),
		"input":   fmt.Sprintf("%#x", input),
	}
	resObj := sendRequestGood(t, "call", txArgs, nil, map[string]any{}, map[string]any{})
	result := resObj["result"].(string)
	require.Equal(t, "0x608060405234801561000f575f80fd5b506004361061003f575f3560e01c806360fe47b1146100435780636d4ce63c1461005f5780639c3674fc1461007d575b5f80fd5b61005d6004803603810190610058919061010a565b610087565b005b6100676100c7565b6040516100749190610144565b60405180910390f35b6100856100cf565b005b805f819055507f0de2d86113046b9e8bb6b785e96a6228f6803952bf53a40b68a36dce316218c1816040516100bc9190610144565b60405180910390a150565b5f8054905090565b5f80fd5b5f80fd5b5f819050919050565b6100e9816100d7565b81146100f3575f80fd5b50565b5f81359050610104816100e0565b92915050565b5f6020828403121561011f5761011e6100d3565b5b5f61012c848285016100f6565b91505092915050565b61013e816100d7565b82525050565b5f6020820190506101575f830184610135565b9291505056fea2646970667358221220bb55137839ea2afda11ab2d30ad07fee30bb9438caaa46e30ccd1053ed72439064736f6c63430008150033", result)

	Ctx = Ctx.WithBlockHeight(8)
}

// prevRandaoInitCode is creation code that returns the 32-byte PREVRANDAO value:
// PREVRANDAO PUSH1 0 MSTORE PUSH1 32 PUSH1 0 RETURN.
const prevRandaoInitCode = "0x4460005260206000f3"

// mockBlockPrevRandao is the PREVRANDAO block execution uses for the mock block time,
// keccak256(time.Unix(1696941649, 0).UTC().MarshalBinary()). The mock block carries that time in
// time.Local, so matching it also requires the RPC side to hash the UTC form.
var mockBlockPrevRandao = common.HexToHash("0xa712870f408ce37a9d885e4557b1e014a94aae512d2b2e08c7f0178c665e9b25")

func TestCallPrevRandao(t *testing.T) {
	_, from := testkeeper.MockAddressPair()
	txArgs := map[string]any{
		"from":  from.Hex(),
		"input": prevRandaoInitCode,
	}

	resObj := sendRequestGood(t, "call", txArgs, "latest")
	require.Equal(t, mockBlockPrevRandao.Hex(), resObj["result"])

	override := common.HexToHash("0x01")
	resObj = sendRequestGood(t, "call", txArgs, "latest", map[string]any{}, map[string]any{"prevRandao": override.Hex()})
	require.Equal(t, override.Hex(), resObj["result"], "a prevRandao block override replaces the block's value")
}

func TestBlockMixHashIsPrevRandao(t *testing.T) {
	resObj := sendRequestGood(t, "getBlockByNumber", "0x8", false)
	block := resObj["result"].(map[string]any)
	require.Equal(t, mockBlockPrevRandao.Hex(), block["mixHash"])
}

func TestCallStateOverrideTooManySlots(t *testing.T) {
	Ctx = Ctx.WithBlockHeight(1)
	_, from := testkeeper.MockAddressPair()
	_, to := testkeeper.MockAddressPair()
	txArgs := map[string]any{
		"from":    from.Hex(),
		"to":      to.Hex(),
		"value":   "0x0",
		"nonce":   "0x2",
		"chainId": fmt.Sprintf("%#x", EVMKeeper.ChainID(Ctx)),
	}

	slots := map[string]any{}
	for i := 0; i <= SConfig.MaxStateOverrideSlots; i++ {
		slots[common.BigToHash(big.NewInt(int64(i))).Hex()] = common.Hash{}.Hex()
	}
	overrides := map[string]map[string]any{to.Hex(): {"state": slots}}

	resObj := sendRequestGood(t, "call", txArgs, "latest", overrides)
	errMap := resObj["error"].(map[string]any)
	require.Contains(t, errMap["message"].(string), "too many slots")

	Ctx = Ctx.WithBlockHeight(8)
}

func TestEthCallHighAmount(t *testing.T) {
	Ctx = Ctx.WithBlockHeight(1)
	_, from := testkeeper.MockAddressPair()
	_, to := testkeeper.MockAddressPair()
	txArgs := map[string]any{
		"from":    from.Hex(),
		"to":      to.Hex(),
		"value":   "0x0",
		"nonce":   "0x2",
		"chainId": fmt.Sprintf("%#x", EVMKeeper.ChainID(Ctx)),
	}

	overrides := map[string]map[string]any{
		from.Hex(): {"balance": "0xffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"},
	}
	resObj := sendRequestGood(t, "call", txArgs, "latest", overrides)
	errMap := resObj["error"].(map[string]any)
	result := errMap["message"]
	require.Equal(t, result, "error: balance override overflow")

	Ctx = Ctx.WithBlockHeight(8)
}

func TestNewRevertError(t *testing.T) {
	err := evmrpc.NewRevertError(&core.ExecutionResult{})
	require.NotNil(t, err)
	require.Equal(t, 3, err.ErrorCode())
	require.Equal(t, "0x", err.ErrorData())
}

func TestPreV620UpgradeUsesBaseFeeNil(t *testing.T) {
	// Set up a test context with a height before v6.2.0 upgrade
	// For pacific-1 chain, we need to set a height that's before the v6.2.0 upgrade
	testHeight := int64(1000) // A height before v6.2.0 upgrade

	// Create a new test app to have control over the upgrade keeper
	testApp := app.Setup(t, false, false, false)
	testCtx := testApp.GetContextForDeliverTx([]byte{}).WithBlockHeight(testHeight)

	// Set the chain ID to "pacific-1" to trigger the upgrade check
	testCtx = testCtx.WithChainID("pacific-1")

	// Set the v6.2.0 upgrade height to a height higher than our test height
	// This simulates that the upgrade hasn't happened yet
	v620UpgradeHeight := int64(2000)
	testApp.UpgradeKeeper.SetDone(testCtx.WithBlockHeight(v620UpgradeHeight), "6.2.0")

	// Create a backend with our test context provider
	ctxProvider := func(height int64) sdk.Context {
		if height == evmrpc.LatestCtxHeight {
			height = 3000
		}
		return testCtx.WithBlockHeight(height)
	}

	config := &evmrpc.SimulateConfig{
		GasCap:     10000000,
		EVMTimeout: time.Second * 30,
	}

	primeReceiptStore(t, testApp.EvmKeeper.ReceiptStore(), 3000)
	tmClient := NewMockClientWithLatest(3000)
	watermarks := evmrpc.NewWatermarkManager(tmClient, ctxProvider, nil, testApp.EvmKeeper.ReceiptStore())
	backend := evmrpc.NewBackend(
		ctxProvider,
		&testApp.EvmKeeper,
		legacyabci.BeginBlockKeepers{},
		func(int64) client.TxConfig { return TxConfig },
		tmClient,
		config,
		testApp.BaseApp,
		testApp.TracerAnteHandler,
		evmrpc.NewBlockCache(3000),
		&sync.Mutex{},
		watermarks,
	)

	// Test HeaderByNumber with a height before v6.2.0 upgrade
	header, err := backend.HeaderByNumber(context.Background(), 1000)
	require.NoError(t, err)
	require.NotNil(t, header)
	require.Equal(t, mockBlockPrevRandao, header.MixDigest)

	// For pacific-1 chain before v6.2.0 upgrade, base fee should be nil
	require.Nil(t, header.BaseFee, "Base fee should be nil for pacific-1 chain before v6.2.0 upgrade")

	// Test with a height after v6.2.0 upgrade
	headerAfterUpgrade, err := backend.HeaderByNumber(context.Background(), 2500)
	require.NoError(t, err)
	require.NotNil(t, headerAfterUpgrade)

	// For pacific-1 chain after v6.2.0 upgrade, base fee should not be nil
	require.NotNil(t, headerAfterUpgrade.BaseFee, "Base fee should not be nil for pacific-1 chain after v6.2.0 upgrade")

	// Test with a different chain ID (not pacific-1)
	testCtxDifferentChain := testCtx.WithChainID("test-chain")
	ctxProviderDifferentChain := func(height int64) sdk.Context {
		if height == evmrpc.LatestCtxHeight {
			height = 3000
		}
		return testCtxDifferentChain.WithBlockHeight(height)
	}

	diffTmClient := NewMockClientWithLatest(3000)
	diffWatermarks := evmrpc.NewWatermarkManager(diffTmClient, ctxProviderDifferentChain, nil, testApp.EvmKeeper.ReceiptStore())
	backendDifferentChain := evmrpc.NewBackend(
		ctxProviderDifferentChain,
		&testApp.EvmKeeper,
		legacyabci.BeginBlockKeepers{},
		func(int64) client.TxConfig { return TxConfig },
		diffTmClient,
		config,
		testApp.BaseApp,
		testApp.TracerAnteHandler,
		evmrpc.NewBlockCache(3000),
		&sync.Mutex{},
		diffWatermarks,
	)

	headerDifferentChain, err := backendDifferentChain.HeaderByNumber(context.Background(), 1000)
	require.NoError(t, err)
	require.NotNil(t, headerDifferentChain)

	// For non-pacific-1 chains, base fee should not be nil regardless of upgrade status
	require.NotNil(t, headerDifferentChain.BaseFee, "Base fee should not be nil for non-pacific-1 chains")
}

// Header gasLimit comes from the active SDK ConsensusParams at the block's height.
func TestGasLimitUsesConsensusOrConfig(t *testing.T) {
	testApp := app.Setup(t, false, false, false)
	baseCtx := testApp.GetContextForDeliverTx([]byte{}).WithBlockHeight(1).
		WithConsensusParams(&tenderminttypes.ConsensusParams{Block: &tenderminttypes.BlockParams{MaxGas: 200_000_000}})

	ctxProvider := func(h int64) sdk.Context {
		if h == evmrpc.LatestCtxHeight {
			h = 1
		}
		return baseCtx.WithBlockHeight(h)
	}
	cfg := &evmrpc.SimulateConfig{GasCap: 10_000_000, EVMTimeout: time.Second}

	primeReceiptStore(t, testApp.EvmKeeper.ReceiptStore(), 1)
	tmClient := &MockClient{}
	watermarks := evmrpc.NewWatermarkManager(tmClient, ctxProvider, nil, testApp.EvmKeeper.ReceiptStore())
	backend := evmrpc.NewBackend(ctxProvider, &testApp.EvmKeeper,
		legacyabci.BeginBlockKeepers{},
		func(int64) client.TxConfig { return TxConfig },
		tmClient, cfg, testApp.BaseApp, testApp.TracerAnteHandler, evmrpc.NewBlockCache(3000), &sync.Mutex{}, watermarks)

	header, err := backend.HeaderByNumber(context.Background(), 1)
	require.NoError(t, err)
	require.Equal(t, uint64(200_000_000), header.GasLimit)

	header2, err := backend.HeaderByNumber(context.Background(), 0)
	require.NoError(t, err)
	require.Equal(t, uint64(200_000_000), header2.GasLimit)
}

// Gas-limit fallback tests
func TestGasLimitFallbackToDefault(t *testing.T) {
	testApp := app.Setup(t, false, false, false)
	cfg := &evmrpc.SimulateConfig{GasCap: 20_000_000, EVMTimeout: time.Second}

	// Case 1: ConsensusParams is nil → DefaultBlockGasLimit.
	nilParamsCtx := testApp.GetContextForDeliverTx([]byte{}).WithBlockHeight(1).WithConsensusParams(nil)
	ctxProvider1 := func(h int64) sdk.Context {
		if h == evmrpc.LatestCtxHeight {
			h = 1
		}
		return nilParamsCtx.WithBlockHeight(h)
	}
	primeReceiptStore(t, testApp.EvmKeeper.ReceiptStore(), 1)
	tmClient1 := &MockClient{}
	watermarks1 := evmrpc.NewWatermarkManager(tmClient1, ctxProvider1, nil, testApp.EvmKeeper.ReceiptStore())
	backend1 := evmrpc.NewBackend(ctxProvider1, &testApp.EvmKeeper, legacyabci.BeginBlockKeepers{}, func(int64) client.TxConfig { return TxConfig }, tmClient1, cfg, testApp.BaseApp, testApp.TracerAnteHandler, evmrpc.NewBlockCache(3000), &sync.Mutex{}, watermarks1)
	h1, err := backend1.HeaderByNumber(context.Background(), 1)
	require.NoError(t, err)
	require.Equal(t, uint64(10_000_000), h1.GasLimit) // DefaultBlockGasLimit

	// Case 2: Block fails — resolution errors out entirely.
	baseCtx := testApp.GetContextForDeliverTx([]byte{}).WithBlockHeight(1)
	ctxProvider2 := func(h int64) sdk.Context {
		if h == evmrpc.LatestCtxHeight {
			h = 1
		}
		return baseCtx.WithBlockHeight(h)
	}
	bcClient := &bcAlwaysFailClient{MockClient: &MockClient{}}
	watermarks2 := evmrpc.NewWatermarkManager(bcClient, ctxProvider2, nil, testApp.EvmKeeper.ReceiptStore())
	backend2 := evmrpc.NewBackend(ctxProvider2, &testApp.EvmKeeper, legacyabci.BeginBlockKeepers{}, func(int64) client.TxConfig { return TxConfig }, bcClient, cfg, testApp.BaseApp, testApp.TracerAnteHandler, evmrpc.NewBlockCache(3000), &sync.Mutex{}, watermarks2)
	_, err = backend2.HeaderByNumber(context.Background(), 1)
	require.Error(t, err)
}

// Exercises CurrentHeader: block fetch + getHeader vs fallback when Block RPC fails.
// HeaderByNumber / BlockByNumber cover getHeader with an already-resolved tmBlock.
func TestSimulateBackendBlockResolutionCoverage(t *testing.T) {
	testApp := app.Setup(t, false, false, false)
	baseCtx := testApp.GetContextForDeliverTx([]byte{}).WithBlockHeight(1)
	ctxProvider := func(h int64) sdk.Context {
		if h == evmrpc.LatestCtxHeight {
			return baseCtx
		}
		return baseCtx.WithBlockHeight(h)
	}
	cfg := &evmrpc.SimulateConfig{GasCap: 10_000_000, EVMTimeout: time.Second}
	primeReceiptStore(t, testApp.EvmKeeper.ReceiptStore(), 1)
	tmClient := &MockClient{}
	watermarks := evmrpc.NewWatermarkManager(tmClient, ctxProvider, nil, testApp.EvmKeeper.ReceiptStore())
	backend := evmrpc.NewBackend(ctxProvider, &testApp.EvmKeeper,
		legacyabci.BeginBlockKeepers{}, func(int64) client.TxConfig { return TxConfig },
		tmClient, cfg, testApp.BaseApp, testApp.TracerAnteHandler, evmrpc.NewBlockCache(3000), &sync.Mutex{}, watermarks)

	t.Run("CurrentHeader_fetches_block_then_getHeader", func(t *testing.T) {
		h := backend.CurrentHeader()
		require.NotNil(t, h)
		require.Equal(t, int64(1), h.Number.Int64())
		require.Equal(t, common.BytesToHash(MockBlockID.Hash), h.ParentHash)
	})

	t.Run("CurrentHeader_fallback_gas_limit_when_block_unavailable", func(t *testing.T) {
		bcClient := &bcAlwaysFailClient{MockClient: &MockClient{}}
		wm := evmrpc.NewWatermarkManager(bcClient, ctxProvider, nil, testApp.EvmKeeper.ReceiptStore())
		b2 := evmrpc.NewBackend(ctxProvider, &testApp.EvmKeeper,
			legacyabci.BeginBlockKeepers{}, func(int64) client.TxConfig { return TxConfig },
			bcClient, cfg, testApp.BaseApp, testApp.TracerAnteHandler, evmrpc.NewBlockCache(3000), &sync.Mutex{}, wm)
		h := b2.CurrentHeader()
		require.NotNil(t, h)
		require.Equal(t, int64(1), h.Number.Int64())
		require.Equal(t, uint64(10_000_000), h.GasLimit)
		require.Equal(t, common.Hash{}, h.ParentHash)
	})
}

func TestSimulationAPIRequestLimiter(t *testing.T) {
	const maxConcurrentSimulationCalls = 2

	type testEnv struct {
		simAPI *evmrpc.SimulationAPI
		args   export.TransactionArgs
	}

	// Helper function to create uint64 pointer
	uint64Ptr := func(v uint64) *uint64 { return &v }

	newTestEnv := func(t *testing.T) *testEnv {
		t.Helper()
		// Test setup using a proper context similar to other tests
		testCtx := Ctx.WithBlockHeight(1)

		// Create a simulation API with a very small request limiter to test rate limiting
		ctxProvider := func(height int64) sdk.Context {
			if height == evmrpc.LatestCtxHeight {
				return testCtx.WithIsTracing(true)
			}
			return testCtx.WithBlockHeight(height).WithIsTracing(true)
		}

		// Create a config with a small concurrency limit for reliable testing
		config := &evmrpc.SimulateConfig{
			GasCap:                       1000000,
			EVMTimeout:                   5 * time.Second,
			MaxConcurrentSimulationCalls: maxConcurrentSimulationCalls,
		}

		// Use the existing test app from the global setup
		testApp := testkeeper.TestApp(t)

		watermarks := evmrpc.NewWatermarkManager(&MockClient{}, ctxProvider, nil, EVMKeeper.ReceiptStore())

		// Create simulation API
		simAPI := evmrpc.NewSimulationAPI(
			ctxProvider,
			EVMKeeper,
			legacyabci.BeginBlockKeepers{},
			func(int64) client.TxConfig { return TxConfig },
			&MockClient{},
			config,
			testApp.BaseApp,
			testApp.TracerAnteHandler,
			evmrpc.ConnectionTypeHTTP,
			evmrpc.NewBlockCache(3000),
			&sync.Mutex{},
			watermarks,
		)

		// Setup test data - create addresses and fund account
		_, from := testkeeper.MockAddressPair()
		_, to := testkeeper.MockAddressPair()

		// Fund the account for actual transactions
		amts := sdk.NewCoins(sdk.NewCoin(EVMKeeper.GetBaseDenom(testCtx), sdk.NewInt(2000000)))
		require.NoError(t, EVMKeeper.BankKeeper().MintCoins(testCtx, types.ModuleName, amts))
		require.NoError(t, EVMKeeper.BankKeeper().SendCoinsFromModuleToAccount(testCtx, types.ModuleName, from[:], amts))

		// Convert to export.TransactionArgs for eth_call
		args := export.TransactionArgs{
			From:  &from,
			To:    &to,
			Value: (*hexutil.Big)(big.NewInt(16)),
			Nonce: (*hexutil.Uint64)(uint64Ptr(1)),
		}

		return &testEnv{
			simAPI: simAPI,
			args:   args,
		}
	}
	assertRateLimited := func(t *testing.T, tEnv *testEnv, expected string, invoke func() error) {
		t.Helper()
		release, err := tEnv.simAPI.HoldSimulationSlotsForTest(t.Context(), maxConcurrentSimulationCalls)
		require.NoError(t, err)
		defer release()
		require.EqualError(t, invoke(), expected)
	}

	t.Run("TestEthCallRateLimiting", func(t *testing.T) {
		tEnv := newTestEnv(t)
		assertRateLimited(t, tEnv, "eth_call rejected due to rate limit: server busy", func() error {
			_, err := tEnv.simAPI.Call(t.Context(), tEnv.args, nil, nil, nil)
			return err
		})

		// Test eth_call rate limiting with concurrent requests
		numRequests := 10 // Much more than the limit of 2
		runBurst := func() []error {
			results := make(chan error, numRequests)
			start := make(chan struct{})
			var wg sync.WaitGroup

			// Release all requests at once to maximize contention on the limiter.
			for range numRequests {
				wg.Go(func() {
					<-start
					_, err := tEnv.simAPI.Call(t.Context(), tEnv.args, nil, nil, nil)
					results <- err
				})
			}

			close(start)
			wg.Wait()
			close(results)

			var errors []error
			for err := range results {
				errors = append(errors, err)
			}
			return errors
		}

		// Count successful vs rejected requests
		successCount := 0
		rejectedCount := 0
		for _, err := range runBurst() {
			if err == nil {
				successCount++
			} else if strings.Contains(err.Error(), "eth_call rejected due to rate limit: server busy") {
				rejectedCount++
			} else {
				t.Logf("Unexpected error: %v", err)
			}
		}

		// Calls can serialize before another goroutine holds a slot. The saturated
		// call above covers rejection deterministically; this burst covers the
		// concurrent response outcomes.
		require.Greater(t, successCount, 0, "Should have some successful requests")
		require.Equal(t, numRequests, successCount+rejectedCount, "All requests should be accounted for")

		t.Logf("eth_call rate limiting: %d successful, %d rejected out of %d total", successCount, rejectedCount, numRequests)
	})

	t.Run("TestEstimateGasRateLimiting", func(t *testing.T) {
		tEnv := newTestEnv(t)
		// Test eth_estimateGas rate limiting
		numRequests := 8
		results := make(chan error, numRequests)

		// Start all requests concurrently
		for i := 0; i < numRequests; i++ {
			go func() {
				_, err := tEnv.simAPI.EstimateGas(context.Background(), tEnv.args, nil, nil)
				results <- err
			}()
		}

		// Collect all results
		var errors []error
		for i := 0; i < numRequests; i++ {
			errors = append(errors, <-results)
		}

		// Count successful vs rejected requests
		successCount := 0
		rejectedCount := 0
		for _, err := range errors {
			if err == nil {
				successCount++
			} else if strings.Contains(err.Error(), "eth_estimateGas rejected due to rate limit: server busy") {
				rejectedCount++
			} else {
				t.Logf("Unexpected estimateGas error: %v", err)
			}
		}

		// Under constrained scheduling these requests can serialize and avoid
		// rejections. The stable invariant is that every response is either success or
		// rate-limited. Hence, the assertion for success count instead of rejection
		// count. This makes the testing less flaky/more robust given any limit for
		// parallelism.
		require.Greater(t, successCount, 0, "Should have at least one successful estimateGas request")
		require.Equal(t, numRequests, successCount+rejectedCount, "All estimateGas requests should be accounted for")

		t.Logf("eth_estimateGas rate limiting: %d successful, %d rejected out of %d total", successCount, rejectedCount, numRequests)
	})

	t.Run("TestCreateAccessListRateLimiting", func(t *testing.T) {
		tEnv := newTestEnv(t)
		// Test eth_createAccessList rate limiting
		numRequests := 8
		results := make(chan error, numRequests)

		// Start all requests concurrently
		for i := 0; i < numRequests; i++ {
			go func() {
				_, err := tEnv.simAPI.CreateAccessList(t.Context(), tEnv.args, nil)
				results <- err
			}()
		}

		// Collect all results
		var errors []error
		for i := 0; i < numRequests; i++ {
			errors = append(errors, <-results)
		}

		// Count successful vs rejected requests
		successCount := 0
		rejectedCount := 0
		for _, err := range errors {
			if err == nil {
				successCount++
			} else if strings.Contains(err.Error(), "eth_createAccessList rejected due to rate limit: server busy") {
				rejectedCount++
			} else {
				t.Logf("Unexpected createAccessList error: %v", err)
			}
		}

		// Under constrained scheduling these requests can serialize and avoid
		// rejections. The stable invariant is that every response is either success or
		// rate-limited.
		require.Greater(t, successCount, 0, "Should have at least one successful createAccessList request")
		require.Equal(t, numRequests, successCount+rejectedCount, "All createAccessList requests should be accounted for")

		t.Logf("eth_createAccessList rate limiting: %d successful, %d rejected out of %d total", successCount, rejectedCount, numRequests)
	})

	t.Run("TestEstimateGasAfterCallsRateLimiting", func(t *testing.T) {
		tEnv := newTestEnv(t)
		// Test eth_estimateGasAfterCalls rate limiting
		numRequests := 2
		results := make(chan error, numRequests)

		// Create a simple call to use as a precondition
		callArgs := export.TransactionArgs{
			From:  tEnv.args.From,
			To:    tEnv.args.To,
			Value: (*hexutil.Big)(big.NewInt(8)),
			Nonce: (*hexutil.Uint64)(uint64Ptr(0)),
		}

		// Start all requests concurrently
		for i := 0; i < numRequests; i++ {
			go func() {
				_, err := tEnv.simAPI.EstimateGasAfterCalls(context.Background(), tEnv.args, []export.TransactionArgs{callArgs}, nil, nil)
				results <- err
			}()
		}

		// Collect all results
		var errors []error
		for i := 0; i < numRequests; i++ {
			errors = append(errors, <-results)
		}

		// Count successful vs rejected requests
		successCount := 0
		rejectedCount := 0
		for _, err := range errors {
			if err == nil {
				successCount++
			} else if strings.Contains(err.Error(), "eth_estimateGasAfterCalls rejected due to rate limit: server busy") {
				rejectedCount++
			} else {
				t.Logf("Unexpected estimateGasAfterCalls error: %v", err)
			}
		}

		// Should have no rejections within the rate limiting
		require.Equal(t, rejectedCount, 0, "Should have no rejected estimateGasAfterCalls requests")
		require.Equal(t, numRequests, successCount+rejectedCount, "All estimateGasAfterCalls requests should be accounted for")

		t.Logf("eth_estimateGasAfterCalls rate limiting: %d successful, %d rejected out of %d total", successCount, rejectedCount, numRequests)
	})

	t.Run("TestSequentialRequestsAfterLoad", func(t *testing.T) {
		tEnv := newTestEnv(t)
		numRequests := 10
		results := make(chan error, numRequests)

		for i := 0; i < numRequests; i++ {
			go func() {
				_, err := tEnv.simAPI.Call(context.Background(), tEnv.args, nil, nil, nil)
				results <- err
			}()
		}

		// Wait for all concurrent requests to finish
		for i := 0; i < numRequests; i++ {
			<-results
		}

		// Give a small amount of time for any ongoing operations to complete
		time.Sleep(50 * time.Millisecond)

		// Now send sequential requests and ensure they succeed
		for i := 0; i < 3; i++ {
			_, err := tEnv.simAPI.Call(context.Background(), tEnv.args, nil, nil, nil)
			require.NoError(t, err, "Sequential request %d should succeed after rate limiter recovers", i+1)
		}

		t.Log("Sequential requests after load: all succeeded")
	})

	t.Run("TestDifferentMethodsShareSameLimiter", func(t *testing.T) {
		tEnv := newTestEnv(t)
		assertRateLimited(t, tEnv, "eth_call rejected due to rate limit: server busy", func() error {
			_, err := tEnv.simAPI.Call(t.Context(), tEnv.args, nil, nil, nil)
			return err
		})
		assertRateLimited(t, tEnv, "eth_estimateGas rejected due to rate limit: server busy", func() error {
			_, err := tEnv.simAPI.EstimateGas(t.Context(), tEnv.args, nil, nil)
			return err
		})
	})

	t.Run("TestRateLimitErrorFormat", func(t *testing.T) {
		tEnv := newTestEnv(t)
		assertRateLimited(t, tEnv, "eth_createAccessList rejected due to rate limit: server busy", func() error {
			_, err := tEnv.simAPI.CreateAccessList(t.Context(), tEnv.args, nil)
			return err
		})
	})
}

// fixedBlockClient is a tmClient stub that returns the same ResultBlock for
// every Block(height) call, ignoring the requested height. Lets the test
// pin a specific Block.Header / BlockID combination without dragging in the
// rest of the mock infrastructure.
type fixedBlockClient struct {
	client.Client
	block *coretypes.ResultBlock
}

func (c *fixedBlockClient) EvmNextPendingNonce(common.Address) uint64 {
	return 0
}

func (c *fixedBlockClient) GenesisInitialHeight() int64 {
	return 1
}

func (c *fixedBlockClient) EvmTxByHash(common.Hash) (tmtypes.Tx, bool) {
	return nil, false
}

func (c *fixedBlockClient) Block(_ context.Context, _ *int64) (*coretypes.ResultBlock, error) {
	return c.block, nil
}

func (c *fixedBlockClient) BlockResults(_ context.Context, _ *int64) (*coretypes.ResultBlockResults, error) {
	txResults := make([]*abci.ExecTxResult, len(c.block.Block.Txs))
	for i := range txResults {
		txResults[i] = &abci.ExecTxResult{}
	}
	return &coretypes.ResultBlockResults{
		Height:     c.block.Block.Height,
		TxsResults: txResults,
	}, nil
}

func (c *fixedBlockClient) Status(_ context.Context) (*coretypes.ResultStatus, error) {
	return &coretypes.ResultStatus{
		SyncInfo: coretypes.SyncInfo{
			LatestBlockHeight:   c.block.Block.Height,
			EarliestBlockHeight: 1,
		},
	}, nil
}

func (c *fixedBlockClient) Validators(context.Context, *int64, *int, *int) (*coretypes.ResultValidators, error) {
	return &coretypes.ResultValidators{}, nil
}

// heightBlockClient serves an empty block at every height up to latest.
type heightBlockClient struct {
	fixedBlockClient
	latest int64
}

func (c *heightBlockClient) Block(_ context.Context, height *int64) (*coretypes.ResultBlock, error) {
	h := c.latest
	if height != nil {
		h = *height
	}
	if h > c.latest {
		return nil, fmt.Errorf("height %d is above latest %d", h, c.latest)
	}
	return &coretypes.ResultBlock{
		Block: &tmtypes.Block{Header: mockBlockHeader(h), LastCommit: &tmtypes.Commit{Height: h}},
	}, nil
}

func (c *heightBlockClient) BlockResults(ctx context.Context, height *int64) (*coretypes.ResultBlockResults, error) {
	block, err := c.Block(ctx, height)
	if err != nil {
		return nil, err
	}
	return &coretypes.ResultBlockResults{Height: block.Block.Height}, nil
}

func (c *heightBlockClient) Status(_ context.Context) (*coretypes.ResultStatus, error) {
	return &coretypes.ResultStatus{
		SyncInfo: coretypes.SyncInfo{LatestBlockHeight: c.latest, EarliestBlockHeight: 1},
	}, nil
}

func TestBlockByNumberResolvesLatestToSafeLatest(t *testing.T) {
	const safeLatest = int64(42)

	testApp := app.Setup(t, false, false, false)
	ctx := testApp.GetContextForDeliverTx([]byte{}).WithBlockHeight(safeLatest + 1)
	// The receipt store trails the block store and app state by one block.
	primeReceiptStore(t, testApp.EvmKeeper.ReceiptStore(), safeLatest)
	ctxProvider := func(height int64) sdk.Context {
		if height == evmrpc.LatestCtxHeight {
			return ctx
		}
		return ctx.WithBlockHeight(height)
	}
	tmClient := &heightBlockClient{latest: safeLatest + 1}
	watermarks := evmrpc.NewWatermarkManager(tmClient, ctxProvider, nil, testApp.EvmKeeper.ReceiptStore())
	backend := evmrpc.NewBackend(
		ctxProvider, &testApp.EvmKeeper, legacyabci.BeginBlockKeepers{},
		func(int64) client.TxConfig { return TxConfig }, tmClient, &SConfig,
		testApp.BaseApp, testApp.TracerAnteHandler,
		evmrpc.NewBlockCache(3000), &sync.Mutex{}, watermarks,
	)

	for _, bn := range []rpc.BlockNumber{rpc.LatestBlockNumber, rpc.SafeBlockNumber, rpc.FinalizedBlockNumber, rpc.PendingBlockNumber} {
		ethBlock, err := backend.BlockByNumber(t.Context(), bn)
		require.NoError(t, err, bn.String())
		require.Equal(t, safeLatest, ethBlock.Number().Int64(), bn.String())
	}
}

func TestStateAtBlockReplaysIncrementalTallyActivationAndGapBoundary(t *testing.T) {
	const (
		v67UpgradeHeight = int64(200)
		v68UpgradeHeight = int64(201)
	)

	testApp := app.Setup(t, false, false, false)
	v67UpgradeTime := time.Now().UTC().Add(time.Minute)
	v68UpgradeTime := v67UpgradeTime.Add(time.Second)
	nextBlockTime := v68UpgradeTime.Add(10 * time.Second)
	baseCtx := testApp.BaseApp.NewContext(false, tenderminttypes.Header{
		Height: v67UpgradeHeight - 1,
		Time:   v67UpgradeTime.Add(-time.Second),
	}).WithIsTracing(true).WithClosestUpgradeName("v6.8")
	govStore := baseCtx.KVStore(testApp.GetKey(govtypes.StoreKey))
	govStore.Delete(govtypes.IncrementalTallyEnabledKey)
	govStore.Delete(govtypes.VoteDelegationBackfillCutoffKey)
	govStore.Delete(govtypes.DeadlineBoundaryBlockTimeKey)

	latestCtx := baseCtx.WithIsTracing(false).WithBlockHeight(v68UpgradeHeight + 1).WithBlockTime(nextBlockTime)
	testApp.UpgradeKeeper.SetDone(latestCtx.WithBlockHeight(v67UpgradeHeight), "v6.7")
	testApp.UpgradeKeeper.SetDone(latestCtx.WithBlockHeight(v68UpgradeHeight), "v6.8")
	primeReceiptStore(t, testApp.EvmKeeper.ReceiptStore(), v68UpgradeHeight+1)
	parentCtx := baseCtx
	ctxProvider := func(height int64) sdk.Context {
		if height == evmrpc.LatestCtxHeight {
			return latestCtx
		}
		return parentCtx.WithBlockHeight(height)
	}

	stateAtBlock := func(height int64, blockTime time.Time) *state.DBImpl {
		tmClient := &fixedBlockClient{block: &coretypes.ResultBlock{
			Block: &tmtypes.Block{
				Header:     tmtypes.Header{Height: height, Time: blockTime},
				LastCommit: &tmtypes.Commit{Height: height - 1},
			},
		}}
		watermarks := evmrpc.NewWatermarkManager(tmClient, ctxProvider, nil, testApp.EvmKeeper.ReceiptStore())
		backend := evmrpc.NewBackend(
			ctxProvider,
			&testApp.EvmKeeper,
			testApp.BeginBlockKeepers,
			func(int64) client.TxConfig { return TxConfig },
			tmClient,
			&SConfig,
			testApp.BaseApp,
			testApp.TracerAnteHandler,
			evmrpc.NewBlockCache(3000),
			&sync.Mutex{},
			watermarks,
		)
		block := ethtypes.NewBlock(
			&ethtypes.Header{Number: big.NewInt(height), Time: uint64(blockTime.Unix()), Difficulty: big.NewInt(0)}, //nolint:gosec
			&ethtypes.Body{},
			nil,
			trie.NewStackTrie(nil),
		)
		stateDB, release, err := backend.StateAtBlock(t.Context(), block, nil, true, false)
		require.NoError(t, err)
		t.Cleanup(release)
		return stateDB.(*state.DBImpl)
	}

	v67State := stateAtBlock(v67UpgradeHeight, v67UpgradeTime)
	require.False(t, testApp.GovKeeper.IncrementalTallyEnabled(v67State.Ctx()))

	activationState := stateAtBlock(v68UpgradeHeight, v68UpgradeTime)
	activationCtx := activationState.Ctx()
	require.True(t, testApp.GovKeeper.IncrementalTallyEnabled(activationCtx))
	require.Equal(t, sdk.FormatTimeBytes(v68UpgradeTime), activationCtx.KVStore(testApp.GetKey(govtypes.StoreKey)).Get(govtypes.DeadlineBoundaryBlockTimeKey))
	cutoff, found := testApp.GovKeeper.GetVoteDelegationBackfillCutoff(activationCtx)
	require.True(t, found)
	require.Equal(t, uint64(1), cutoff)

	proposal, err := testApp.GovKeeper.SubmitProposal(activationCtx, govtypes.NewTextProposal("trace", "gap", false))
	require.NoError(t, err)
	testApp.GovKeeper.RemoveFromInactiveProposalQueue(activationCtx, proposal.ProposalId, proposal.DepositEndTime)
	proposal.Status = govtypes.StatusVotingPeriod
	proposal.VotingStartTime = v68UpgradeTime
	proposal.VotingEndTime = v68UpgradeTime.Add(5 * time.Second)
	testApp.GovKeeper.SetProposal(activationCtx, proposal)
	testApp.GovKeeper.InsertActiveProposalQueue(activationCtx, proposal.ProposalId, proposal.VotingEndTime)
	parentCtx = activationCtx

	nextState := stateAtBlock(v68UpgradeHeight+1, nextBlockTime)
	nextStore := nextState.Ctx().KVStore(testApp.GetKey(govtypes.StoreKey))
	require.True(t, nextStore.Has(govtypes.GapTallyBoundaryKey(nextBlockTime)))
}

// TestStateAtBlockRetracesLockedCoinsLookupFromRecordedUpgradeHeights re-traces
// blocks around v6.7 and v6.8 upgrades, recorded at their heights, through the
// app's RPCContextProvider, and requires bank's locked-coins lookup to read the
// account only in blocks whose named upgrade precedes v6.8. Every binary before
// v6.8 made that read. The provider names the first upgrade applied at or after
// a block's parent, so v6.7 blocks from the second after that upgrade on are
// named v6.8 and re-traced without it, as bank's RetracesLockedCoinsLookup
// documents.
func TestStateAtBlockRetracesLockedCoinsLookupFromRecordedUpgradeHeights(t *testing.T) {
	const (
		v67UpgradeHeight = int64(3)
		v68UpgradeHeight = int64(7)
		latestHeight     = v68UpgradeHeight + 1
	)

	testApp := app.Setup(t, false, false, false)
	holder := sdk.AccAddress([]byte("locked_coins_holder_"))
	genesisTime := time.Now().UTC()
	blockTime := func(height int64) time.Time {
		return genesisTime.Add(time.Duration(height) * time.Second)
	}
	for height := int64(1); height <= latestHeight; height++ {
		header := tenderminttypes.Header{ChainID: testApp.ChainID, Height: height, Time: blockTime(height)}
		// Writes made on the commit store before FinalizeBlock land in this height's working hash.
		blockCtx, writeBlock := testApp.NewUncachedContext(false, header).CacheContext()
		switch height {
		case 1:
			testApp.AccountKeeper.SetAccount(blockCtx, testApp.AccountKeeper.NewAccountWithAddress(blockCtx, holder))
		case v67UpgradeHeight:
			testApp.UpgradeKeeper.SetDone(blockCtx, "v6.7")
		case v68UpgradeHeight:
			testApp.UpgradeKeeper.SetDone(blockCtx, "v6.8")
		}
		writeBlock()
		_, err := testApp.FinalizeBlock(t.Context(), &abci.RequestFinalizeBlock{Header: &header})
		require.NoError(t, err)
		_, err = testApp.Commit(t.Context())
		require.NoError(t, err)
	}
	if stateStore, ok := testApp.GetStateStore().(dbtypes.PendingWriteWaiter); ok {
		stateStore.WaitForPendingWrites()
	}
	primeReceiptStore(t, testApp.EvmKeeper.ReceiptStore(), latestHeight)

	stateAtBlock := func(height int64) *state.DBImpl {
		tmClient := &fixedBlockClient{block: &coretypes.ResultBlock{
			Block: &tmtypes.Block{
				Header:     tmtypes.Header{Height: height, Time: blockTime(height)},
				LastCommit: &tmtypes.Commit{Height: height - 1},
			},
		}}
		watermarks := evmrpc.NewWatermarkManager(tmClient, testApp.RPCContextProvider, nil, testApp.EvmKeeper.ReceiptStore())
		backend := evmrpc.NewBackend(
			testApp.RPCContextProvider,
			&testApp.EvmKeeper,
			testApp.BeginBlockKeepers,
			func(int64) client.TxConfig { return TxConfig },
			tmClient,
			&SConfig,
			testApp.BaseApp,
			testApp.TracerAnteHandler,
			evmrpc.NewBlockCache(3000),
			&sync.Mutex{},
			watermarks,
		)
		block := ethtypes.NewBlock(
			&ethtypes.Header{Number: big.NewInt(height), Time: uint64(blockTime(height).Unix()), Difficulty: big.NewInt(0)}, //nolint:gosec
			&ethtypes.Body{},
			nil,
			trie.NewStackTrie(nil),
		)
		stateDB, release, err := backend.StateAtBlock(t.Context(), block, nil, true, false)
		require.NoError(t, err)
		t.Cleanup(release)
		return stateDB.(*state.DBImpl)
	}
	gasConsumedBy := func(ctx sdk.Context, f func(sdk.Context)) sdk.Gas {
		ctx = ctx.WithGasMeter(sdk.NewInfiniteGasMeter(1, 1))
		f(ctx)
		return ctx.GasMeter().GasConsumed()
	}

	for _, tc := range []struct {
		name         string
		height       int64
		upgradeName  string
		readsAccount bool
	}{
		{name: "a block before the v6.7 upgrade", height: v67UpgradeHeight - 1, upgradeName: "v6.7", readsAccount: true},
		{name: "the v6.7 upgrade block", height: v67UpgradeHeight, upgradeName: "v6.7", readsAccount: true},
		{name: "the first block after the v6.7 upgrade", height: v67UpgradeHeight + 1, upgradeName: "v6.7", readsAccount: true},
		// v6.7 executed the next two blocks with the read their traces skip.
		{name: "the second block after the v6.7 upgrade", height: v67UpgradeHeight + 2, upgradeName: "v6.8", readsAccount: false},
		{name: "the last block before the v6.8 upgrade", height: v68UpgradeHeight - 1, upgradeName: "v6.8", readsAccount: false},
		{name: "the v6.8 upgrade block", height: v68UpgradeHeight, upgradeName: "v6.8", readsAccount: false},
		{name: "a block after the v6.8 upgrade", height: v68UpgradeHeight + 1, upgradeName: "v6.8", readsAccount: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := stateAtBlock(tc.height).Ctx()
			require.Equal(t, tc.upgradeName, ctx.ClosestUpgradeName())

			accountRead := gasConsumedBy(ctx, func(ctx sdk.Context) { testApp.AccountKeeper.GetAccount(ctx, holder) })
			require.Positive(t, accountRead)
			var want sdk.Gas
			if tc.readsAccount {
				want = accountRead
			}
			require.Equal(t, want, gasConsumedBy(ctx, func(ctx sdk.Context) { testApp.BankKeeper.LockedCoins(ctx, holder) }))
		})
	}
}

func TestTraceBlockByNumberUsesCompatDecoderForHistoricalCosmosTx(t *testing.T) {
	const (
		blockHeight = int64(42)
		v65Height   = int64(100)
	)

	testApp := app.Setup(t, false, false, false)
	ctx := testApp.GetContextForDeliverTx([]byte{}).WithBlockHeight(v65Height).WithClosestUpgradeName("v6.5")
	testApp.UpgradeKeeper.SetDone(ctx, "v6.5")
	primeReceiptStore(t, testApp.EvmKeeper.ReceiptStore(), v65Height)
	ctxProvider := func(height int64) sdk.Context {
		if height == evmrpc.LatestCtxHeight {
			return ctx
		}
		return ctx.WithBlockHeight(height)
	}

	_, fromAddr := testkeeper.MockAddressPair()
	_, toAddr := testkeeper.MockAddressPair()
	txBuilder := TxConfig.NewTxBuilder()
	require.NoError(t, txBuilder.SetMsgs(banktypes.NewMsgSend(
		sdk.AccAddress(fromAddr.Bytes()),
		sdk.AccAddress(toAddr.Bytes()),
		sdk.NewCoins(sdk.NewCoin("usei", sdk.NewInt(1))),
	)))
	txBz, err := Encoder(txBuilder.GetTx())
	require.NoError(t, err)

	tests := []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{
			name: "memo explicitly encoded as default empty string",
			mutate: func(bodyBytes []byte) []byte {
				return append(bodyBytes, 0x12, 0x00)
			},
		},
		{
			name: "timeout height explicitly encoded as default zero",
			mutate: func(bodyBytes []byte) []byte {
				return append(bodyBytes, 0x18, 0x00)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var raw txtypes.TxRaw
			require.NoError(t, raw.Unmarshal(txBz))
			raw.BodyBytes = tt.mutate(raw.BodyBytes)
			bloatedTxBz, err := raw.Marshal()
			require.NoError(t, err)

			_, err = TxConfig.TxDecoder()(bloatedTxBz)
			require.Error(t, err)
			require.Contains(t, err.Error(), "does not match canonical size")

			makeBlock := func(height int64) *coretypes.ResultBlock {
				return &coretypes.ResultBlock{
					BlockID: tmtypes.BlockID{Hash: bytes.HexBytes(mustHexToBytes("0000000000000000000000000000000000000000000000000000000000000042"))},
					Block: &tmtypes.Block{
						Header: mockBlockHeader(height),
						Data:   tmtypes.Data{Txs: []tmtypes.Tx{bloatedTxBz}},
						LastCommit: &tmtypes.Commit{
							Height: height,
						},
					},
				}
			}
			tmClient := &fixedBlockClient{block: makeBlock(blockHeight)}
			watermarks := evmrpc.NewWatermarkManager(tmClient, ctxProvider, nil, testApp.EvmKeeper.ReceiptStore())
			backend := evmrpc.NewBackend(
				ctxProvider, &testApp.EvmKeeper, legacyabci.BeginBlockKeepers{},
				func(int64) client.TxConfig { return TxConfig }, tmClient, &SConfig,
				testApp.BaseApp, testApp.TracerAnteHandler,
				evmrpc.NewBlockCache(3000), &sync.Mutex{}, watermarks,
			)

			ethBlock, metadata, err := backend.BlockWithTraceMetadataByNumber(context.Background(), rpc.BlockNumber(blockHeight))
			require.NoError(t, err)
			require.Len(t, ethBlock.Transactions(), 0)
			require.Len(t, metadata, 1)
			require.False(t, metadata[0].ShouldIncludeInTraceResult)
			require.NotNil(t, metadata[0].TraceRunnable)

			strictTmClient := &fixedBlockClient{block: makeBlock(v65Height)}
			strictWatermarks := evmrpc.NewWatermarkManager(strictTmClient, ctxProvider, nil, testApp.EvmKeeper.ReceiptStore())
			strictBackend := evmrpc.NewBackend(
				ctxProvider, &testApp.EvmKeeper, legacyabci.BeginBlockKeepers{},
				func(int64) client.TxConfig { return TxConfig }, strictTmClient, &SConfig,
				testApp.BaseApp, testApp.TracerAnteHandler,
				evmrpc.NewBlockCache(3000), &sync.Mutex{}, strictWatermarks,
			)
			_, _, err = strictBackend.BlockWithTraceMetadataByNumber(context.Background(), rpc.BlockNumber(v65Height))
			require.Error(t, err)
			require.Contains(t, err.Error(), "does not match canonical size")
		})
	}
}

func TestTraceBlockByNumberUsesCompatDecoderForHistoricalAuthInfo(t *testing.T) {
	const (
		preV67Height = int64(150)
		v65Height    = int64(100)
		v67Height    = int64(200)
	)

	testApp := app.Setup(t, false, false, false)
	ctx := testApp.GetContextForDeliverTx([]byte{}).WithBlockHeight(v65Height).WithClosestUpgradeName("v6.5")
	testApp.UpgradeKeeper.SetDone(ctx, "v6.5")
	ctx = ctx.WithBlockHeight(v67Height).WithClosestUpgradeName("v6.7")
	testApp.UpgradeKeeper.SetDone(ctx, "v6.7")
	primeReceiptStore(t, testApp.EvmKeeper.ReceiptStore(), v67Height)
	ctxProvider := func(height int64) sdk.Context {
		if height == evmrpc.LatestCtxHeight {
			return ctx
		}
		return ctx.WithBlockHeight(height)
	}

	_, fromAddr := testkeeper.MockAddressPair()
	_, toAddr := testkeeper.MockAddressPair()
	txBuilder := TxConfig.NewTxBuilder()
	require.NoError(t, txBuilder.SetMsgs(banktypes.NewMsgSend(
		sdk.AccAddress(fromAddr.Bytes()),
		sdk.AccAddress(toAddr.Bytes()),
		sdk.NewCoins(sdk.NewCoin("usei", sdk.NewInt(1))),
	)))
	txBuilder.SetGasLimit(127)
	txBz, err := Encoder(txBuilder.GetTx())
	require.NoError(t, err)

	var raw txtypes.TxRaw
	require.NoError(t, raw.Unmarshal(txBz))
	fee := &txtypes.Fee{GasLimit: 127}
	feeBz, err := fee.Marshal()
	require.NoError(t, err)
	extra := protowire.AppendTag(nil, 2, protowire.BytesType)
	extra = protowire.AppendBytes(extra, feeBz)
	raw.AuthInfoBytes = append(raw.AuthInfoBytes, extra...)
	bloatedTxBz, err := raw.Marshal()
	require.NoError(t, err)

	_, err = TxConfig.TxDecoder()(bloatedTxBz)
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not match canonical size")
	require.Contains(t, err.Error(), "auth info")

	makeBlock := func(height int64) *coretypes.ResultBlock {
		return &coretypes.ResultBlock{
			BlockID: tmtypes.BlockID{Hash: bytes.HexBytes(mustHexToBytes("0000000000000000000000000000000000000000000000000000000000000042"))},
			Block: &tmtypes.Block{
				Header: mockBlockHeader(height),
				Data:   tmtypes.Data{Txs: []tmtypes.Tx{bloatedTxBz}},
				LastCommit: &tmtypes.Commit{
					Height: height,
				},
			},
		}
	}

	// v6.5-to-v6.7 window: AuthInfo checks are skipped for tracing.
	compatTmClient := &fixedBlockClient{block: makeBlock(preV67Height)}
	compatWatermarks := evmrpc.NewWatermarkManager(compatTmClient, ctxProvider, nil, testApp.EvmKeeper.ReceiptStore())
	compatBackend := evmrpc.NewBackend(
		ctxProvider, &testApp.EvmKeeper, legacyabci.BeginBlockKeepers{},
		func(int64) client.TxConfig { return TxConfig }, compatTmClient, &SConfig,
		testApp.BaseApp, testApp.TracerAnteHandler,
		evmrpc.NewBlockCache(3000), &sync.Mutex{}, compatWatermarks,
	)
	ethBlock, metadata, err := compatBackend.BlockWithTraceMetadataByNumber(context.Background(), rpc.BlockNumber(preV67Height))
	require.NoError(t, err)
	require.Len(t, ethBlock.Transactions(), 0)
	require.Len(t, metadata, 1)
	require.False(t, metadata[0].ShouldIncludeInTraceResult)
	require.NotNil(t, metadata[0].TraceRunnable)

	// v6.7+: AuthInfo checks are enforced for tracing.
	strictTmClient := &fixedBlockClient{block: makeBlock(v67Height)}
	strictWatermarks := evmrpc.NewWatermarkManager(strictTmClient, ctxProvider, nil, testApp.EvmKeeper.ReceiptStore())
	strictBackend := evmrpc.NewBackend(
		ctxProvider, &testApp.EvmKeeper, legacyabci.BeginBlockKeepers{},
		func(int64) client.TxConfig { return TxConfig }, strictTmClient, &SConfig,
		testApp.BaseApp, testApp.TracerAnteHandler,
		evmrpc.NewBlockCache(3000), &sync.Mutex{}, strictWatermarks,
	)
	_, _, err = strictBackend.BlockWithTraceMetadataByNumber(context.Background(), rpc.BlockNumber(v67Height))
	require.Error(t, err)
	require.Contains(t, err.Error(), "does not match canonical size")
	require.Contains(t, err.Error(), "auth info")
}

// TestBlockByNumberNonTracedTxPassesTxBytes verifies that when BlockByNumber
// produces a TraceRunnable for a non-EVM (Cosmos) transaction, the runnable
// calls DeliverTx with req.Tx populated. An empty req.Tx causes ctx.TxBytes()
// to be nil inside the ante handler, which zeroes out TxSizeCostPerByte gas
// and diverges from what actually happened on-chain.
func TestBlockByNumberNonTracedTxPassesTxBytes(t *testing.T) {
	const blockHeight = int64(42)

	// Build a minimal BaseApp whose sole purpose is to capture ctx.TxBytes()
	// as seen by the ante handler. BaseApp sets ctx.TxBytes = req.Tx before
	// invoking the ante handler, so this is the correct interception point.
	var capturedTxBytes []byte
	minApp := bam.NewBaseApp("test", dbm.NewMemDB(), TxConfig.TxDecoder(), nil, &cosmostestutil.TestAppOpts{})
	minApp.SetAnteHandler(func(ctx sdk.Context, _ sdk.Tx) (sdk.Context, error) {
		capturedTxBytes = ctx.TxBytes()
		return ctx, fmt.Errorf("stop") // short-circuit; we only need ante
	})
	minApp.Seal()

	testApp := app.Setup(t, false, false, false)
	_, fromAddr := testkeeper.MockAddressPair()
	_, toAddr := testkeeper.MockAddressPair()
	txBuilder := TxConfig.NewTxBuilder()
	require.NoError(t, txBuilder.SetMsgs(banktypes.NewMsgSend(
		sdk.AccAddress(fromAddr.Bytes()),
		sdk.AccAddress(toAddr.Bytes()),
		sdk.NewCoins(sdk.NewCoin("usei", sdk.NewInt(1))),
	)))
	rawTx, err := Encoder(txBuilder.GetTx())
	require.NoError(t, err)

	tmBlock := &coretypes.ResultBlock{
		BlockID: tmtypes.BlockID{Hash: bytes.HexBytes(mustHexToBytes("0000000000000000000000000000000000000000000000000000000000000042"))},
		Block: &tmtypes.Block{
			Header:     mockBlockHeader(blockHeight),
			Data:       tmtypes.Data{Txs: []tmtypes.Tx{rawTx}},
			LastCommit: &tmtypes.Commit{Height: blockHeight},
		},
	}
	ctx := testApp.GetContextForDeliverTx([]byte{}).WithBlockHeight(blockHeight)
	ctxProvider := func(height int64) sdk.Context {
		if height == evmrpc.LatestCtxHeight {
			return ctx
		}
		return ctx.WithBlockHeight(height)
	}

	primeReceiptStore(t, testApp.EvmKeeper.ReceiptStore(), blockHeight)
	tmClient := &fixedBlockClient{block: tmBlock}
	watermarks := evmrpc.NewWatermarkManager(tmClient, ctxProvider, nil, testApp.EvmKeeper.ReceiptStore())
	backend := evmrpc.NewBackend(
		ctxProvider, &testApp.EvmKeeper, legacyabci.BeginBlockKeepers{},
		func(int64) client.TxConfig { return TxConfig }, tmClient, &SConfig,
		minApp, testApp.TracerAnteHandler,
		evmrpc.NewBlockCache(3000), &sync.Mutex{}, watermarks,
	)

	_, metadata, err := backend.BlockWithTraceMetadataByNumber(context.Background(), rpc.BlockNumber(blockHeight))
	require.NoError(t, err)
	require.Len(t, metadata, 1)
	require.NotNil(t, metadata[0].TraceRunnable)

	sdkCtx := testApp.GetContextForDeliverTx([]byte(rawTx)).WithBlockHeight(blockHeight)
	stateDB := state.NewDBImpl(sdkCtx, &testApp.EvmKeeper, false)
	metadata[0].TraceRunnable(stateDB)

	require.Equal(t, []byte(rawTx), capturedTxBytes, "DeliverTx must receive the raw tx bytes so ante handler gas charging is faithful to the original execution")
}

// TestGetTransactionUsesBlockIDHash pins down the GetTransaction → blockHash
// contract: callers (notably go-ethereum's tracers.API.TraceTransaction,
// which hands the returned blockHash to BlockByHash for cross-validation)
// must get the BlockID.Hash that the EVM receipt store recorded during
// FinalizeBlock. Two scenarios, each with its own teeth:
//
//   - CometBFT-shaped block: every Header field that contributes to the
//     Merkle root is populated. Subtest asserts the fixture invariant
//     (Header.Hash() == BlockID.Hash) AND that GetTransaction returns
//     that shared value. Catches a regression where the function
//     somehow stops returning a hash at all — the fix is value-
//     equivalent here, but a downstream change that, say, returns the
//     parent hash would still fail.
//   - Autobahn-shaped block: GigaRouter.translateGlobalBlock returns a
//     ResultBlock with a sparse Header (only ChainID/Height/Time set)
//     and BlockID.Hash explicitly carrying the Autobahn block hash.
//     Subtest asserts the fixture invariant (Header.Hash() != BlockID.Hash)
//     AND that GetTransaction returns BlockID.Hash. This is the case
//     the original code got wrong: Header.Hash() recomputes a Merkle
//     root over the sparse fields that doesn't match anything stored,
//     so debug_traceTransaction's blockByNumberAndHash check downstream
//     sends BlockByHash on a wild goose chase and fails with
//     ErrBlockNotFoundByHash.
func TestGetTransactionUsesBlockIDHash(t *testing.T) {
	const txHeight = int64(42)

	mkBlock := func(header tmtypes.Header, blockIDHash []byte, txBz []byte) *coretypes.ResultBlock {
		return &coretypes.ResultBlock{
			BlockID: tmtypes.BlockID{Hash: bytes.HexBytes(blockIDHash)},
			Block: &tmtypes.Block{
				Header: header,
				Data:   tmtypes.Data{Txs: []tmtypes.Tx{txBz}},
				LastCommit: &tmtypes.Commit{
					Height: header.Height,
				},
			},
		}
	}

	// fullHeader is what CometBFT produces — every field populated, so
	// Header.Hash() round-trips through any tendermint-aware consumer.
	fullHeader := mockBlockHeader(txHeight)

	// sparseHeader is what GigaRouter.translateGlobalBlock produces under
	// Autobahn: ChainID / Height / Time only. Header.Hash() over this
	// computes a different value than any stored BlockID.Hash.
	sparseHeader := tmtypes.Header{
		ChainID: "test",
		Height:  txHeight,
		Time:    time.Unix(1696941649, 0),
	}

	// Two distinct hashes so a buggy implementation that picks the wrong
	// source visibly fails — not just "happens to match by coincidence".
	autobahnHash := mustHexToBytes("00000000000000000000000000000000000000000000000000000000000000ab")

	type tcase struct {
		name        string
		header      tmtypes.Header
		blockIDHash []byte
		// fixtureInvariant asserts the structural relationship between
		// Header.Hash() and BlockID.Hash that this scenario simulates,
		// so the test fails loudly if the fixture itself stops
		// representing what it's supposed to.
		fixtureInvariant func(t *testing.T, headerHash, blockIDHash []byte)
	}

	tcases := []tcase{
		{
			name:        "CometBFT (full header)",
			header:      fullHeader,
			blockIDHash: fullHeader.Hash().Bytes(),
			fixtureInvariant: func(t *testing.T, headerHash, blockIDHash []byte) {
				require.Equal(t, headerHash, blockIDHash, "CometBFT shape: full Header.Hash() must equal BlockID.Hash")
			},
		},
		{
			name:        "Autobahn (sparse header)",
			header:      sparseHeader,
			blockIDHash: autobahnHash,
			fixtureInvariant: func(t *testing.T, headerHash, blockIDHash []byte) {
				require.NotEqual(t, headerHash, blockIDHash, "Autobahn shape: sparse Header.Hash() must differ from BlockID.Hash")
			},
		},
	}

	for _, tc := range tcases {
		t.Run(tc.name, func(t *testing.T) {
			tc.fixtureInvariant(t, tc.header.Hash().Bytes(), tc.blockIDHash)
			testApp := app.Setup(t, false, false, false)
			ctx := testApp.GetContextForDeliverTx([]byte{}).WithBlockHeight(txHeight)
			primeReceiptStore(t, testApp.EvmKeeper.ReceiptStore(), txHeight)

			// Build a real tx the test can probe by hash, encoded the same
			// way the real path encodes via b.txConfigProvider.
			_, fromAddr := testkeeper.MockAddressPair()
			_, toAddr := testkeeper.MockAddressPair()
			gp := sdk.NewInt(1)
			amt := sdk.NewInt(1)
			builder := TxConfig.NewTxBuilder()
			msg, err := types.NewMsgEVMTransaction(&ethtx.LegacyTx{
				Nonce:    0,
				GasPrice: &gp,
				GasLimit: 21000,
				To:       toAddr.Hex(),
				Amount:   &amt,
			})
			require.NoError(t, err)
			require.NoError(t, builder.SetMsgs(msg))
			signedTx := builder.GetTx()
			txBz, err := Encoder(signedTx)
			require.NoError(t, err)

			// The receipt is what GetTransaction's first call resolves to
			// the block; index 0 must match the encoded tx position.
			ethTx, _ := msg.AsTransaction()
			require.NotNil(t, ethTx)
			require.NoError(t, testApp.EvmKeeper.MockReceipt(ctx, ethTx.Hash(), &types.Receipt{
				BlockNumber:      uint64(txHeight),
				TransactionIndex: 0,
				From:             fromAddr.Hex(),
				TxHashHex:        ethTx.Hash().Hex(),
			}))

			block := mkBlock(tc.header, tc.blockIDHash, txBz)
			tmClient := &fixedBlockClient{block: block}

			ctxProvider := func(int64) sdk.Context { return ctx }
			watermarks := evmrpc.NewWatermarkManager(tmClient, ctxProvider, nil, testApp.EvmKeeper.ReceiptStore())
			backend := evmrpc.NewBackend(
				ctxProvider, &testApp.EvmKeeper, legacyabci.BeginBlockKeepers{},
				func(int64) client.TxConfig { return TxConfig }, tmClient, &SConfig,
				testApp.BaseApp, testApp.TracerAnteHandler,
				evmrpc.NewBlockCache(3000), &sync.Mutex{}, watermarks,
			)

			found, _, blockHash, blockNumber, idx, err := backend.GetTransaction(context.Background(), ethTx.Hash())
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, uint64(txHeight), blockNumber)
			require.Equal(t, uint64(0), idx)
			// The contract: GetTransaction returns BlockID.Hash (NOT a
			// fresh Header.Hash()).
			require.Equal(t, common.BytesToHash(tc.blockIDHash), blockHash)
		})
	}
}

// TestFailedTxCharged checks that whether the chain charged a block transaction that
// failed before execution follows its receipt where the receipt records it, and where
// its replay failed otherwise, and that a receipt of an executed transaction is refused.
func TestFailedTxCharged(t *testing.T) {
	testApp := app.Setup(t, false, false, false)
	const v67UpgradeHeight = int64(100)
	ctx := testApp.GetContextForDeliverTx([]byte{}).WithBlockHeight(v67UpgradeHeight + 1)
	testApp.UpgradeKeeper.SetDone(ctx.WithBlockHeight(v67UpgradeHeight), "v6.7")
	primeReceiptStore(t, testApp.EvmKeeper.ReceiptStore(), v67UpgradeHeight+1)
	backend := evmrpc.NewBackend(func(int64) sdk.Context { return ctx }, &testApp.EvmKeeper, legacyabci.BeginBlockKeepers{}, func(int64) client.TxConfig { return TxConfig }, nil, &SConfig, testApp.BaseApp, testApp.TracerAnteHandler, evmrpc.NewBlockCache(3000), &sync.Mutex{}, nil)

	afterCharge := fmt.Errorf("%w: have 22600, want 25000", core.ErrFloorDataGas)
	beforeCharge := fmt.Errorf("%w: maxFeePerGas: 1, baseFee: 2", core.ErrFeeCapTooLow)
	for i, tc := range []struct {
		name                string
		height              int64 // block of the receipt, none if zero
		status              uint32
		gasUsed             uint64
		preExecutionFailure bool
		err                 error
		want                bool
		wantErr             bool
	}{
		{name: "marked receipt, failed after the charge", height: v67UpgradeHeight, gasUsed: 22600, preExecutionFailure: true, err: afterCharge, want: true},
		{name: "marked receipt, failed before the charge", height: v67UpgradeHeight, gasUsed: 22600, preExecutionFailure: true, err: beforeCharge, wantErr: true},
		{name: "unmarked receipt since v6.7", height: v67UpgradeHeight, err: afterCharge, want: false},
		{name: "unmarked receipt before v6.7, failed after the charge", height: v67UpgradeHeight - 1, err: afterCharge, want: true},
		{name: "unmarked receipt before v6.7, failed before the charge", height: v67UpgradeHeight - 1, err: beforeCharge, want: false},
		{name: "receipt of an executed transaction", height: v67UpgradeHeight, status: uint32(ethtypes.ReceiptStatusSuccessful), gasUsed: 21000, err: beforeCharge, wantErr: true},
		{name: "receipt of a reverted transaction", height: v67UpgradeHeight - 1, gasUsed: 30000, err: afterCharge, wantErr: true},
		{name: "no receipt, failed after the charge", err: afterCharge, want: true},
		{name: "no receipt, failed before the charge", err: beforeCharge, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hash := common.BigToHash(big.NewInt(int64(i + 1)))
			if tc.height != 0 {
				require.NoError(t, testApp.EvmKeeper.MockReceipt(ctx.WithBlockHeight(tc.height), hash, &types.Receipt{
					TxHashHex:           hash.Hex(),
					BlockNumber:         uint64(tc.height), //nolint:gosec
					Status:              tc.status,
					GasUsed:             tc.gasUsed,
					PreExecutionFailure: tc.preExecutionFailure,
				}))
			}
			charged, err := backend.FailedTxCharged(t.Context(), hash, tc.err)
			if tc.wantErr {
				require.ErrorIs(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, charged)
		})
	}
}
