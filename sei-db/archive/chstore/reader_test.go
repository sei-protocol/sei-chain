package chstore

import (
	"errors"
	"fmt"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/clickhouse"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
)

// testReader returns a reader of the archive in cfg of a chain whose first block is 1, with head as the newest
// committed block, closed when the test ends.
func testReader(t *testing.T, cfg clickhouse.Config, head uint64) *Reader {
	r, err := newReader(cfg, 1, func() uint64 { return head })
	require.NoError(t, err)
	r.first = 1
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
	require.Equal(t, block.UnixNano, got.BlockUnixNano)
	require.Zero(t, block.BaseFee.Cmp(got.BaseFee), "base fee %s", got.BaseFee)
}

func TestTransactionByHash(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	// Each block holds a typed transaction and a legacy one, so both payload encodings are read back:
	// the typed envelope and the RLP list.
	b := testBatch(t, 1, 3)
	// Block 4 holds block 1's first transaction again.
	replayed := testBlock(1).Txs[0]
	replay := testBlock(4)
	replay.Txs[1] = archive.Tx{Tx: replayed.Tx, Sender: replayed.Sender,
		Receipt: &ethtypes.Receipt{Type: replayed.Tx.Type(), TxHash: replayed.Tx.Hash(), CumulativeGasUsed: 60_000}}
	require.NoError(t, b.add(&replay))
	require.NoError(t, testWriter(t, cfg).write(t.Context(), b, time.Now()))
	r := testReader(t, cfg, 4)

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

func TestTransactionByHashFindsOnlyCommittedTransactions(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)
	r := testReader(t, cfg, 0)
	_, err := r.TransactionByHash(t.Context(), testBlock(1).Txs[0].Receipt.TxHash)
	require.ErrorIs(t, err, archive.ErrNotFound, "an empty archive")

	require.NoError(t, w.write(t.Context(), testBatch(t, 1, 2), time.Now()))
	r.latest = func() uint64 { return 2 }
	// Block 3 stops after its rows, before its commit, as a crash part way leaves it.
	interrupted, at := testBatch(t, 3, 3), time.Now()
	writePart(t, w, interrupted, at, tableBlocks, tableTxs, tableTxLocator)
	_, err = r.TransactionByHash(t.Context(), common.Hash{0x99})
	require.ErrorIs(t, err, archive.ErrNotFound, "an unknown hash")
	_, err = r.TransactionByHash(t.Context(), testBlock(3).Txs[0].Receipt.TxHash)
	require.ErrorIs(t, err, archive.ErrNotFound, "a block above the newest commit")

	require.NoError(t, w.write(t.Context(), interrupted, at))
	r.latest = func() uint64 { return 3 }
	got, err := r.TransactionByHash(t.Context(), testBlock(3).Txs[0].Receipt.TxHash)
	require.NoError(t, err, "once committed")
	requireTransaction(t, testBlock(3), 0, got)
}

func TestTransactionByHashWithoutClickHouse(t *testing.T) {
	r := testReader(t, clickhouse.Config{Addr: "127.0.0.1:1", Database: "sei_archive_test"}, 1)
	_, err := r.TransactionByHash(t.Context(), common.Hash{1})
	require.Error(t, err)
	require.NotErrorIs(t, err, archive.ErrNotFound)
}

// A state read above the archive's head is answered without the server: the archive holds no such block.
func TestStateReadsAboveTheHeadWithoutClickHouse(t *testing.T) {
	r := testReader(t, clickhouse.Config{Addr: "127.0.0.1:1", Database: "sei_archive_test"}, 4)
	_, newest, err := r.AccountAt(t.Context(), common.Address{1}, 5)
	require.ErrorIs(t, err, archive.ErrNotFound)
	require.Equal(t, uint64(4), newest)
	_, newest, err = r.StorageAt(t.Context(), common.Address{1}, common.Hash{2}, 5)
	require.ErrorIs(t, err, archive.ErrNotFound)
	require.Equal(t, uint64(4), newest)

	_, _, err = r.AccountAt(t.Context(), common.Address{1}, 4)
	require.Error(t, err, "a read at the head reaches the server")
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
	r := testReader(t, clickhouse.Config{Addr: ln.Addr().String(), Database: "sei_archive_test"}, 1)

	start := time.Now()
	_, err = r.TransactionByHash(t.Context(), common.Hash{1})
	require.Error(t, err)
	require.NotErrorIs(t, err, archive.ErrNotFound)
	// ch-go's own read timeout is 3s.
	require.Less(t, time.Since(start), lookupTimeout+time.Second)
}

