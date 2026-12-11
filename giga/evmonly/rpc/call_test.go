package rpc

import (
	"context"
	"errors"
	"math/big"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/export"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
)

// revertData ABI-encodes reason the same way a Solidity `require(false, reason)`
// would, i.e. the Error(string) selector followed by the encoded string.
func revertData(reason string) []byte {
	selector := crypto.Keccak256([]byte("Error(string)"))[:4]
	data := []byte(reason)
	offset := make([]byte, 32)
	offset[31] = 32
	length := make([]byte, 32)
	length[31] = byte(len(data)) //nolint:gosec // test-only, reason is short.
	padded := make([]byte, ((len(data)+31)/32)*32)
	copy(padded, data)
	out := append(append([]byte{}, selector...), offset...)
	out = append(out, length...)
	return append(out, padded...)
}

func TestCallHappyPath(t *testing.T) {
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	from := common.HexToAddress("0x2000000000000000000000000000000000000002")
	var gotMsg *core.Message
	backend := &testBackend{
		chainID: func() abevm.ChainID { return 713700 },
		baseFee: func() *big.Int { return new(big.Int) },
		call: func(_ context.Context, msg *core.Message) (*core.ExecutionResult, error) {
			gotMsg = msg
			return &core.ExecutionResult{ReturnData: []byte{0x2a}}, nil
		},
	}
	api := &callAPI{store: fixtureStore(backend, nil), backend: backend}
	args := export.TransactionArgs{From: &from, To: &to}

	got, err := api.Call(t.Context(), args, ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber), nil, nil)

	require.NoError(t, err)
	require.Equal(t, hexutil.Bytes{0x2a}, got)
	require.NotNil(t, gotMsg)
	require.Equal(t, from, gotMsg.From)
	require.Equal(t, &to, gotMsg.To)
	requireSimulationChecksSkipped(t, gotMsg)
	require.Equal(t, params.MaxTxGas, gotMsg.GasLimit)
}

func TestCallCapsExplicitGasAboveDefault(t *testing.T) {
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	var gotMsg *core.Message
	backend := &testBackend{
		chainID: func() abevm.ChainID { return 713700 },
		baseFee: func() *big.Int { return new(big.Int) },
		call: func(_ context.Context, msg *core.Message) (*core.ExecutionResult, error) {
			gotMsg = msg
			return &core.ExecutionResult{}, nil
		},
	}
	api := &callAPI{store: fixtureStore(backend, nil), backend: backend}
	requested := hexutil.Uint64(params.MaxTxGas * 10)
	args := export.TransactionArgs{To: &to, Gas: &requested}

	_, err := api.Call(t.Context(), args, ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber), nil, nil)

	require.NoError(t, err)
	require.Equal(t, params.MaxTxGas, gotMsg.GasLimit)
}

func TestCallPreservesExplicitGasBelowDefault(t *testing.T) {
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	var gotMsg *core.Message
	backend := &testBackend{
		chainID: func() abevm.ChainID { return 713700 },
		baseFee: func() *big.Int { return new(big.Int) },
		call: func(_ context.Context, msg *core.Message) (*core.ExecutionResult, error) {
			gotMsg = msg
			return &core.ExecutionResult{}, nil
		},
	}
	api := &callAPI{store: fixtureStore(backend, nil), backend: backend}
	requested := hexutil.Uint64(21_000)
	args := export.TransactionArgs{To: &to, Gas: &requested}

	_, err := api.Call(t.Context(), args, ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber), nil, nil)

	require.NoError(t, err)
	require.Equal(t, uint64(21_000), gotMsg.GasLimit)
}

func TestCallSurfacesRevertReason(t *testing.T) {
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	revert := revertData("insufficient balance")
	backend := &testBackend{
		chainID: func() abevm.ChainID { return 713700 },
		baseFee: func() *big.Int { return new(big.Int) },
		call: func(context.Context, *core.Message) (*core.ExecutionResult, error) {
			return &core.ExecutionResult{Err: vm.ErrExecutionReverted, ReturnData: revert}, nil
		},
	}
	api := &callAPI{store: fixtureStore(backend, nil), backend: backend}

	got, err := api.Call(t.Context(), export.TransactionArgs{To: &to}, ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber), nil, nil)

	require.Nil(t, got)
	require.Error(t, err)
	require.Contains(t, err.Error(), "insufficient balance")
	var revertErr *revertError
	require.ErrorAs(t, err, &revertErr)
	require.Equal(t, 3, revertErr.ErrorCode())
	require.Equal(t, hexutil.Encode(revert), revertErr.ErrorData())
}

