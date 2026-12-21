package evmonlyapp

import (
	"crypto/sha256"
	"encoding/json"
	"math/big"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

const (
	rpcBenchTip    = 448
	rpcBenchTxs    = 32
	rpcBenchPeriod = 40
	rpcBenchBase   = 7
	rpcBenchIndex  = rpcBenchTxs - 2
)

// rpcBenchRuntime increments four slots named by calldata and returns their sum plus a constant read from slot zero.
func rpcBenchRuntime() []byte {
	code := []byte{byte(vm.PUSH1), 0, byte(vm.SLOAD)}
	for offset := byte(0); offset < 128; offset += 32 {
		code = append(code,
			byte(vm.PUSH1), offset, byte(vm.CALLDATALOAD),
			byte(vm.DUP1), byte(vm.SLOAD), byte(vm.PUSH1), 1, byte(vm.ADD),
			byte(vm.DUP1), byte(vm.SWAP2), byte(vm.SSTORE), byte(vm.ADD))
	}
	return append(code, byte(vm.PUSH1), 0, byte(vm.MSTORE), byte(vm.PUSH1), 32, byte(vm.PUSH1), 0, byte(vm.RETURN))
}

func rpcBenchWord(n uint64) common.Hash {
	return common.BigToHash(new(big.Int).SetUint64(n))
}

// rpcBenchInput selects one slot updated every block and three updated once per rotation.
func rpcBenchInput(sender common.Address, height uint64) hexutil.Bytes {
	phase := byte((height - 1) % rpcBenchPeriod)
	data := crypto.Keccak256(sender[:])
	for i := range byte(3) {
		data = append(data, crypto.Keccak256(sender[:], []byte{phase, i})...)
	}
	return data
}

func rpcBenchBlock(t *testing.T, contract common.Address, height uint64) []abevm.RawTx {
	t.Helper()
	keys := evmOnlyTestKeys()
	signer := ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(evmOnlyTestChainID))
	txs := make([]abevm.RawTx, rpcBenchTxs)
	for i := range txs {
		key := keys[i]
		if i%4 == 3 {
			txs[i] = signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, height-1)
			continue
		}
		sender := crypto.PubkeyToAddress(key.PublicKey)
		tx, err := ethtypes.SignNewTx(key, signer, &ethtypes.LegacyTx{
			Nonce: height - 1, GasPrice: big.NewInt(evmOnlyMinGasPrice), Gas: 1_000_000,
			To: &contract, Data: rpcBenchInput(sender, height),
		})
		require.NoError(t, err)
		txs[i], err = tx.MarshalBinary()
		require.NoError(t, err)
	}
	return txs
}

type rpcBenchQuery struct {
	label, method string
	args          []any
	check         func(*testing.T, json.RawMessage)
	want          json.RawMessage
}

// rpcBenchQueries returns requests and independent expectations for the state at height.
func rpcBenchQueries(contract common.Address, height uint64, txs []abevm.RawTx) []rpcBenchQuery {
	number := hexutil.Uint64(height)
	sender := crypto.PubkeyToAddress(evmOnlyTestKeys()[rpcBenchIndex].PublicKey)
	input := rpcBenchInput(sender, height)
	call := map[string]any{"from": sender, "to": contract, "input": input}
	tracer := map[string]string{"tracer": "callTracer"}
	cold := (height-1)/rpcBenchPeriod + 1
	sum := rpcBenchBase + height + 3*cold
	word := func(value uint64) func(*testing.T, json.RawMessage) {
		return func(t *testing.T, raw json.RawMessage) {
			var got common.Hash
			require.NoError(t, json.Unmarshal(raw, &got))
			require.Equal(t, rpcBenchWord(value), got)
		}
	}
	trace := func(value uint64) func(*testing.T, json.RawMessage) {
		return func(t *testing.T, raw json.RawMessage) {
			var got callTrace
			require.NoError(t, json.Unmarshal(raw, &got))
			require.Empty(t, got.Error)
			require.Positive(t, got.GasUsed)
			require.Equal(t, hexutil.Bytes(rpcBenchWord(value).Bytes()), got.Output)
		}
	}
	block := func(t *testing.T, raw json.RawMessage) {
		var got []struct {
			TxHash common.Hash
			Error  string
			Result callTrace
		}
		require.NoError(t, json.Unmarshal(raw, &got))
		require.Len(t, got, len(txs))
		for i, item := range got {
			require.Equal(t, txs[i].Hash(), item.TxHash)
			require.Empty(t, item.Error)
			require.Empty(t, item.Result.Error)
			if i%4 == 3 {
				require.Equal(t, hexutil.Uint64(21_000), item.Result.GasUsed)
				require.Empty(t, item.Result.Output)
			} else {
				require.Greater(t, item.Result.GasUsed, hexutil.Uint64(21_000))
				require.Equal(t, hexutil.Bytes(rpcBenchWord(sum).Bytes()), item.Result.Output)
			}
		}
	}
	return []rpcBenchQuery{
		{label: "hot", method: "eth_getStorageAt", args: []any{contract, common.BytesToHash(input[:32]), number}, check: word(height)},
		{label: "rotating", method: "eth_getStorageAt", args: []any{contract, common.BytesToHash(input[32:64]), number}, check: word(cold)},
		{label: "unchanged", method: "eth_getStorageAt", args: []any{contract, common.Hash{}, number}, check: word(rpcBenchBase)},
		{method: "eth_call", args: []any{call, number}, check: word(sum + 4)},
		{method: "debug_traceCall", args: []any{call, number, tracer}, check: trace(sum + 4)},
		{method: "debug_traceBlockByNumber", args: []any{number, tracer}, check: block},
		{method: "debug_traceTransaction", args: []any{txs[rpcBenchIndex].Hash(), tracer}, check: trace(sum)},
	}
}