// requireReceipt requires that got is transaction index of block with its receipt.
func requireReceipt(t *testing.T, block archive.ExecutedBlock, index uint, got *archive.Tx) {
	t.Helper()
	want := block.Txs[index]
	wantBytes, err := want.Tx.MarshalBinary()
	require.NoError(t, err)
	gotBytes, err := got.Tx.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, wantBytes, gotBytes)
	require.Equal(t, want.Sender, got.Sender)

	wantReceipt := *want.Receipt
	wantReceipt.BlockNumber = new(big.Int).SetUint64(block.Number)
	wantReceipt.BlockHash = block.Hash
	wantReceipt.TransactionIndex = index
	wantReceipt.Logs = nil
	for _, lg := range want.Receipt.Logs {
		lg := *lg
		lg.BlockNumber, lg.BlockHash, lg.TxHash, lg.TxIndex = block.Number, block.Hash, want.Receipt.TxHash, index
		wantReceipt.Logs = append(wantReceipt.Logs, &lg)
	}
	wantReceipt.Bloom = ethtypes.CreateBloom(&wantReceipt)
	gotReceipt := *got.Receipt
	require.Zero(t, wantReceipt.EffectiveGasPrice.Cmp(gotReceipt.EffectiveGasPrice), "effective gas price %s", gotReceipt.EffectiveGasPrice)
	gotReceipt.EffectiveGasPrice = wantReceipt.EffectiveGasPrice
	require.Equal(t, wantReceipt, gotReceipt)
}

func TestReceiptByHash(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	// Each block holds a typed transaction that creates a contract and logs, and a reverted legacy one, so both
	// payload encodings are read back: the typed envelope and the RLP list.
	b := testBatch(t, 1, 3)
	// Block 4 holds block 1's first transaction again.
	replayed := testBlock(1).Txs[0]
	replay := testBlock(4)
	replay.Txs[1] = archive.Tx{Tx: replayed.Tx, Sender: replayed.Sender,
		Receipt: &ethtypes.Receipt{Type: replayed.Tx.Type(), TxHash: replayed.Tx.Hash(), CumulativeGasUsed: 60_000}}
	require.NoError(t, b.add(&replay))
	require.NoError(t, testWriter(t, cfg).write(t.Context(), b, time.Now()))
	r := testReader(t, cfg, 4)

	for n := uint64(1); n <= 3; n++ {
		block := testBlock(n)
		for i := range block.Txs {
			got, err := r.ReceiptByHash(t.Context(), block.Txs[i].Receipt.TxHash)
			require.NoError(t, err, "block %d transaction %d", n, i)
			requireReceipt(t, block, uint(i), got) //nolint:gosec // two transactions
		}
		got, err := r.ReceiptByHash(t.Context(), block.Txs[0].Receipt.TxHash)
		require.NoError(t, err)
		require.True(t, ethtypes.BloomLookup(got.Receipt.Bloom, block.Txs[0].Receipt.Logs[0].Address), "the bloom holds the log")
	}
	got, err := r.ReceiptByHash(t.Context(), replayed.Tx.Hash())
	require.NoError(t, err)
	require.Equal(t, uint64(1), got.Receipt.BlockNumber.Uint64(), "a hash found twice resolves to the earliest")
	require.Len(t, got.Receipt.Logs, 1, "with the earliest's logs")
}

func TestReceiptByHashFindsOnlyCommittedTransactions(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)
	r := testReader(t, cfg, 0)
	_, err := r.ReceiptByHash(t.Context(), testBlock(1).Txs[0].Receipt.TxHash)
	require.ErrorIs(t, err, archive.ErrNotFound, "an empty archive")

	require.NoError(t, w.write(t.Context(), testBatch(t, 1, 2), time.Now()))
	r.latest = func() uint64 { return 2 }
	// Block 3 stops after its rows, before its commit, as a crash part way leaves it.
	interrupted, at := testBatch(t, 3, 3), time.Now()
	writePart(t, w, interrupted, at, tableBlocks, tableTxs, tableTxLocator)
	_, err = r.ReceiptByHash(t.Context(), common.Hash{0x99})
	require.ErrorIs(t, err, archive.ErrNotFound, "an unknown hash")
	_, err = r.ReceiptByHash(t.Context(), testBlock(3).Txs[0].Receipt.TxHash)
	require.ErrorIs(t, err, archive.ErrNotFound, "a block above the newest commit")

	require.NoError(t, w.write(t.Context(), interrupted, at))
	r.latest = func() uint64 { return 3 }
	got, err := r.ReceiptByHash(t.Context(), testBlock(3).Txs[0].Receipt.TxHash)
	require.NoError(t, err, "once committed")
	requireReceipt(t, testBlock(3), 0, got)
}

