package evmonly

import (
	"math/big"
	"math/rand/v2"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// TestConflictGroupsRerunOnce sends transactions of distinct senders to a few contracts that each
// increment a counter, so every transaction after a contract's first conflicts with the ones before it.
func TestConflictGroupsRerunOnce(t *testing.T) {
	const txCount, contracts = 400, 40
	chainID := big.NewInt(testChainID)
	newState := func() *MemoryState {
		state := NewMemoryState()
		for i := range contracts {
			state.SetCode(common.BigToAddress(big.NewInt(int64(0xc000+i))), counterRuntime(testHash(1)))
		}
		return state
	}
	parallelState, sequentialState := newState(), newState()
	var txs []abevm.RawTx
	for i := range txCount {
		key, err := crypto.ToECDSA(crypto.Keccak256([]byte("regroup"), []byte{byte(i), byte(i >> 8)}))
		require.NoError(t, err)
		for _, state := range []*MemoryState{parallelState, sequentialState} {
			state.SetBalance(crypto.PubkeyToAddress(key.PublicKey), big.NewInt(1000*testFundedBalanceWei))
		}
		to := common.BigToAddress(big.NewInt(int64(0xc000 + i%contracts)))
		txs = append(txs, signLegacyTxWithGas(t, key, chainID, 0, &to, new(big.Int), nil, 100_000))
	}
	block := blockContext(chainID)
	block.GasLimit = 1 << 40
	req := BlockRequest{TxsOrdered: true, Context: block, Txs: txs}

	sequential := NewExecutor(Config{}, withTestState(sequentialState))
	defer sequential.Close()
	want, err := sequential.ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	parallel := NewExecutor(Config{OCCWorkers: 4}, withTestState(parallelState))
	defer parallel.Close()
	got, err := parallel.ExecuteBlock(t.Context(), req)
	require.NoError(t, err)

	require.Equal(t, uint64(txCount), got.OCCStats.RerunCount)
	require.Zero(t, got.OCCStats.ConflictCount)
	require.Equal(t, canonicalChangeSet(want.ChangeSet), canonicalChangeSet(got.ChangeSet))
	require.Equal(t, want.Receipts, got.Receipts)
}

// TestSlotsAcrossShardsMatchSequentialExecution writes hash-distributed slots of two contracts, several times
// each and often to zero.
func TestSlotsAcrossShardsMatchSequentialExecution(t *testing.T) {
	const txCount, slots = 900, 300
	chainID := big.NewInt(testChainID)
	contracts := []common.Address{{0x05}, {0xe1}}
	slotAt := func(i int) common.Hash { return crypto.Keccak256Hash([]byte{byte(i), byte(i >> 8)}) }
	// SSTORE(CALLDATALOAD(0), CALLDATALOAD(32))
	code := []byte{0x60, 0x20, 0x35, 0x60, 0x00, 0x35, 0x55, 0x00}
	parallelState, sequentialState := NewMemoryState(), NewMemoryState()
	states := []*MemoryState{parallelState, sequentialState}
	for _, state := range states {
		for _, contract := range contracts {
			state.SetCode(contract, code)
			for i := range slots / 2 {
				state.SetState(contract, slotAt(i), testHash(7))
			}
		}
	}
	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // reproducible test input.
	var txs []abevm.RawTx
	for i := range txCount {
		key, err := crypto.ToECDSA(crypto.Keccak256([]byte("slots"), []byte{byte(i), byte(i >> 8)}))
		require.NoError(t, err)
		for _, state := range states {
			state.SetBalance(crypto.PubkeyToAddress(key.PublicKey), big.NewInt(1000*testFundedBalanceWei))
		}
		slot, value := slotAt(rng.IntN(slots)), testHash(byte(rng.IntN(3)))
		data := append(slot.Bytes(), value.Bytes()...)
		txs = append(txs, signLegacyTxWithGas(t, key, chainID, 0, &contracts[rng.IntN(2)], new(big.Int), data, 100_000))
	}
	block := blockContext(chainID)
	block.GasLimit = 1 << 40
	req := BlockRequest{TxsOrdered: true, Context: block, Txs: txs}

	sequential := NewExecutor(Config{}, withTestState(sequentialState))
	defer sequential.Close()
	want, err := sequential.ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	parallel := NewExecutor(Config{OCCWorkers: 4}, withTestState(parallelState))
	defer parallel.Close()
	got, err := parallel.ExecuteBlock(t.Context(), req)
	require.NoError(t, err)

	require.Greater(t, len(want.ChangeSet.Storage), occMinParallelMergeKeys)
	require.Equal(t, want.ChangeSet.Storage, got.ChangeSet.Storage)
	require.Equal(t, want.Receipts, got.Receipts)
}
