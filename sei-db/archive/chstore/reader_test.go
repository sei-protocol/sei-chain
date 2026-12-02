package chstore

import (
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/clickhouse"
)

// testReader returns a reader of the archive in cfg, closed when the test ends.
func testReader(t *testing.T, cfg clickhouse.Config) *Reader {
	r, err := OpenReader(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	return r
}

// requireTransaction requires that got is transaction index of block.
func requireTransaction(t *testing.T, block archive.ExecutedBlock, index uint32, got *archive.Transaction) {
	t.Helper()
	want := block.Txs[index]
	wantBytes, err := want.Tx.MarshalBinary()
	require.NoError(t, err)
	gotBytes, err := got.Tx.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, wantBytes, gotBytes)
	require.Equal(t, want.Sender, got.Sender)
	require.Equal(t, index, got.Index)
	require.Equal(t, block.Number, got.BlockNumber)
	require.Equal(t, block.Hash, got.BlockHash)
	require.Equal(t, block.Time, got.BlockTime)
	require.Zero(t, block.BaseFee.Cmp(got.BaseFee), "base fee %s", got.BaseFee)
}

func TestTransactionByHash(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	// Both transactions of each block are locatable, so both payload encodings are read back: the
	// typed envelope of transaction 0 and the RLP list of the legacy transaction 1.
	b := newBatch()
	for n := uint64(1); n <= 3; n++ {
		block := testBlock(n)
		block.Txs[1].Locatable = true
		require.NoError(t, b.add(&block))
	}
	// Block 4 runs block 1's first transaction again, rejected for its stale nonce.
	replayed := testBlock(1).Txs[0]
	replay := testBlock(4)
	replay.Txs[1] = archive.Tx{Tx: replayed.Tx, Sender: replayed.Sender, Rejected: true, Locatable: true,
		Receipt: &ethtypes.Receipt{Type: replayed.Tx.Type(), TxHash: replayed.Tx.Hash(), CumulativeGasUsed: 60_000}}
	require.NoError(t, b.add(&replay))
	require.NoError(t, testWriter(t, cfg).write(t.Context(), b, time.Now()))
	r := testReader(t, cfg)

	for n := uint64(1); n <= 3; n++ {
		block := testBlock(n)
		for i := range block.Txs {
			got, err := r.TransactionByHash(t.Context(), block.Txs[i].Receipt.TxHash)
			require.NoError(t, err, "block %d transaction %d", n, i)
			requireTransaction(t, block, uint32(i), got) //nolint:gosec // two transactions
		}
	}
	got, err := r.TransactionByHash(t.Context(), replayed.Tx.Hash())
	require.NoError(t, err)
	require.Equal(t, uint64(1), got.BlockNumber, "a hash found twice resolves to the earliest")
}

func TestTransactionByHashFindsOnlyCommittedLocatableTransactions(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)
	r := testReader(t, cfg)
	_, err := r.TransactionByHash(t.Context(), testBlock(1).Txs[0].Receipt.TxHash)
	require.ErrorIs(t, err, archive.ErrNotFound, "an empty archive")

	require.NoError(t, w.write(t.Context(), testBatch(t, 1, 2), time.Now()))
	// Block 3 stops after its rows, before its commit, as a crash part way leaves it.
	interrupted, at := testBatch(t, 3, 3), time.Now()
	writePart(t, w, interrupted, at, tableBlocks, tableTxs, tableTxLocator)
	_, err = r.TransactionByHash(t.Context(), common.Hash{0x99})
	require.ErrorIs(t, err, archive.ErrNotFound, "an unknown hash")
	_, err = r.TransactionByHash(t.Context(), testBlock(1).Txs[1].Receipt.TxHash)
	require.ErrorIs(t, err, archive.ErrNotFound, "a transaction that is not locatable")
	_, err = r.TransactionByHash(t.Context(), testBlock(3).Txs[0].Receipt.TxHash)
	require.ErrorIs(t, err, archive.ErrNotFound, "a block above the newest commit")

	require.NoError(t, w.write(t.Context(), interrupted, at))
	got, err := r.TransactionByHash(t.Context(), testBlock(3).Txs[0].Receipt.TxHash)
	require.NoError(t, err, "once committed")
	requireTransaction(t, testBlock(3), 0, got)
}

func TestTransactionByHashWithoutClickHouse(t *testing.T) {
	r := testReader(t, clickhouse.Config{Addr: "127.0.0.1:1", Database: "sei_archive_test"})
	_, err := r.TransactionByHash(t.Context(), common.Hash{1})
	require.Error(t, err)
	require.NotErrorIs(t, err, archive.ErrNotFound)
}

func TestTransactionByHashGivesUpOnAServerThatDoesNotAnswer(t *testing.T) {
	// The listener accepts connections and never answers them.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var (
		mu    sync.Mutex
		conns []net.Conn
	)
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	r := testReader(t, clickhouse.Config{Addr: ln.Addr().String(), Database: "sei_archive_test"})

	start := time.Now()
	_, err = r.TransactionByHash(t.Context(), common.Hash{1})
	require.Error(t, err)
	require.NotErrorIs(t, err, archive.ErrNotFound)
	// ch-go's own read timeout is 3s.
	require.Less(t, time.Since(start), lookupTimeout+time.Second)
}

func TestBigFromU256(t *testing.T) {
	for _, v := range []*big.Int{new(big.Int), big.NewInt(7), new(big.Int).Lsh(big.NewInt(3), 200)} {
		require.Zero(t, v.Cmp(bigFromU256(u256(v))), "%s", v)
	}
}