func TestBlockReceipts(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)
	b := testBatch(t, 1, 3)
	empty := testBlock(4)
	empty.Txs, empty.GasUsed = nil, 0
	require.NoError(t, b.add(&empty))
	require.NoError(t, w.write(t.Context(), b, time.Now()))
	r := testReader(t, cfg, 3)

	for n := uint64(1); n <= 3; n++ {
		block := testBlock(n)
		got, err := r.BlockReceipts(t.Context(), n)
		require.NoError(t, err, "block %d", n)
		require.Len(t, got, len(block.Txs))
		for i := range block.Txs {
			requireReceipt(t, block, uint(i), got[i]) //nolint:gosec // two transactions
		}
	}
	_, err := r.BlockReceipts(t.Context(), 4)
	require.ErrorIs(t, err, archive.ErrNotFound, "a block above the newest commit")

	r.latest = func() uint64 { return 4 }
	got, err := r.BlockReceipts(t.Context(), 4)
	require.NoError(t, err)
	require.Empty(t, got, "a block that executed no transactions")
	_, err = r.BlockReceipts(t.Context(), 5)
	require.ErrorIs(t, err, archive.ErrNotFound, "a block the archive does not hold")
}

// requireBlock requires that got is block.
func requireBlock(t *testing.T, block archive.ExecutedBlock, got *archive.Block) {
	t.Helper()
	require.Equal(t, block.Number, got.Number)
	require.Equal(t, block.Hash, got.Hash)
	require.Equal(t, block.ParentHash, got.ParentHash)
	require.Equal(t, block.UnixNano, got.UnixNano)
	require.Equal(t, block.GasUsed, got.GasUsed)
	require.Zero(t, block.BaseFee.Cmp(got.BaseFee), "base fee %s", got.BaseFee)
	require.Len(t, got.Txs, len(block.Txs))
	for i, tx := range block.Txs {
		want, err := tx.Tx.MarshalBinary()
		require.NoError(t, err)
		require.Equal(t, want, got.Txs[i], "transaction %d", i)
	}
}

func TestBlockByNumberAndHash(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	b := testBatch(t, 1, 3)
	empty := testBlock(4)
	empty.Txs, empty.GasUsed = nil, 0
	require.NoError(t, b.add(&empty))
	require.NoError(t, testWriter(t, cfg).write(t.Context(), b, time.Now()))
	r := testReader(t, cfg, 4)

	// Every test block's hash has the same first eight bytes, so a read by hash tells them apart by the full hash.
	for _, block := range []archive.ExecutedBlock{testBlock(1), testBlock(2), testBlock(3), empty} {
		got, err := r.BlockByNumber(t.Context(), block.Number)
		require.NoError(t, err, "block %d", block.Number)
		requireBlock(t, block, got)
		got, err = r.BlockByHash(t.Context(), block.Hash)
		require.NoError(t, err, "block %d by hash", block.Number)
		requireBlock(t, block, got)
		got, err = r.BlockHeader(t.Context(), block.Number)
		require.NoError(t, err, "header of block %d", block.Number)
		header := block
		header.Txs = nil
		requireBlock(t, header, got)
	}
	_, err := r.BlockByNumber(t.Context(), 5)
	require.ErrorIs(t, err, archive.ErrNotFound, "a block the archive does not hold")
	_, err = r.BlockHeader(t.Context(), 5)
	require.ErrorIs(t, err, archive.ErrNotFound, "the header of a block the archive does not hold")
	_, err = r.BlockByHash(t.Context(), common.Hash{0x99})
	require.ErrorIs(t, err, archive.ErrNotFound, "an unknown hash")
	_, err = r.BlockByHash(t.Context(), common.BytesToHash([]byte{0xb0, 9}))
	require.ErrorIs(t, err, archive.ErrNotFound, "an unknown hash with a known prefix")
}

func TestBlockReadsFindOnlyCommittedBlocks(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)
	r := testReader(t, cfg, 0)
	_, err := r.BlockByNumber(t.Context(), 1)
	require.ErrorIs(t, err, archive.ErrNotFound, "an empty archive")

	require.NoError(t, w.write(t.Context(), testBatch(t, 1, 2), time.Now()))
	r.latest = func() uint64 { return 2 }
	// Block 3 stops after its header, before its transactions and its commit, as a crash part way leaves it.
	interrupted, at := testBatch(t, 3, 3), time.Now()
	writePart(t, w, interrupted, at, tableBlocks, tableBlockLocator)
	_, err = r.BlockByNumber(t.Context(), 3)
	require.ErrorIs(t, err, archive.ErrNotFound, "a block above the newest commit")
	_, err = r.BlockByHash(t.Context(), testBlock(3).Hash)
	require.ErrorIs(t, err, archive.ErrNotFound, "a block above the newest commit, by hash")
	_, err = r.BlockHeader(t.Context(), 3)
	require.ErrorIs(t, err, archive.ErrNotFound, "the header of a block above the newest commit")

	r.latest = func() uint64 { return 3 }
	_, err = r.BlockByNumber(t.Context(), 3)
	require.ErrorContains(t, err, "lists 2 transactions but holds 0", "a committed block missing its transactions")
	require.NotErrorIs(t, err, archive.ErrNotFound)

	require.NoError(t, w.write(t.Context(), interrupted, at))
	got, err := r.BlockByNumber(t.Context(), 3)
	require.NoError(t, err, "once committed")
	requireBlock(t, testBlock(3), got)
}