func TestCallPassesThroughNonRevertExecutionError(t *testing.T) {
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	wantErr := errors.New("out of gas")
	backend := &testBackend{
		chainID: func() abevm.ChainID { return 713700 },
		baseFee: func() *big.Int { return new(big.Int) },
		call: func(context.Context, *core.Message) (*core.ExecutionResult, error) {
			return &core.ExecutionResult{Err: wantErr}, nil
		},
	}
	api := &callAPI{store: fixtureStore(backend, nil), backend: backend}

	got, err := api.Call(t.Context(), export.TransactionArgs{To: &to}, ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber), nil, nil)

	require.Nil(t, got)
	require.ErrorIs(t, err, wantErr)
}

// pastBlockSelectors are the block selectors naming block 3 of a pastBlocksBackend, and earliest and
// 0x0 naming its first block.
var pastBlockSelectors = []struct {
	name       string
	block      ethrpc.BlockNumberOrHash
	wantNumber int64
}{
	{name: "number", block: ethrpc.BlockNumberOrHashWithNumber(3), wantNumber: 3},
	{name: "hash", block: ethrpc.BlockNumberOrHashWithHash(traceBlockHash(3), true), wantNumber: 3},
	{name: "earliest", block: ethrpc.BlockNumberOrHashWithNumber(ethrpc.EarliestBlockNumber), wantNumber: 1},
	{name: "0x0", block: ethrpc.BlockNumberOrHashWithNumber(0), wantNumber: 1},
}

// requirePastBlock checks ref is block number's of a pastBlocksBackend, as it executed.
func requirePastBlock(t *testing.T, number int64, ref abevm.EvmBlockHeader) {
	t.Helper()
	require.Equal(t, number, int64(ref.Height)) //nolint:gosec // G115: test heights are small.
	if number == 0 {
		return
	}
	executedAt := traceBlockTime.Add(time.Duration(number) * time.Second)
	require.Equal(t, uint64(executedAt.UnixNano()), ref.Timestamp.UnixNano(), "the block's own nanoseconds") //nolint:gosec // G115: test times are positive.
	require.Equal(t, traceBlockHash(number-1), ref.ParentHash)
	require.Equal(t, (abevm.EvmBlockHeader{Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(executedAt))}).PrevRandao(), ref.PrevRandao())
}

// A past block's call runs against the state after that block, in the context it executed at.
func TestCallRunsAgainstAPastBlock(t *testing.T) {
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	for _, tc := range pastBlockSelectors {
		t.Run(tc.name, func(t *testing.T) {
			backend := pastBlocksBackend(5)
			backend.call = func(context.Context, *core.Message) (*core.ExecutionResult, error) {
				t.Fatal("a past block's call ran against the latest state")
				return nil, nil
			}
			backend.callAt = func(_ context.Context, msg *core.Message, ref abevm.EvmBlockHeader) (*core.ExecutionResult, error) {
				require.Equal(t, &to, msg.To)
				requirePastBlock(t, tc.wantNumber, ref)
				return &core.ExecutionResult{ReturnData: []byte{0x2a}}, nil
			}

			got, err := (&callAPI{store: fixtureStore(backend, nil), backend: backend, blocks: &blockAPI{store: fixtureStore(backend, nil), backend: backend}}).Call(t.Context(), export.TransactionArgs{To: &to}, tc.block, nil, nil)

			require.NoError(t, err)
			require.Equal(t, hexutil.Bytes{0x2a}, got)
		})
	}
}

