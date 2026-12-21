package giga

import (
	"encoding/binary"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/stateview"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	"github.com/stretchr/testify/require"
)

func TestArchiveTipKeepsEarliestPriorWhileAdvancing(t *testing.T) {
	db, _, _ := newTestStateDBWithDataLake(t, newEmptyDataLake(t))
	tip := uint64(1)
	db.TrackArchiveTip(func() uint64 { return tip })
	addr, other := gigatypes.Address{2}, gigatypes.Address{3}
	key := gigatypes.Hash{2}
	contract := gigatypes.AccountState{Balance: big.NewInt(7), Nonce: 1, Code: []byte{0x60, 1}}
	old := gigatypes.Hash{8}
	require.NoError(t, db.CommitStateChanges(1, &gigatypes.StateChangeSet{
		Accounts: []gigatypes.AccountChange{{Address: addr, Account: contract}},
		Storage:  []gigatypes.StorageChange{{Address: addr, Key: key, Value: old}},
	}))
	require.NoError(t, db.CommitStateChanges(2, &gigatypes.StateChangeSet{
		Accounts: []gigatypes.AccountChange{{Address: addr, Prior: contract}, {Address: other, Account: contract}},
		Storage: []gigatypes.StorageChange{
			{Address: addr, Key: gigatypes.Hash{1}, Value: old},
			{Address: addr, Key: key, PriorValue: old, Delete: true},
			{Address: other, Key: key, Value: old},
		},
	}))
	require.NoError(t, db.CommitStateChanges(3, &gigatypes.StateChangeSet{
		Accounts: []gigatypes.AccountChange{{Address: addr, Account: contract}},
		Storage:  []gigatypes.StorageChange{{Address: addr, Key: key, Value: gigatypes.Hash{9}}},
	}))
	first := db.OpenArchiveTip(1)
	require.NotNil(t, first)
	defer first.Close()
	tip = 2
	require.NoError(t, db.CommitStateChanges(4, &gigatypes.StateChangeSet{}))
	second := db.OpenArchiveTip(1)
	require.NotNil(t, second)
	defer second.Close()
	require.Equal(t, int64(1), first.GetBlockHeight())
	require.Equal(t, int64(2), second.GetBlockHeight())
	account, ok := first.ReadAccount(addr)
	require.True(t, ok)
	require.Equal(t, uint64(1), account.Nonce)
	require.Equal(t, byte(7), account.Balance[31])
	require.Equal(t, crypto.Keccak256Hash(contract.Code), account.CodeHash)
	require.Equal(t, contract.Code, first.GetCode(addr))
	_, ok = first.ReadAccount(other)
	require.False(t, ok)
	_, ok = second.ReadAccount(addr)
	require.False(t, ok)
	require.Empty(t, second.GetCode(addr))
	require.Equal(t, old, first.GetStorage(addr, key))
	require.Zero(t, first.GetStorage(other, key))
	require.Zero(t, second.GetStorage(addr, key))
	require.Equal(t, old, second.GetStorage(other, key))
}

// BenchmarkPendingSlot measures a miss across blocks with 100,000 changed slots each.
func BenchmarkPendingSlot(b *testing.B) {
	for _, depth := range []int64{1, 10} {
		b.Run(fmt.Sprintf("%d_blocks", depth), func(b *testing.B) {
			tail := &archiveTail{latest: func() uint64 { return 1 }}
			for h := int64(2); h <= depth+1; h++ {
				changes := &gigatypes.StateChangeSet{Storage: make([]gigatypes.StorageChange, 100000)}
				for i := range changes.Storage {
					binary.BigEndian.PutUint64(changes.Storage[i].Key[24:], uint64(i)*2)
				}
				tail.record(h, changes)
			}
			var key gigatypes.Hash
			binary.BigEndian.PutUint64(key[24:], 99999)
			live := stateview.Empty(depth + 1)
			defer live.Close()
			b.Run("open_and_read", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					blocks, ok := tail.snapshot(depth+1, 1)
					if !ok {
						b.Fatal("missing pending blocks")
					}
					view := archiveTipView{ArchiveSnapshot: live, blocks: blocks}
					view.GetStorage(gigatypes.Address{}, key)
				}
			})
			b.Run("read", func(b *testing.B) {
				view := archiveTipView{ArchiveSnapshot: live, blocks: tail.blocks}
				b.ReportAllocs()
				for b.Loop() {
					view.GetStorage(gigatypes.Address{}, key)
				}
			})
		})
	}
}