func TestBigFromU256(t *testing.T) {
	for _, v := range []*big.Int{new(big.Int), big.NewInt(7), new(big.Int).Lsh(big.NewInt(3), 200)} {
		require.Zero(t, v.Cmp(bigFromU256(u256(v))), "%s", v)
	}
}

// contractOf returns the contract that block n deploys, changing it in no other block.
func contractOf(n uint64) gigatypes.AccountChange {
	return testBlock(n).Changes.Accounts[1]
}

func TestAccountAt(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)
	require.NoError(t, w.write(t.Context(), testBatch(t, 1, 3), time.Now()))
	// Block 4 stops after its account rows, before its commit.
	writePart(t, w, testBatch(t, 4, 4), time.Now(), tableAccountHistory, tableAccountChanges)
	r := testReader(t, cfg, 3)

	// The sender changes in every block.
	sender := testBlock(1).Changes.Accounts[0].Address
	got, newest, err := r.AccountAt(t.Context(), sender, 2)
	require.NoError(t, err)
	require.Equal(t, gigatypes.Account{Balance: common.BigToHash(big.NewInt(900)), Nonce: 6, CodeHash: ethtypes.EmptyCodeHash}, got)
	require.Equal(t, uint64(3), newest, "the newest committed block")

	got, _, err = r.AccountAt(t.Context(), contractOf(1).Address, 3)
	require.NoError(t, err)
	require.Equal(t, gigatypes.Account{CodeHash: crypto.Keccak256Hash(contractOf(1).Account.Code)}, got,
		"the state block 1 left")

	// The archive starts at the chain's first block, so an account first changed later, never changed, or
	// changed only past the newest commit is the empty account the chain started with.
	for _, addr := range []common.Address{contractOf(3).Address, {0x99}, contractOf(4).Address} {
		got, newest, err = r.AccountAt(t.Context(), addr, 2)
		require.NoError(t, err, "%s", addr)
		require.Equal(t, gigatypes.Account{CodeHash: ethtypes.EmptyCodeHash}, got, "%s", addr)
		require.Equal(t, uint64(3), newest)
	}

	for _, block := range []uint64{0, 4} {
		_, _, err = r.AccountAt(t.Context(), sender, block)
		require.ErrorIs(t, err, archive.ErrNotFound, "block %d is outside the archive", block)
	}
}

func TestAccountAtFailsOnAChangeOfAnotherAccountWithTheSameKey(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	require.NoError(t, testWriter(t, cfg).write(t.Context(), testBatch(t, 1, 3), time.Now()))
	// A change in block 2 of an account whose key is the contract's leaves only a history row under the key.
	contract := contractOf(1)
	exec(t, cfg, cfg.Database, fmt.Sprintf("INSERT INTO %s (address, block_number) VALUES (unhex('%x'), 2)",
		tableAccountHistory, contract.Address[:]))
	r := testReader(t, cfg, 3)

	_, _, err := r.AccountAt(t.Context(), contract.Address, 3)
	require.ErrorContains(t, err, "lists a change of account")
	require.NotErrorIs(t, err, archive.ErrNotFound)
}

