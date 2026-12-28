package evmonly

import (
	"encoding/binary"
	"fmt"
	"math/big"
	"runtime"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/stateview"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv"
	flatkvconfig "github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/config"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

func benchOrderTxsFixture(b *testing.B, txCount int) (PreparedBlock, StateReader, func()) {
	b.Helper()

	cfg := flatkvconfig.DefaultConfig()
	cfg.DataDir = b.TempDir()
	store, err := flatkv.NewCommitStore(b.Context(), cfg, nil)
	require.NoError(b, err)
	require.NoError(b, store.LoadLatest())

	db := flatKVStateDB{CommitStore: store, cfg: cfg}
	baseFee := big.NewInt(10)
	to := common.HexToAddress("0x000000000000000000000000000000000000dead")
	changes := &StateChangeSet{
		Accounts: make([]AccountChange, txCount),
	}
	txs := make([]abevm.EvmTx, txCount)
	balance := big.NewInt(1_000_000_000_000)
	for i := range txCount {
		var sender common.Address
		binary.BigEndian.PutUint64(sender[12:], uint64(i+1))
		nonce := uint64(i % 16)
		changes.Accounts[i] = AccountChange{
			Address: sender,
			Account: AccountState{Balance: balance, Nonce: nonce},
			Prior:   AccountState{},
		}
		tip := int64(1 + (i*31)%1000)
		ethTx := ethtypes.NewTx(&ethtypes.DynamicFeeTx{
			ChainID:   big.NewInt(testChainID),
			Nonce:     nonce,
			GasTipCap: big.NewInt(tip),
			GasFeeCap: big.NewInt(tip + 100),
			Gas:       21_000,
			To:        &to,
			Value:     big.NewInt(int64(i + 1)),
		})
		txs[i] = abevm.TestEvmTx(ethTx, sender)
	}
	require.NoError(b, db.CommitStateChanges(1, changes))

	view := stateview.New(store.OpenView())
	source := gigaSnapshotStateReader{snapshot: view}
	prepared := PreparedBlock{
		Context: BlockContext{Number: 2, BaseFee: baseFee},
		Txs:     txs,
	}
	cleanup := func() {
		view.Close()
		require.NoError(b, store.Close())
	}
	return prepared, source, cleanup
}

func BenchmarkOrderTxs(b *testing.B) {
	workers := runtime.GOMAXPROCS(0)
	for _, txCount := range []int{20_000, 40_000} {
		b.Run(fmt.Sprintf("txs=%d", txCount), func(b *testing.B) {
			prepared, source, cleanup := benchOrderTxsFixture(b, txCount)
			defer cleanup()
			executor := NewExecutor(Config{OCCWorkers: workers})
			defer executor.Close()

			b.Run("sequential", func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					ordered := prepared.orderTxs(source)
					if len(ordered.Txs) != txCount {
						b.Fatalf("got %d txs, want %d", len(ordered.Txs), txCount)
					}
				}
			})

			b.Run("parallel", func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					ordered, err := executor.orderTxs(b.Context(), prepared, source)
					if err != nil {
						b.Fatal(err)
					}
					if len(ordered.Txs) != txCount {
						b.Fatalf("got %d txs, want %d", len(ordered.Txs), txCount)
					}
				}
			})
		})
	}
}

func BenchmarkEncodeMemoryStoreChangeSet(b *testing.B) {
	for _, accountCount := range []int{20_000, 40_000} {
		b.Run(fmt.Sprintf("accounts=%d", accountCount), func(b *testing.B) {
			changes := StateChangeSet{
				Accounts: make([]AccountChange, accountCount),
				Storage:  make([]StorageChange, accountCount),
			}
			for i := range accountCount {
				var addr common.Address
				binary.BigEndian.PutUint64(addr[12:], uint64(i+1))
				var slot, val common.Hash
				binary.BigEndian.PutUint64(slot[24:], uint64(i+1))
				binary.BigEndian.PutUint64(val[24:], uint64(i+100))
				bal := uint64(i+1) * 1_000_000
				changes.Accounts[i] = AccountChange{
					Address: addr,
					Account: AccountState{Balance: new(big.Int).SetUint64(bal), Nonce: uint64(i + 1)},
					Prior:   AccountState{Balance: new(big.Int).SetUint64(bal + 1), Nonce: uint64(i)},
				}
				changes.Storage[i] = StorageChange{
					Address: addr,
					Key:     slot,
					Value:   val,
					Delete:  i%4 == 0,
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				encoded, err := EncodeMemoryStoreChangeSet(changes)
				if err != nil {
					b.Fatal(err)
				}
				if len(encoded) != 1 {
					b.Fatalf("unexpected changesets %d", len(encoded))
				}
			}
		})
	}
}
