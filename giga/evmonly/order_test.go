package evmonly

import (
	"context"
	"encoding/binary"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

func makeOrderTestTx(sender common.Address, nonce uint64, tip, feeCap, value int64) abevm.EvmTx {
	to := common.HexToAddress("0x000000000000000000000000000000000000dead")
	ethTx := ethtypes.NewTx(&ethtypes.DynamicFeeTx{
		ChainID:   big.NewInt(testChainID),
		Nonce:     nonce,
		GasTipCap: big.NewInt(tip),
		GasFeeCap: big.NewInt(feeCap),
		Gas:       21_000,
		To:        &to,
		Value:     big.NewInt(value),
	})
	return abevm.TestEvmTx(ethTx, sender)
}

func txHashes(txs []abevm.EvmTx) []common.Hash {
	out := make([]common.Hash, len(txs))
	for i, tx := range txs {
		out[i] = tx.Hash()
	}
	return out
}

func TestExecutorOrderTxsMatchesSequential(t *testing.T) {
	baseFee := big.NewInt(10)

	makeSender := func(id uint64) common.Address {
		var addr common.Address
		binary.BigEndian.PutUint64(addr[12:], id)
		return addr
	}

	buildMixedBlock := func(senderCount int) (PreparedBlock, StateReader) {
		snap := newMemoryGigaSnapshot(1)
		missing := NewMemoryState()
		pendingChanges := &StateChangeSet{}
		var txs []abevm.EvmTx

		for i := 1; i <= senderCount; i++ {
			sender := makeSender(uint64(i))
			var parentNonce uint64
			switch i % 4 {
			case 0:
				// Snapshot account.
				parentNonce = uint64(i % 7)
				snap.nonces[sender] = parentNonce
			case 1:
				// Pending overlay overrides snapshot nonce.
				snap.nonces[sender] = 1
				parentNonce = uint64(i%5) + 2
				pendingChanges.Accounts = append(pendingChanges.Accounts, AccountChange{
					Address: sender,
					Account: AccountState{Balance: big.NewInt(100), Nonce: parentNonce},
					Prior:   AccountState{Balance: big.NewInt(100), Nonce: 1},
				})
			case 2:
				// Missing from snapshot, served by missingState.
				parentNonce = uint64(i%3) + 1
				missing.SetNonce(sender, parentNonce)
			case 3:
				// Completely absent account (nonce 0).
				parentNonce = 0
			}

			tip := int64(1 + (i*17)%50)
			primary := makeOrderTestTx(sender, parentNonce, tip, tip+100, int64(i))
			txs = append(txs, primary)

			if i%5 == 0 {
				// Exact duplicate tx.
				txs = append(txs, primary)
			}
			if i%7 == 0 {
				// Replacement conflict with higher tip and contiguous successor.
				txs = append(txs, makeOrderTestTx(sender, parentNonce, tip+5, tip+105, int64(i+10_000)))
				txs = append(txs, makeOrderTestTx(sender, parentNonce+1, tip+20, tip+120, int64(i+20_000)))
			}
			if i%11 == 0 {
				// Nonce gap (must be excluded) and invalid fee (must be excluded).
				txs = append(txs, makeOrderTestTx(sender, parentNonce+3, tip+50, tip+150, int64(i+30_000)))
				txs = append(txs, makeOrderTestTx(sender, parentNonce, 1, 5, int64(i+40_000)))
			}
			if i%13 == 0 && parentNonce > 0 {
				// Stale nonce (must be excluded).
				txs = append(txs, makeOrderTestTx(sender, parentNonce-1, tip+10, tip+110, int64(i+50_000)))
			}
		}

		base := gigaSnapshotStateReader{snapshot: snap, missingState: missing}
		source := newPendingOverlay(base, pendingChanges)
		return PreparedBlock{
			Context: BlockContext{Number: 2, BaseFee: baseFee},
			Txs:     txs,
		}, source
	}

	mixedBlock, mixedSource := buildMixedBlock(200)
	smallBlock, smallSource := buildMixedBlock(10)

	cases := []struct {
		name      string
		block     PreparedBlock
		source    StateReader
		closePool bool
	}{
		{
			name:   "empty",
			block:  PreparedBlock{Context: BlockContext{Number: 2, BaseFee: baseFee}},
			source: NewMemoryState(),
		},
		{
			name: "already_ordered",
			block: PreparedBlock{
				Context:    BlockContext{Number: 2, BaseFee: baseFee},
				Txs:        mixedBlock.Txs,
				TxsOrdered: true,
			},
			source: mixedSource,
		},
		{
			name:   "below_threshold",
			block:  smallBlock,
			source: smallSource,
		},
		{
			name:   "parallel_mixed_overlay_missing_and_conflicts",
			block:  mixedBlock,
			source: mixedSource,
		},
		{
			name:      "closed_pool_fallback",
			block:     mixedBlock,
			source:    mixedSource,
			closePool: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			executor := NewExecutor(Config{OCCWorkers: 4})
			defer executor.Close()
			if tc.closePool {
				executor.Close()
			}

			want := tc.block.orderTxs(tc.source)
			got, err := executor.orderTxs(t.Context(), tc.block, tc.source)
			require.NoError(t, err)
			require.Equal(t, want.Context, got.Context)
			require.Equal(t, txHashes(want.Txs), txHashes(got.Txs))
		})
	}
}