func TestAccountAtAroundTheArchivesFirstBlock(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)
	r := testReader(t, cfg, 0)
	sender := testBlock(5).Changes.Accounts[0].Address
	_, _, err := r.AccountAt(t.Context(), sender, 5)
	require.ErrorIs(t, err, archive.ErrNotFound, "an empty archive")

	// The archive starts at block 5, as an exporter opening it records.
	require.NoError(t, w.recordStart(t.Context(), 5))
	require.NoError(t, w.write(t.Context(), testBatch(t, 5, 6), time.Now()))
	r, err = OpenReader(t.Context(), cfg, 1, func() uint64 { return 6 })
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	_, _, err = r.AccountAt(t.Context(), sender, 4)
	require.ErrorIs(t, err, archive.ErrNotFound, "a block before the archive's first")
	got, newest, err := r.AccountAt(t.Context(), sender, 5)
	require.NoError(t, err)
	require.Equal(t, uint64(12), got.Nonce, "the nonce block 5 left")
	require.Equal(t, uint64(6), newest)

	// The archive starts after the chain's first block, so it holds an account's state before its first block
	// only when no block it holds changed the account.
	_, newest, err = r.AccountAt(t.Context(), common.Address{0x99}, 5)
	require.ErrorIs(t, err, archive.ErrUnchanged, "an account no block of the archive changed")
	require.Equal(t, uint64(6), newest)
	_, _, err = r.AccountAt(t.Context(), contractOf(6).Address, 5)
	require.ErrorIs(t, err, archive.ErrNotFound, "an account the archive changes only after block 5")
}

func TestStorageAtFailsOnAChangeOfAnotherSlotWithTheSameKey(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	require.NoError(t, testWriter(t, cfg).write(t.Context(), testBatch(t, 1, 3), time.Now()))
	// A change in block 2 of a slot whose key is this one's leaves only a history row under the key.
	written := testBlock(1).Changes.Storage[0]
	exec(t, cfg, cfg.Database, fmt.Sprintf("INSERT INTO %s (address, slot, block_number) VALUES (unhex('%x'), unhex('%x'), 2)",
		tableStorageHistory, written.Address[:], written.Key[:]))
	r := testReader(t, cfg, 3)

	_, _, err := r.StorageAt(t.Context(), written.Address, written.Key, 3)
	require.ErrorContains(t, err, "lists a change of slot")
	require.NotErrorIs(t, err, archive.ErrNotFound)
}

func TestStorageAt(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	require.NoError(t, testWriter(t, cfg).write(t.Context(), testBatch(t, 1, 3), time.Now()))
	r := testReader(t, cfg, 3)
	// Block n writes slot 0x51 of its contract and clears slot 0x52.
	written, cleared := testBlock(1).Changes.Storage[0], testBlock(1).Changes.Storage[1]

	got, _, err := r.StorageAt(t.Context(), written.Address, written.Key, 3)
	require.NoError(t, err)
	require.Equal(t, written.Value, got)
	got, _, err = r.StorageAt(t.Context(), cleared.Address, cleared.Key, 3)
	require.NoError(t, err)
	require.Zero(t, got, "a cleared slot")

	later := testBlock(3).Changes.Storage[0]
	got, _, err = r.StorageAt(t.Context(), later.Address, later.Key, 2)
	require.NoError(t, err)
	require.Zero(t, got, "a slot first changed later")
	got, newest, err := r.StorageAt(t.Context(), written.Address, common.Hash{0x99}, 2)
	require.NoError(t, err)
	require.Zero(t, got, "a slot never changed")
	require.Equal(t, uint64(3), newest)
}

func TestCode(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	require.NoError(t, testWriter(t, cfg).write(t.Context(), testBatch(t, 1, 1), time.Now()))
	r := testReader(t, cfg, 1)
	code := contractOf(1).Account.Code

	got, err := r.Code(t.Context(), crypto.Keccak256Hash(code))
	require.NoError(t, err)
	require.Equal(t, code, got)
	_, err = r.Code(t.Context(), common.Hash{0x99})
	require.ErrorIs(t, err, archive.ErrNotFound)
}

// logOf returns the log testBlock(n) holds, as FilterLogs yields it.
func logOf(n uint64) *ethtypes.Log {
	block := testBlock(n)
	fixture := block.Txs[0].Receipt.Logs[0]
	return &ethtypes.Log{
		Address:     fixture.Address,
		Topics:      fixture.Topics,
		Data:        fixture.Data,
		BlockNumber: n,
		BlockHash:   block.Hash,
		TxHash:      block.Txs[0].Receipt.TxHash,
		Index:       fixture.Index,
	}
}

// collectLogs returns the logs FilterLogs yields for blocks from through to that crit matches.
func collectLogs(t *testing.T, r *Reader, from, to uint64, crit filters.FilterCriteria) []*ethtypes.Log {
	t.Helper()
	var got []*ethtypes.Log
	require.NoError(t, r.FilterLogs(t.Context(), from, to, crit, func(lg *ethtypes.Log) error {
		got = append(got, lg)
		return nil
	}))
	return got
}