// On a chain starting above block 1, a call at earliest runs in the first block's context, whose
// parent the node does not hold.
func TestCallRunsAtTheFirstBlockOfALaterChain(t *testing.T) {
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	for _, number := range []ethrpc.BlockNumber{ethrpc.EarliestBlockNumber, 0, 3} {
		t.Run(number.String(), func(t *testing.T) {
			backend := pastBlocksBackend(5)
			backend.initialHeight = 3
			stored := backend.block
			backend.block = func(ctx context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				if req.Height != nil && *req.Height < 3 {
					return nil, abevm.ErrPruned
				}
				block, err := stored(ctx, req)
				if err == nil && block.Height == 3 {
					block.ParentHash = common.Hash{}
				}
				return block, err
			}
			backend.callAt = func(_ context.Context, _ *core.Message, ref abevm.EvmBlockHeader) (*core.ExecutionResult, error) {
				require.Equal(t, int64(3), int64(ref.Height))
				require.Equal(t, common.Hash{}, ref.ParentHash)
				return &core.ExecutionResult{ReturnData: []byte{0x2a}}, nil
			}

			got, err := (&callAPI{store: fixtureStore(backend, nil), backend: backend, blocks: &blockAPI{store: fixtureStore(backend, nil), backend: backend}}).Call(t.Context(), export.TransactionArgs{To: &to}, ethrpc.BlockNumberOrHashWithNumber(number), nil, nil)

			require.NoError(t, err)
			require.Equal(t, hexutil.Bytes{0x2a}, got)
		})
	}
}

// The oldest block the block store retains still has its execution header, whose parent hash is the
// hash of the pruned block before it.
func TestCallRunsAtTheOldestRetainedBlock(t *testing.T) {
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	backend := pastBlocksBackend(5)
	stored := backend.block
	backend.block = func(ctx context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		if req.Height != nil && *req.Height < 3 {
			return nil, abevm.ErrPruned
		}
		return stored(ctx, req)
	}
	backend.callAt = func(_ context.Context, _ *core.Message, ref abevm.EvmBlockHeader) (*core.ExecutionResult, error) {
		require.Equal(t, int64(3), int64(ref.Height))
		require.Equal(t, traceBlockHash(2), ref.ParentHash)
		return &core.ExecutionResult{ReturnData: []byte{0x2a}}, nil
	}

	got, err := (&callAPI{store: fixtureStore(backend, nil), backend: backend, blocks: &blockAPI{store: fixtureStore(backend, nil), backend: backend}}).Call(t.Context(), export.TransactionArgs{To: &to}, ethrpc.BlockNumberOrHashWithNumber(3), nil, nil)

	require.NoError(t, err)
	require.Equal(t, hexutil.Bytes{0x2a}, got)
}

// A block that cannot be resolved, or whose header cannot be read, is refused before anything runs.
func TestCallRefusesAnUnresolvableBlock(t *testing.T) {
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	pruned := errors.New("height pruned")
	for _, tc := range []struct {
		name    string
		block   ethrpc.BlockNumberOrHash
		wantErr error
	}{
		{name: "unknown hash", block: ethrpc.BlockNumberOrHashWithHash(common.Hash{0xaa}, false), wantErr: errBlockNotFound},
		{name: "above head", block: ethrpc.BlockNumberOrHashWithNumber(6), wantErr: errBlockAboveHead},
		{name: "pruned block", block: ethrpc.BlockNumberOrHashWithNumber(1), wantErr: pruned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := pastBlocksBackend(5)
			stored := backend.block
			backend.block = func(ctx context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				if req.Height != nil && *req.Height == 1 {
					return nil, pruned
				}
				return stored(ctx, req)
			}
			backend.callAt = func(context.Context, *core.Message, abevm.EvmBlockHeader) (*core.ExecutionResult, error) {
				t.Fatal("an unresolvable block's call reached the backend")
				return nil, nil
			}

			got, err := (&callAPI{store: fixtureStore(backend, nil), backend: backend, blocks: &blockAPI{store: fixtureStore(backend, nil), backend: backend}}).Call(t.Context(), export.TransactionArgs{To: &to}, tc.block, nil, nil)

			require.ErrorIs(t, err, tc.wantErr)
			require.Nil(t, got)
		})
	}
}