func TestExecutorOrderTxsCanceledContext(t *testing.T) {
	executor := NewExecutor(Config{OCCWorkers: 4})
	defer executor.Close()

	txs := make([]abevm.EvmTx, occParallelNoncePrefetchThreshold+16)
	for i := range txs {
		var sender common.Address
		binary.BigEndian.PutUint64(sender[12:], uint64(i+1))
		txs[i] = makeOrderTestTx(sender, 0, 1, 100, int64(i+1))
	}
	block := PreparedBlock{
		Context: BlockContext{Number: 2, BaseFee: big.NewInt(10)},
		Txs:     txs,
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := executor.orderTxs(ctx, block, NewMemoryState())
	require.ErrorIs(t, err, context.Canceled)
}

func TestExecutorOrderTxsBaseFeeBoundary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		baseFee *big.Int
		valid   bool
	}{
		{name: "nil", valid: true},
		{name: "zero", baseFee: new(big.Int), valid: true},
		{name: "positive", baseFee: big.NewInt(10), valid: true},
		{name: "negative", baseFee: big.NewInt(-1)},
		{name: "overflow", baseFee: new(big.Int).Lsh(big.NewInt(1), 256)},
		{name: "overflow with low bits", baseFee: new(big.Int).Add(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(10))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const senders = occParallelNoncePrefetchThreshold + 1
			txs := make([]abevm.EvmTx, 0, 2*senders)
			preferred := make(map[common.Hash]bool, senders)
			for i := range senders {
				var sender common.Address
				binary.BigEndian.PutUint64(sender[12:], uint64(i+1))
				// The lower fee cap must still lose when a nil base fee becomes zero.
				capped := makeOrderTestTx(sender, 0, 10, 1, int64(i))
				uncapped := makeOrderTestTx(sender, 0, 3, 100, int64(i))
				txs = append(txs, capped, uncapped)
				preferred[uncapped.Hash()] = true
			}
			block := PreparedBlock{Context: BlockContext{Number: 2, BaseFee: tc.baseFee}, Txs: txs}
			source := NewMemoryState()
			var original *big.Int
			if tc.baseFee != nil {
				original = new(big.Int).Set(tc.baseFee)
			}
			sequential := block.orderTxs(source)
			wantCount := 0
			if tc.valid {
				wantCount = senders
			}
			require.Len(t, sequential.Txs, wantCount)
			for _, tx := range sequential.Txs {
				require.True(t, preferred[tx.Hash()])
			}
			for _, workers := range []int{1, 4} {
				t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
					executor := NewExecutor(Config{OCCWorkers: workers})
					defer executor.Close()
					ordered, err := executor.orderTxs(t.Context(), block, source)
					require.NoError(t, err)
					require.Equal(t, txHashes(sequential.Txs), txHashes(ordered.Txs))
					require.Equal(t, original, tc.baseFee)
				})
			}
		})
	}
}