func TestFilterLogs(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)
	require.NoError(t, w.recordStart(t.Context(), 1))
	require.NoError(t, w.write(t.Context(), testBatch(t, 1, 3), time.Now()))
	r, err := OpenReader(t.Context(), cfg, 1, func() uint64 { return 3 })
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	require.Equal(t, uint64(1), r.FirstBlock())

	all := []*ethtypes.Log{logOf(1), logOf(2), logOf(3)}
	require.Equal(t, all, collectLogs(t, r, 1, 3, filters.FilterCriteria{}), "every log, in block order")
	require.Equal(t, []*ethtypes.Log{logOf(2)}, collectLogs(t, r, 2, 2, filters.FilterCriteria{}), "one block")

	byAddress := filters.FilterCriteria{Addresses: []common.Address{logOf(1).Address, logOf(3).Address}}
	require.Equal(t, []*ethtypes.Log{logOf(1), logOf(3)}, collectLogs(t, r, 1, 3, byAddress), "by address")

	byTopic := filters.FilterCriteria{Topics: [][]common.Hash{{{0x70}}}}
	require.Equal(t, all, collectLogs(t, r, 1, 3, byTopic), "by topic at position 0")
	none := filters.FilterCriteria{Topics: [][]common.Hash{{{0x71}}}}
	require.Empty(t, collectLogs(t, r, 1, 3, none), "a topic no log holds")
	// The logs hold one topic, so a filter on position 1 matches none.
	secondPosition := filters.FilterCriteria{Topics: [][]common.Hash{nil, {{0x70}}}}
	require.Empty(t, collectLogs(t, r, 1, 3, secondPosition), "a position beyond the logs' topics")
	// Under the strict topic count a filter with two positions needs two topics, even if both are wildcards.
	wildcards := filters.FilterCriteria{Topics: [][]common.Hash{nil, nil}}
	require.Empty(t, collectLogs(t, r, 1, 3, wildcards), "a wildcard position beyond the logs' topics")
	// A position matches any of its listed topics, and an address any of its listed addresses.
	anyOf := filters.FilterCriteria{
		Addresses: []common.Address{logOf(1).Address, logOf(2).Address},
		Topics:    [][]common.Hash{{{0x71}, {0x70}}},
	}
	require.Equal(t, []*ethtypes.Log{logOf(1), logOf(2)}, collectLogs(t, r, 1, 3, anyOf), "lists match any of their values")

	// Blocks above the committed head are not read, even when the range asks for them.
	behind := testReader(t, cfg, 2)
	require.Equal(t, []*ethtypes.Log{logOf(1), logOf(2)}, collectLogs(t, behind, 1, 3, filters.FilterCriteria{}))

	// A failure yield returns stops the scan and comes back as it is.
	stop := errors.New("stop")
	calls := 0
	err = r.FilterLogs(t.Context(), 1, 3, filters.FilterCriteria{}, func(*ethtypes.Log) error {
		calls++
		return stop
	})
	require.ErrorIs(t, err, stop)
	require.Equal(t, 1, calls, "no log after the one yield refused")
}

func TestOpenReaderRequiresArchiveStart(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	latest := func() uint64 { return 4 }
	_, err := OpenReader(t.Context(), cfg, 1, latest)
	require.ErrorContains(t, err, "no recorded start")
	require.NoError(t, testWriter(t, cfg).recordStart(t.Context(), 5))
	r, err := OpenReader(t.Context(), cfg, 1, latest)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	require.Equal(t, uint64(5), r.FirstBlock())
	require.Equal(t, uint64(4), r.LatestBlock())
}

