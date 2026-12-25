package evmonly

import (
	"math/big"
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
