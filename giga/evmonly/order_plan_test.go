package evmonly

import (
	"math/big"
	"math/rand/v2"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// A planned block runs in the order an unplanned one does, whether or not the plan's assumptions held.
func TestOrderPlanMatchesOrderingAtTheBlocksTurn(t *testing.T) {
	executor := NewExecutor(Config{OCCWorkers: 4})
	defer executor.Close()
	used := 0
	for seed := range uint64(400) {
		rng := rand.New(rand.NewPCG(seed, 2)) //nolint:gosec // reproducible test input.
		clean := seed%2 == 0
		state := NewMemoryState()
		var txs []abevm.EvmTx
		for s := range 5 + rng.IntN(90) {
			sender := common.Address{byte(rng.Uint32()), 1, byte(s)}
			next := uint64(rng.IntN(5))
			state.SetNonce(sender, next)
			if !clean && rng.IntN(10) == 0 {
				next += uint64(rng.IntN(3)) - 1
			}
			for i := range uint64(1 + rng.IntN(6)) {
				nonce := next + i
				if !clean && rng.IntN(15) == 0 {
					nonce++
				}
				txs = append(txs, makeOrderTestTx(sender, nonce, int64(rng.IntN(4)), 100, int64(rng.Uint32())))
			}
		}
		rng.Shuffle(len(txs), func(i, j int) { txs[i], txs[j] = txs[j], txs[i] })
		planned := big.NewInt(10)
		actual := planned
		if !clean && rng.IntN(4) == 0 {
			actual = big.NewInt(98)
		}
		block := PreparedBlock{Context: BlockContext{Number: 2, BaseFee: actual}, Txs: txs}
		want, err := executor.orderTxs(t.Context(), block, state)
		require.NoError(t, err)
		block.plan = planOrder(planned, txs)
		got, err := executor.orderTxs(t.Context(), block, state)
		require.NoError(t, err)
		require.Equal(t, txHashes(want.Txs), txHashes(got.Txs), "seed %d", seed)
		if len(got.Txs) > 0 && &got.Txs[0] == &block.plan.ordered[0] {
			used++
		} else {
			require.False(t, clean, "seed %d", seed)
		}
	}
	require.GreaterOrEqual(t, used, 200)
	require.Less(t, used, 400)
}