func TestBlockStatsRange(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)
	require.NoError(t, w.recordStart(t.Context(), 5))
	b := testBatch(t, 5, 5)
	topicless := testBlock(6)
	topicless.Txs[0].Receipt.Logs[0].Topics = []common.Hash{}
	require.NoError(t, b.add(&topicless))
	empty := testBlock(7)
	empty.Txs, empty.GasUsed = nil, 0
	require.NoError(t, b.add(&empty))
	uncommitted := testBlock(8)
	require.NoError(t, b.add(&uncommitted))
	require.NoError(t, w.write(t.Context(), b, time.Now()))
	r, err := OpenReader(t.Context(), cfg, 1, func() uint64 { return 7 })
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })

	tx, err := r.ReceiptByHash(t.Context(), topicless.Txs[0].Tx.Hash())
	require.NoError(t, err)
	require.Equal(t, []common.Hash{}, tx.Receipt.Logs[0].Topics)
	txs, err := r.BlockReceipts(t.Context(), 6)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{}, txs[0].Receipt.Logs[0].Topics)
	logs := collectLogs(t, r, 6, 6, filters.FilterCriteria{})
	require.Equal(t, []common.Hash{}, logs[0].Topics)

	bloom, err := r.BlockBloom(t.Context(), 5)
	require.NoError(t, err)
	require.Equal(t, ethtypes.CreateBloom(testBlock(5).Txs[0].Receipt), bloom)
	_, err = r.BlockBloom(t.Context(), 8)
	require.ErrorIs(t, err, archive.ErrNotFound)

	headers, err := r.BlockStatsRange(t.Context(), 1, 8, nil)
	require.NoError(t, err)
	require.Len(t, headers, 3)
	require.Equal(t, uint64(81_000), headers[5].TotalGasUsed)
	require.Equal(t, uint32(2), headers[5].TxCount)
	require.Empty(t, headers[5].PricePercentiles)
	require.Zero(t, headers[7].TotalGasUsed)

	rows, err := r.BlockStatsRange(t.Context(), 5, 8, []float64{0, 42, 74, 75, 100})
	require.NoError(t, err)
	require.Len(t, rows, 3)
	for _, n := range []uint64{5, 6} {
		stats := rows[n]
		require.Equal(t, uint64(81_000), stats.PricedGasUsed)
		for p, want := range map[float64]int64{0: 7, 42: 7, 74: 7, 75: 10, 100: 10} {
			got, ok := stats.PriceAt(p)
			require.True(t, ok)
			require.Equal(t, big.NewInt(want), got, "block %d percentile %v", n, p)
		}
	}
	require.Empty(t, rows[7].PricePercentiles)
	require.Equal(t, headers[7], rows[7])

	// Base fees cover the committed blocks only.
	baseFees, err := r.BaseFeeRange(t.Context(), 1, 8)
	require.NoError(t, err)
	require.Equal(t, map[uint64]*big.Int{5: big.NewInt(7), 6: big.NewInt(7), 7: big.NewInt(7)}, baseFees)
	baseFees, err = r.BaseFeeRange(t.Context(), 8, 9)
	require.NoError(t, err)
	require.Empty(t, baseFees)
}

// blockStartFromPointReads returns the state BlockStart must return for block, which r holds: each account and slot
// block changed and each account whose storage it changed, as AccountAt, StorageAt and Code read it after the block
// before, leaving out those they answer with an error.
func blockStartFromPointReads(t *testing.T, r *Reader, block archive.ExecutedBlock) *archive.State {
	t.Helper()
	want := &archive.State{Accounts: map[common.Address]gigatypes.Account{}, Slots: map[archive.Slot]common.Hash{}, Code: map[common.Hash][]byte{}}
	addresses := map[common.Address]bool{}
	for _, change := range block.Changes.Accounts {
		addresses[change.Address] = true
	}
	for _, change := range block.Changes.Storage {
		addresses[change.Address] = true
		value, _, err := r.StorageAt(t.Context(), change.Address, change.Key, block.Number-1)
		if err == nil {
			want.Slots[archive.Slot{Address: change.Address, Key: change.Key}] = value
		}
	}
	for addr := range addresses {
		account, _, err := r.AccountAt(t.Context(), addr, block.Number-1)
		if err != nil {
			continue
		}
		want.Accounts[addr] = account
		if account.CodeHash != ethtypes.EmptyCodeHash {
			code, err := r.Code(t.Context(), account.CodeHash)
			require.NoError(t, err)
			want.Code[account.CodeHash] = code
		}
	}
	return want
}

