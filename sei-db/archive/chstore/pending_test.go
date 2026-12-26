package chstore

import (
	"context"
	"encoding/binary"
	"math/big"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
)

func TestPendingUndoAcrossBatches(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	writer := testWriter(t, cfg)
	require.NoError(t, writer.claimChain(t.Context(), testChain))
	require.NoError(t, writer.write(t.Context(), testBatch(t, 1, 1), time.Now()))

	// Stop publication of block 2 with the writer still owning its batch.
	writing, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	e, err := StartExporter(t.Context(), cfg, testChain, 1, func(n uint64) {
		if n == 2 {
			close(writing)
			<-resume
		}
	})
	require.NoError(t, err)
	t.Cleanup(func() { release(); require.NoError(t, e.Close()) })
	r, err := e.OpenReader(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })

	addr, key := common.Address{2}, common.Hash{1}
	oldCode := []byte{0x60, 0x11}
	before := gigatypes.AccountState{Balance: big.NewInt(7), Nonce: 8, Code: oldCode}
	second := testBlock(2)
	second.Changes = gigatypes.StateChangeSet{
		Accounts: []gigatypes.AccountChange{{Address: addr, Prior: before}},
		Storage:  []gigatypes.StorageChange{{Address: addr, Key: key, PriorValue: common.Hash{5}, Delete: true}},
	}
	require.NoError(t, e.ArchiveBlock(t.Context(), &second))
	e.mu.Lock()
	e.flush()
	e.mu.Unlock()
	select {
	case <-writing:
	case <-time.After(10 * time.Second):
		t.Fatal("writer did not reach publication")
	}

	third := testBlock(3)
	third.Changes = gigatypes.StateChangeSet{
		Accounts: []gigatypes.AccountChange{{Address: addr, Account: before}},
		Storage:  []gigatypes.StorageChange{{Address: addr, Key: key, Value: common.Hash{6}}},
	}
	require.NoError(t, e.ArchiveBlock(t.Context(), &third))
	fourth := testBlock(4)
	fourth.Changes = gigatypes.StateChangeSet{Storage: []gigatypes.StorageChange{
		{Address: addr, Key: key, PriorValue: common.Hash{6}},
		{Address: addr, Key: common.Hash{2}, PriorValue: common.Hash{9}},
		{Address: common.Address{3}, Key: key, PriorValue: common.Hash{7}},
	}}
	require.NoError(t, e.ArchiveBlock(t.Context(), &fourth))
	require.Equal(t, uint64(1), r.LatestBlock())
	_, err = r.BlockByNumber(t.Context(), 2)
	require.ErrorIs(t, err, archive.ErrNotFound)
	_, err = r.AccountAt(t.Context(), addr, 2, 4)
	require.ErrorIs(t, err, archive.ErrNotFound, "pending blocks are not queryable heights")

	check := func() {
		t.Helper()
		account, err := r.AccountAt(t.Context(), addr, 1, 4)
		require.NoError(t, err)
		require.Equal(t, gigatypes.Account{Nonce: 8, Balance: common.Hash{31: 7}, CodeHash: crypto.Keccak256Hash(oldCode)}, account)
		code, err := r.Code(t.Context(), account.CodeHash, 4)
		require.NoError(t, err)
		require.Equal(t, oldCode, code)
		got, err := r.StorageAt(t.Context(), addr, key, 1, 4)
		require.NoError(t, err)
		require.Equal(t, common.Hash{5}, got)
		_, err = r.StorageAt(t.Context(), addr, common.Hash{2}, 1, 3)
		require.ErrorIs(t, err, archive.ErrUnchanged, "a later change is outside the snapshot")
		got, err = r.StorageAt(t.Context(), addr, common.Hash{2}, 1, 4)
		require.NoError(t, err)
		require.Equal(t, common.Hash{9}, got)
	}
	check()
	release()
	check()
	require.NoError(t, e.Close())
	require.Equal(t, uint64(4), r.LatestBlock())
	check()
}

func TestPendingUndoWaitsForLocalCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &Exporter{cur: newBatch(), next: 2, pending: pendingUndo{added: make(chan struct{})}}
		e.latest.Store(1)
		r := &Reader{exporter: e, first: 1, latest: e.LatestBlock}
		addr, key := common.Address{2}, common.Hash{4}
		var got common.Hash
		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			got, err = r.StorageAt(t.Context(), addr, key, 1, 2)
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("returned before the exporter received block 2")
		default:
		}
		block := testBlock(2)
		block.Changes.Storage = []gigatypes.StorageChange{{Address: addr, Key: key, PriorValue: common.Hash{8}}}
		require.NoError(t, e.ArchiveBlock(t.Context(), &block))
		<-done
		require.NoError(t, err)
		require.Equal(t, common.Hash{8}, got)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = r.StorageAt(ctx, addr, key, 1, 3)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func BenchmarkPendingSlot(b *testing.B) {
	e := &Exporter{cur: newBatch(), next: 2}
	e.latest.Store(1)
	r := &Reader{exporter: e, first: 1, latest: e.LatestBlock}
	block := archive.ExecutedBlock{Changes: gigatypes.StateChangeSet{Storage: make([]gigatypes.StorageChange, 100000)}}
	for i := range block.Changes.Storage {
		binary.BigEndian.PutUint64(block.Changes.Storage[i].Key[24:], uint64(i)*2)
	}
	for n := uint64(2); n <= 11; n++ {
		block.Number = n
		require.NoError(b, e.pending.add(e.cur, &block))
	}
	var key common.Hash
	binary.BigEndian.PutUint64(key[24:], 99999)
	b.ReportAllocs()
	for b.Loop() {
		_, err := r.StorageAt(b.Context(), common.Address{}, key, 1, 11)
		if err != archive.ErrUnchanged {
			b.Fatal(err)
		}
	}
}