func TestHandlerServesCall(t *testing.T) {
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	backend := &testBackend{
		chainID: func() abevm.ChainID { return 713700 },
		baseFee: func() *big.Int { return new(big.Int) },
		call: func(context.Context, *core.Message) (*core.ExecutionResult, error) {
			return &core.ExecutionResult{ReturnData: []byte{0x01, 0x02}}, nil
		},
	}
	handler, err := newFixtureHandler(backend, evmonly.NewMemoryReceiptStore(), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	var got hexutil.Bytes
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_call", map[string]any{"to": to}, "latest"))
	require.Equal(t, hexutil.Bytes{0x01, 0x02}, got)
}

func TestCallBackendError(t *testing.T) {
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	want := errors.New("executor unavailable")
	backend := &testBackend{
		chainID: func() abevm.ChainID { return 713700 },
		baseFee: func() *big.Int { return new(big.Int) },
		call: func(context.Context, *core.Message) (*core.ExecutionResult, error) {
			return nil, want
		},
	}

	// Test: EvmCall itself fails.
	got, err := (&callAPI{store: fixtureStore(backend, nil), backend: backend}).Call(t.Context(), export.TransactionArgs{To: &to}, ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber), nil, nil)

	// Verify: that error is returned as-is.
	require.Nil(t, got)
	require.ErrorIs(t, err, want)
}

func TestCallUndecodableRevertKeepsGenericMessage(t *testing.T) {
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	revert := []byte{0xff, 0xff, 0xff, 0xff}
	backend := &testBackend{
		chainID: func() abevm.ChainID { return 713700 },
		baseFee: func() *big.Int { return new(big.Int) },
		call: func(context.Context, *core.Message) (*core.ExecutionResult, error) {
			return &core.ExecutionResult{Err: vm.ErrExecutionReverted, ReturnData: revert}, nil
		},
	}

	// Test: revert payload is not ABI Error(string).
	got, err := (&callAPI{store: fixtureStore(backend, nil), backend: backend}).Call(t.Context(), export.TransactionArgs{To: &to}, ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber), nil, nil)

	// Verify: generic revert message, raw data still in ErrorData.
	require.Nil(t, got)
	require.EqualError(t, err, "execution reverted")
	var revertErr *revertError
	require.ErrorAs(t, err, &revertErr)
	require.Equal(t, 3, revertErr.ErrorCode())
	require.Equal(t, hexutil.Encode(revert), revertErr.ErrorData())
}

// requireSimulationChecksSkipped checks msg skips the nonce, EOA and gas limit cap checks.
func requireSimulationChecksSkipped(t *testing.T, msg *core.Message) {
	t.Helper()
	want := *msg
	require.Equal(t, want.SkipNonceCheck().SkipEOACheck().SkipGasLimitCapCheck(), msg)
}

// The call gas cap is the EIP-7825 transaction gas cap once Osaka is scheduled, even before it
// activates, and defaultCallGasCap on a chain that never schedules it.
func TestCallGasCapFollowsOsakaSchedule(t *testing.T) {
	preOsaka := testChainConfig(big.NewInt(testChainID))
	preOsaka.OsakaTime = nil
	scheduled := testChainConfig(big.NewInt(testChainID))
	scheduled.OsakaTime = new(uint64(4_000_000_000))
	for _, tc := range []struct {
		name string
		cfg  *params.ChainConfig
		want uint64
	}{
		{name: "osaka at genesis", cfg: testChainConfig(big.NewInt(testChainID)), want: params.MaxTxGas},
		{name: "osaka scheduled", cfg: scheduled, want: params.MaxTxGas},
		{name: "no osaka", cfg: preOsaka, want: defaultCallGasCap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			to := common.HexToAddress("0x1000000000000000000000000000000000000001")
			var gotMsg *core.Message
			backend := &testBackend{
				chainConfig: func() *params.ChainConfig { return tc.cfg },
				baseFee:     func() *big.Int { return new(big.Int) },
				call: func(_ context.Context, msg *core.Message) (*core.ExecutionResult, error) {
					gotMsg = msg
					return &core.ExecutionResult{}, nil
				},
			}
			_, err := (&callAPI{store: fixtureStore(backend, nil), backend: backend}).Call(t.Context(), export.TransactionArgs{To: &to}, ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber), nil, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, gotMsg.GasLimit)
			require.Equal(t, tc.want, newTraceBackend(backend, nil, nil).RPCGasCap())
		})
	}
}
