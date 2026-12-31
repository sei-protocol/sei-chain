package mempool

import (
	"fmt"
	"math"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/abci/example/kvstore"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/proxy"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// timeoutTx returns a tx that the application test double accepts with the given priority and timeout height.
func timeoutTx(id int, priority int64, timeoutHeight utils.Option[uint64]) types.Tx {
	if h, ok := timeoutHeight.Get(); ok {
		return fmt.Appendf(nil, "sender-%d=key=%d=%d", id, priority, h)
	}
	return fmt.Appendf(nil, "sender-%d=key=%d", id, priority)
}

func newTimeoutTestMempool(cfg *Config) *TxMempool {
	return setup(cfg, proxy.New(&application{Application: kvstore.NewApplication()}), NopTxConstraintsFetcher)
}

// commitEmptyBlock updates txmp the way the block executor does after a block without txs.
func commitEmptyBlock(t *testing.T, txmp *TxMempool, height int64) {
	t.Helper()
	txmp.Lock()
	defer txmp.Unlock()
	require.NoError(t, txmp.Update(t.Context(), height, nil, []*abci.ExecTxResult{}, NopTxConstraints(), false))
}

func TestTxMempool_TimeoutHeight(t *testing.T) {
	const height = 10
	for _, tc := range []struct {
		name          string
		timeoutHeight utils.Option[uint64]
		executable    bool
	}{
		{"one below the block", utils.Some[uint64](height - 1), false},
		{"at the block", utils.Some[uint64](height), true},
		{"one above the block", utils.Some[uint64](height + 1), true},
		{"above the largest int64", utils.Some[uint64](math.MaxUint64), true},
		{"none", utils.None[uint64](), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			txmp := newTimeoutTestMempool(TestConfig())
			tx := timeoutTx(0, 1, tc.timeoutHeight)
			_, err := txmp.CheckTx(t.Context(), tx)
			require.NoError(t, err)
			var want types.Txs
			if tc.executable {
				want = types.Txs{tx}
			}

			// The proposer of the block leaves out a tx that cannot execute in it.
			got, _ := txmp.ReapTxs(height, ReapLimits{}, false)
			require.NoError(t, utils.TestDiff(want, got))

			// The update for the previous block drops the same tx.
			commitEmptyBlock(t, txmp, height-1)
			require.Equal(t, len(want), txmp.Size())
		})
	}
}

// A tx past its timeout does not count toward the limits and does not end the reap.
func TestTxMempool_ReapTxs_SkippedTxUsesNoLimits(t *testing.T) {
	const height = 10
	past := timeoutTx(0, 100, utils.Some[uint64](height-1))
	tx := timeoutTx(1, 1, utils.None[uint64]())
	for _, tc := range []struct {
		name   string
		limits ReapLimits
	}{
		{"txs", ReapLimits{MaxTxs: utils.Some[uint64](1)}},
		{"bytes", ReapLimits{MaxBytes: utils.Some(types.ComputeProtoSizeForTxs([]types.Tx{tx}))}},
		{"gas wanted", ReapLimits{MaxGasWanted: utils.Some(DefaultGasWanted)}},
		{"gas estimated", ReapLimits{MaxGasEstimated: utils.Some(DefaultGasEstimated)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			txmp := newTimeoutTestMempool(TestConfig())
			for _, tx := range []types.Tx{past, tx} {
				_, err := txmp.CheckTx(t.Context(), tx)
				require.NoError(t, err)
			}

			got, gas := txmp.ReapTxs(height, tc.limits, false)

			require.NoError(t, utils.TestDiff(types.Txs{tx}, got))
			require.Equal(t, DefaultGasEstimated, gas)
		})
	}
}

// Reaping a pool gives the same txs as reaping that pool without its txs past their timeout.
func TestTxMempool_ReapTxs_IgnoresTxsPastTimeout(t *testing.T) {
	rng := utils.TestRng()
	for range 50 {
		height := int64(rng.Intn(100) + 10)
		all, executable := newTimeoutTestMempool(TestConfig()), newTimeoutTestMempool(TestConfig())
		numTxs := rng.Intn(50) + 1
		for i := range numTxs {
			timeoutHeight := utils.None[uint64]()
			if rng.Intn(4) > 0 {
				timeoutHeight = utils.Some(uint64(height + int64(rng.Intn(9)) - 4))
			}
			tx := timeoutTx(i, int64(i), timeoutHeight)
			_, err := all.CheckTx(t.Context(), tx)
			require.NoError(t, err)
			if timeoutHeight.Or(math.MaxUint64) >= uint64(height) {
				_, err := executable.CheckTx(t.Context(), tx)
				require.NoError(t, err)
			}
		}
		limits := ReapLimits{MaxTxs: utils.Some(uint64(rng.Intn(numTxs) + 1))}

		want, wantGas := executable.ReapTxs(height, limits, false)
		got, gotGas := all.ReapTxs(height, limits, false)

		require.NoError(t, utils.TestDiff(want, got))
		require.Equal(t, wantGas, gotGas)
	}
}

// A pool full of txs past their timeout accepts a low priority tx again after one update.
func TestTxMempool_UpdateFreesPoolFullOfTxsPastTimeout(t *testing.T) {
	const height = 10
	cfg := TestConfig()
	cfg.Size = 20
	cfg.PendingSize = 0
	cfg.DropUtilisationThreshold = 1.0
	// The update removes these txs even when ready txs past the mempool age limit stay.
	cfg.RemoveExpiredTxsFromQueue = false
	txmp := newTimeoutTestMempool(cfg)
	for i := range cfg.Size {
		_, err := txmp.CheckTx(t.Context(), timeoutTx(i, 1000, utils.Some[uint64](height)))
		require.NoError(t, err)
	}
	tx := timeoutTx(cfg.Size, 1, utils.None[uint64]())
	_, err := txmp.CheckTx(t.Context(), tx)
	require.Error(t, err)

	commitEmptyBlock(t, txmp, height)

	_, err = txmp.CheckTx(t.Context(), tx)
	require.NoError(t, err)
	got, _ := txmp.ReapTxs(height+1, ReapLimits{}, false)
	require.NoError(t, utils.TestDiff(types.Txs{tx}, got))
}

// CheckTx refuses a tx that the next block can no longer execute.
func TestTxMempool_CheckTx_RefusesTxPastTimeout(t *testing.T) {
	const height = 10
	txmp := newTimeoutTestMempool(TestConfig())
	commitEmptyBlock(t, txmp, height)

	_, err := txmp.CheckTx(t.Context(), timeoutTx(0, 1, utils.Some[uint64](height)))
	require.ErrorIs(t, err, ErrTxPastTimeout)
	require.Equal(t, 0, txmp.Size())

	_, err = txmp.CheckTx(t.Context(), timeoutTx(1, 1, utils.Some[uint64](height+1)))
	require.NoError(t, err)
	require.Equal(t, 1, txmp.Size())
}