// TestArchiveRPCBenchmark measures sequential HTTP requests over pruned state. SEI_ARCHIVE_RPC_SAMPLES
// sets the number of measured calls per case, excluding one validated warmup at each height.
func TestArchiveRPCBenchmark(t *testing.T) {
	value := os.Getenv("SEI_ARCHIVE_RPC_SAMPLES")
	if value == "" {
		t.Skip("set SEI_ARCHIVE_RPC_SAMPLES to measure archive RPC latency")
	}
	samples, err := strconv.Atoi(value)
	require.NoError(t, err)
	require.Positive(t, samples)
	heights := []uint64{85, 98, 111, 124, 137, 150, 163, 176}
	first := uint64(3)
	if os.Getenv("SEI_ARCHIVE_RPC_GENESIS") == "1" {
		first = 1
	}
	app, targets := prepareRPCBench(t, heights, first)
	client := dialEVMOnlyRPC(t, app)
	ctx := t.Context()
	t.Logf("archive_rpc blocks=%d archive_first=%d txs_per_block=%d heights=%v", rpcBenchTip, first, rpcBenchTxs, heights)
	for _, queries := range targets {
		for j := range queries {
			q := &queries[j]
			require.NoError(t, client.CallContext(ctx, &q.want, q.method, q.args...), "%s %v", q.method, q.args)
			q.check(t, q.want)
		}
	}
	// Rotate the order so a temporary stall cannot dominate just one method.
	timings := make([][]time.Duration, len(targets[0]))
	for i := range samples {
		queries := targets[i%len(targets)]
		for offset := range queries {
			j := (i + offset) % len(queries)
			q := &queries[j]
			var got json.RawMessage
			start := time.Now()
			err := client.CallContext(ctx, &got, q.method, q.args...)
			elapsed := time.Since(start)
			require.NoError(t, err)
			require.Equal(t, q.want, got)
			timings[j] = append(timings[j], elapsed)
		}
	}
	for j, example := range targets[0] {
		digest := sha256.New()
		for _, queries := range targets {
			_, _ = digest.Write(queries[j].want)
		}
		elapsed := timings[j]
		var total time.Duration
		for _, duration := range elapsed {
			total += duration
		}
		slices.Sort(elapsed)
		name := example.method
		if example.label != "" {
			name += "/" + example.label
		}
		t.Logf("archive_rpc method=%s n=%d mean_us=%.2f p50_us=%d p95_us=%d sha256=%x",
			name, samples, float64(total)/float64(samples)/1e3, elapsed[(samples-1)/2].Microseconds(),
			elapsed[(95*samples-1)/100].Microseconds(), digest.Sum(nil))
	}
}

func prepareRPCBench(t *testing.T, heights []uint64, first uint64) (*evmOnlyApplication, [][]rpcBenchQuery) {
	t.Helper()
	contract := common.Address{0xc0, 0x01}
	alloc := evmOnlyTestAlloc(1)
	alloc.Accounts[contract] = evmonly.GenesisAccount{
		Code: rpcBenchRuntime(), Storage: map[common.Hash]common.Hash{{}: rpcBenchWord(rpcBenchBase)},
	}
	// Start at block 3 so contract bytecode and slot zero must come from the snapshot at the archive tip.
	var app *evmOnlyApplication
	if first == 1 {
		app = newArchivedTestApp(t, alloc)
	} else {
		app = openArchivedTestApp(t, midChainArchive(t), nil, alloc)
	}
	targets := make([][]rpcBenchQuery, 0, len(heights))
	for height := uint64(1); height <= rpcBenchTip; height++ {
		txs := rpcBenchBlock(t, contract, height)
		req := evmOnlyTestBlock(app, int64(height), txs...)
		req.TxsOrdered = true
		finalizeEVMOnlyTestBlock(t, app, req)
		if slices.Contains(heights, height) {
			targets = append(targets, rpcBenchQueries(contract, height, txs))
		}
	}
	awaitArchive(t, app, rpcBenchTip)
	local := app.storage.ReceiptDB()
	require.NoError(t, local.Flush())
	for height := uint64(1); height <= rpcBenchTip; height++ {
		receipts, err := local.GetBlockReceipts(height)
		require.NoError(t, err)
		records := receipts.Or(nil)
		require.Len(t, records, rpcBenchTxs, "block %d", height)
		for i, record := range records {
			require.Equal(t, uint32(ethtypes.ReceiptStatusSuccessful), record.Receipt.Status, "block %d, tx %d", height, i)
		}
	}
	require.NoError(t, local.PruneHistory(rpcBenchTip))
	require.Equal(t, uint64(rpcBenchTip), app.storage.Archive().LatestBlock())
	view := app.storage.StateDB().OpenView()
	require.Equal(t, int64(rpcBenchTip), view.GetBlockHeight())
	require.Equal(t, rpcBenchWord(rpcBenchBase), view.GetStorage(contract, common.Hash{}))
	sender := crypto.PubkeyToAddress(evmOnlyTestKeys()[rpcBenchIndex].PublicKey)
	require.Equal(t, rpcBenchWord(rpcBenchTip), view.GetStorage(contract, crypto.Keccak256Hash(sender[:])))
	view.Close()
	for _, height := range heights {
		requireStateNotHeld(t, app, int64(height))
		requireStateNotHeld(t, app, int64(height-1))
		receipts, err := local.GetBlockReceipts(height)
		require.NoError(t, err)
		require.False(t, receipts.IsPresent())
	}
	return app, targets
}