func TestBlockStart(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)
	require.NoError(t, w.write(t.Context(), testBatch(t, 1, 3), time.Now()))
	// Block 4 also writes block 1's slots and changes block 2's contract.
	block := testBlock(4)
	written, cleared := testBlock(1).Changes.Storage[0], testBlock(1).Changes.Storage[1]
	block.Changes.Storage = append(block.Changes.Storage,
		gigatypes.StorageChange{Address: written.Address, Key: written.Key, Value: common.Hash{0x4a}},
		gigatypes.StorageChange{Address: cleared.Address, Key: cleared.Key, Value: common.Hash{0x4b}})
	block.Changes.Accounts = append(block.Changes.Accounts, gigatypes.AccountChange{
		Address: contractOf(2).Address,
		Account: gigatypes.AccountState{Balance: big.NewInt(5), Code: contractOf(2).Account.Code},
		Prior:   gigatypes.AccountState{Code: contractOf(2).Account.Code},
	})
	b := newBatch()
	require.NoError(t, b.add(&block))
	require.NoError(t, w.write(t.Context(), b, time.Now()))
	r := testReader(t, cfg, 4)

	got, err := r.BlockStart(t.Context(), 4)
	require.NoError(t, err)
	require.Equal(t, blockStartFromPointReads(t, r, block), got)
	sender := block.Changes.Accounts[0].Address
	require.Equal(t, uint64(8), got.Accounts[sender].Nonce, "the nonce block 3 left")
	require.Equal(t, gigatypes.Account{CodeHash: ethtypes.EmptyCodeHash}, got.Accounts[contractOf(4).Address],
		"an account block 4 creates")
	require.Equal(t, crypto.Keccak256Hash(contractOf(1).Account.Code), got.Accounts[written.Address].CodeHash,
		"an account whose storage block 4 changes")
	require.Equal(t, contractOf(1).Account.Code, got.Code[got.Accounts[written.Address].CodeHash])
	require.Equal(t, written.Value, got.Slots[archive.Slot{Address: written.Address, Key: written.Key}])
	require.Contains(t, got.Slots, archive.Slot{Address: cleared.Address, Key: cleared.Key})
	require.Zero(t, got.Slots[archive.Slot{Address: cleared.Address, Key: cleared.Key}], "a cleared slot")
	require.Len(t, got.Slots, 4)

	// An archive that starts after the chain's first block leaves out what no block it holds changed before.
	partial := testConfig(t)
	require.NoError(t, migrate(t.Context(), partial))
	midWriter := testWriter(t, partial)
	require.NoError(t, midWriter.write(t.Context(), testBatch(t, 2, 3), time.Now()))
	require.NoError(t, midWriter.write(t.Context(), b, time.Now()))
	midChain := testReader(t, partial, 4)
	midChain.first = 2
	got, err = midChain.BlockStart(t.Context(), 4)
	require.NoError(t, err)
	require.Equal(t, blockStartFromPointReads(t, midChain, block), got)
	require.NotContains(t, got.Accounts, contractOf(4).Address, "an account block 4 creates")
	require.Contains(t, got.Accounts, sender)
	_, err = midChain.BlockStart(t.Context(), 1)
	require.ErrorIs(t, err, archive.ErrNotFound)

	got, err = r.BlockStart(t.Context(), 1)
	require.NoError(t, err)
	require.Empty(t, got.Accounts, "the archive does not hold the state before its first block")
	require.Empty(t, got.Slots)
	_, err = r.BlockStart(t.Context(), 5)
	require.ErrorIs(t, err, archive.ErrNotFound, "a block the archive has not committed")
}

func TestBlockStartLeavesOlderChangesForPointReads(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	const number = preloadBlocks + 2
	b := testBatch(t, 1, number-1)
	block := testBlock(number)
	change := testBlock(1).Changes.Storage[0]
	block.Changes.Storage = append(block.Changes.Storage, gigatypes.StorageChange{Address: change.Address, Key: change.Key, Delete: true})
	require.NoError(t, b.add(&block))
	require.NoError(t, testWriter(t, cfg).write(t.Context(), b, time.Now()))
	r := testReader(t, cfg, number)
	state, err := r.BlockStart(t.Context(), number)
	require.NoError(t, err)
	require.Contains(t, state.Accounts, block.Changes.Accounts[0].Address)
	require.NotContains(t, state.Accounts, change.Address)
	require.NotContains(t, state.Slots, archive.Slot{Address: change.Address, Key: change.Key})
	account, _, err := r.AccountAt(t.Context(), change.Address, number-1)
	require.NoError(t, err)
	require.Equal(t, crypto.Keccak256Hash(contractOf(1).Account.Code), account.CodeHash)
	value, _, err := r.StorageAt(t.Context(), change.Address, change.Key, number-1)
	require.NoError(t, err)
	require.Equal(t, change.Value, value)
}

func TestBlockStartBatchesOlderAccountsAndSlots(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	const number = batchMisses + preloadBlocks + 1
	b := testBatch(t, 1, number-1)
	block := testBlock(number)
	for n := uint64(1); n <= batchMisses; n++ {
		block.Changes.Storage = append(block.Changes.Storage, testBlock(n).Changes.Storage...)
	}
	require.NoError(t, b.add(&block))
	require.NoError(t, testWriter(t, cfg).write(t.Context(), b, time.Now()))
	r := testReader(t, cfg, number)
	state, err := r.BlockStart(t.Context(), number)
	require.NoError(t, err)
	require.Equal(t, gigatypes.Account{CodeHash: ethtypes.EmptyCodeHash}, state.Accounts[contractOf(number).Address])
	require.Len(t, state.Slots, 2*(batchMisses+1))
	for n := uint64(1); n <= batchMisses; n++ {
		contract := contractOf(n)
		hash := crypto.Keccak256Hash(contract.Account.Code)
		require.Equal(t, hash, state.Accounts[contract.Address].CodeHash)
		require.Equal(t, contract.Account.Code, state.Code[hash])
		written := testBlock(n).Changes.Storage[0]
		require.Equal(t, written.Value, state.Slots[archive.Slot{Address: written.Address, Key: written.Key}])
	}
}
