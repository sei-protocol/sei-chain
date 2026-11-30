package chstore

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/proto"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/clickhouse"
)

// testChain is the EVM chain the tests' archives hold.
const testChain = 713715

// testConfig returns a config for a throwaway database on the ClickHouse server named by
// SEI_ARCHIVE_TEST_CLICKHOUSE, skipping the test when it is unset.
func testConfig(t *testing.T) clickhouse.Config {
	addr := os.Getenv("SEI_ARCHIVE_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("SEI_ARCHIVE_TEST_CLICKHOUSE is not set")
	}
	cfg := clickhouse.Config{
		Addr:     addr,
		Database: "sei_archive_test",
		User:     "default",
		Password: os.Getenv("SEI_ARCHIVE_TEST_PASSWORD"),
	}
	exec(t, cfg, "default", "DROP DATABASE IF EXISTS "+cfg.Database+" SYNC")
	t.Cleanup(func() { exec(t, cfg, "default", "DROP DATABASE IF EXISTS "+cfg.Database+" SYNC") })
	return cfg
}

// exec runs stmt against database on cfg's server.
func exec(t *testing.T, cfg clickhouse.Config, database, stmt string) {
	cfg.Database = database
	client, err := clickhouse.Open(cfg, clickhouse.Options{})
	require.NoError(t, err)
	defer client.Close()
	require.NoError(t, client.Do(context.Background(), ch.Query{Body: stmt}))
}

// query returns the single UInt64 column a of the rows that body selects.
func query(t *testing.T, cfg clickhouse.Config, body string) []uint64 {
	client, err := clickhouse.Open(cfg, clickhouse.Options{})
	require.NoError(t, err)
	defer client.Close()
	var (
		a   proto.ColUInt64
		out []uint64
	)
	require.NoError(t, client.Do(t.Context(), ch.Query{
		Body:   body,
		Result: proto.Results{{Name: "a", Data: &a}},
		OnResult: func(context.Context, proto.Block) error {
			out = append(out, a...)
			return nil
		},
	}))
	return out
}

// testWriter returns a writer of the archive in cfg, closed when the test ends.
func testWriter(t *testing.T, cfg clickhouse.Config) *writer {
	w, err := newWriter(cfg)
	require.NoError(t, err)
	t.Cleanup(w.close)
	return w
}

// rowCounts returns the row count of every archive table.
func rowCounts(t *testing.T, cfg clickhouse.Config) map[string]uint64 {
	out := map[string]uint64{}
	for _, table := range []string{tableBlocks, tableTxs, tableBlockLocator, tableTxLocator, tableLogs, tableAccountChanges,
		tableAccountHistory, tableStorageChanges, tableStorageHistory, tableCode, tableCommits} {
		out[table] = query(t, cfg, "SELECT count() AS a FROM "+table)[0]
	}
	return out
}

func testBatch(t *testing.T, from, to uint64) *batch {
	b := newBatch()
	for n := from; n <= to; n++ {
		block := testBlock(n)
		require.NoError(t, b.add(&block))
	}
	return b
}

func TestWrite(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)

	next, _, err := w.nextBlock(t.Context())
	require.NoError(t, err)
	require.Zero(t, next)

	first := testBatch(t, 1, 3)
	require.NoError(t, w.write(t.Context(), first, time.Now()))
	require.NoError(t, w.write(t.Context(), testBatch(t, 4, 5), time.Now()))

	next, interrupted, err := w.nextBlock(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(6), next)
	require.Nil(t, interrupted)
	require.Equal(t, map[string]uint64{
		tableBlocks:         5,
		tableTxs:            10,
		tableBlockLocator:   5,
		tableTxLocator:      5, // each block's executed transaction
		tableLogs:           5,
		tableAccountChanges: 10,
		tableAccountHistory: 10,
		tableStorageChanges: 10,
		tableStorageHistory: 10,
		tableCode:           5,
		tableCommits:        4, // a pending and a committed row per batch
	}, rowCounts(t, cfg))

	require.Equal(t, []uint64{1, 0}, query(t, cfg,
		"SELECT toUInt64(executed) AS a FROM transactions_receipts WHERE block_number = 2 ORDER BY transaction_index"))
	// A transaction is found by its hash prefix.
	executed := testBlock(2).Txs[0].Receipt.TxHash
	require.Equal(t, []uint64{2 << txIndexBits}, query(t, cfg, fmt.Sprintf(
		"SELECT location AS a FROM transaction_hash_locator WHERE hash_prefix = %d",
		binary.BigEndian.Uint64(executed[:8]))))
	require.Equal(t, []uint64{900}, query(t, cfg,
		"SELECT toUInt64(balance) AS a FROM account_changes WHERE block_number = 2 AND nonce = 5"))
	require.Equal(t, []uint64{0}, query(t, cfg,
		"SELECT toUInt64(count()) AS a FROM storage_changes WHERE block_number = 2 AND value != repeat('\\0', 32)"+
			" AND slot = unhex('52'||repeat('00', 31))"))
}

// TestTransactionLocatorAliases reads each transaction's block and index back through the
// transaction locator's alias columns, which decode the location the writer packs.
func TestTransactionLocatorAliases(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)

	// A block number above 2^32, so a decoding that keeps only 32 bits fails.
	number := uint64(1)<<39 | 300
	block := testBlock(number)
	block.Time = 1_700_000_000
	block.Txs[1].Locatable = true
	b := newBatch()
	require.NoError(t, b.add(&block))
	require.NoError(t, w.write(t.Context(), b, time.Now()))

	for i, tx := range block.Txs {
		prefix := binary.BigEndian.Uint64(tx.Receipt.TxHash[:8])
		require.Equal(t, []uint64{number}, query(t, cfg, fmt.Sprintf(
			"SELECT block_number AS a FROM transaction_hash_locator WHERE hash_prefix = %d", prefix)), "transaction %d", i)
		require.Equal(t, []uint64{uint64(i)}, query(t, cfg, fmt.Sprintf(
			"SELECT toUInt64(transaction_index) AS a FROM transaction_hash_locator WHERE hash_prefix = %d", prefix)), "transaction %d", i)
	}
}

// TestStateReads runs the two reads the account and storage tables are laid out for: a slot or an
// account at a past height, and everything one block changed.
func TestStateReads(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)
	require.NoError(t, w.write(t.Context(), testBatch(t, 1, 5), time.Now()))

	// Block 1's contract wrote slot 0x51 in block 1 only, so at height 4 it still holds that value.
	const (
		contract = "toFixedString(unhex('000000000000000000000000000000000000c001'), 20)"
		slot     = "toFixedString(unhex('51' || repeat('00', 31)), 32)"
		sender   = "toFixedString(unhex('000000000000000000000000000000000000005e'), 20)"
	)
	require.Equal(t, []uint64{1}, query(t, cfg, "SELECT block_number AS a FROM storage_history"+
		" WHERE "+historyKeySQL("concat("+contract+", "+slot+")")+
		" AND block_number <= 4 ORDER BY block_number DESC LIMIT 1"))
	require.Equal(t, []uint64{1}, query(t, cfg, "SELECT toUInt64(count()) AS a FROM storage_changes"+
		" WHERE block_number = 1 AND address = "+contract+" AND slot = "+slot+
		" AND value = toFixedString(unhex('7a01' || repeat('00', 30)), 32)"))

	// The sender changes in every block, so its newest change at height 3 is block 3's.
	require.Equal(t, []uint64{3}, query(t, cfg, "SELECT block_number AS a FROM account_history"+
		" WHERE "+historyKeySQL(sender)+" AND block_number <= 3 ORDER BY block_number DESC LIMIT 1"))
	require.Equal(t, []uint64{7}, query(t, cfg,
		"SELECT nonce AS a FROM account_changes WHERE block_number = 3 AND address = "+sender))

	// Everything block 2 changed.
	require.Equal(t, []uint64{2}, query(t, cfg, "SELECT toUInt64(count()) AS a FROM account_changes WHERE block_number = 2"))
	require.Equal(t, []uint64{2}, query(t, cfg, "SELECT toUInt64(count()) AS a FROM storage_changes WHERE block_number = 2"))
}

// historyKeySQL returns the condition that selects the history rows of the account or slot whose
// identity, address or address || slot, the SQL expression identity computes.
func historyKeySQL(identity string) string {
	return "k_hi = reinterpretAsUInt64(reverse(substring(BLAKE3(" + identity + "), 1, 8)))" +
		" AND k_lo = reinterpretAsUInt64(reverse(substring(BLAKE3(" + identity + "), 9, 8)))"
}

// TestHistoryKeys checks that the history tables key an account by the first 16 bytes of
// BLAKE3(address) and a slot by those of BLAKE3(address || slot), as two big-endian halves, so a
// reader outside ClickHouse can compute the key.
func TestHistoryKeys(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)
	require.NoError(t, w.write(t.Context(), testBatch(t, 1, 3), time.Now()))

	key := func(identity ...[]byte) (hi, lo uint64) {
		h := blake3.New()
		for _, part := range identity {
			_, _ = h.Write(part)
		}
		sum := h.Sum(nil)
		return binary.BigEndian.Uint64(sum[:8]), binary.BigEndian.Uint64(sum[8:16])
	}

	// The sender changes in every block.
	block := testBlock(1)
	sender := block.Changes.Accounts[0].Address
	hi, lo := key(sender[:])
	require.Equal(t, []uint64{1, 2, 3}, query(t, cfg, fmt.Sprintf(
		"SELECT block_number AS a FROM account_history WHERE k_hi = %d AND k_lo = %d ORDER BY block_number", hi, lo)))

	// Block 1's contract writes slot 0x51 in block 1 only.
	written := block.Changes.Storage[0]
	hi, lo = key(written.Address[:], written.Key[:])
	require.Equal(t, []uint64{1}, query(t, cfg, fmt.Sprintf(
		"SELECT block_number AS a FROM storage_history WHERE k_hi = %d AND k_lo = %d ORDER BY block_number", hi, lo)))
}

func TestFailedWriteLeavesItsBatchPending(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)

	exec(t, cfg, cfg.Database, "DETACH TABLE blocks")
	defer exec(t, cfg, cfg.Database, "ATTACH TABLE blocks")
	start := time.Now()
	require.Error(t, w.write(t.Context(), testBatch(t, 1, 3), time.Now()))
	require.Less(t, time.Since(start), 10*time.Second, "a failed table does not stall the others")
	next, interrupted, err := w.nextBlock(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(1), next)
	require.NotNil(t, interrupted, "a partly written batch is not committed")
	require.Equal(t, []uint64{1, 3}, []uint64{interrupted.first, interrupted.last})
}

// writePart stores what a write of b interrupted after its pending row and the tables in only stores.
func writePart(t *testing.T, w *writer, b *batch, at time.Time, only ...string) {
	require.NoError(t, w.insertCommit(t.Context(), b.first, b.last, false, at))
	for _, table := range b.tables() {
		if slices.Contains(only, table.name) {
			require.NoError(t, w.client.Insert(t.Context(), table.name, table.input))
		}
	}
}

func TestWritingABatchAgainStoresOnlyWhatIsMissing(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)
	// The row counts of blocks 1-4 written without a failure.
	require.NoError(t, w.write(t.Context(), testBatch(t, 1, 2), time.Now()))
	require.NoError(t, w.write(t.Context(), testBatch(t, 3, 4), time.Now()))
	want := rowCounts(t, cfg)
	exec(t, cfg, "default", "DROP DATABASE "+cfg.Database+" SYNC")
	require.NoError(t, migrate(t.Context(), cfg))
	require.NoError(t, w.write(t.Context(), testBatch(t, 1, 2), time.Now()))

	// An attempt that stopped after some tables, then a retry with the same rows and time.
	b, at := testBatch(t, 3, 4), time.Now()
	writePart(t, w, b, at, tableBlocks, tableLogs, tableStorageHistory, tableTxLocator)
	require.NoError(t, w.write(t.Context(), b, at))
	require.Equal(t, want, rowCounts(t, cfg), "every row is stored once")

	// A retry of a batch whose commit was stored, but not acknowledged, changes nothing.
	require.NoError(t, w.write(t.Context(), b, at))
	require.Equal(t, want, rowCounts(t, cfg))
}

func TestStartExporterWritesAnInterruptedBatchAgain(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)
	require.NoError(t, w.insertMeta(t.Context(), testChain))
	require.NoError(t, w.write(t.Context(), testBatch(t, 1, 2), time.Now()))
	// Blocks 3-5 stop after their pending row and two tables, as a crash part way leaves them.
	writePart(t, w, testBatch(t, 3, 5), time.Now(), tableBlocks, tableStorageHistory)

	exporter, err := StartExporter(t.Context(), cfg, testChain, 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = exporter.Close() })
	require.Equal(t, uint64(2), exporter.LatestBlock())
	block := testBlock(4)
	require.ErrorContains(t, exporter.ArchiveBlock(t.Context(), &block), "expects block 3")
	for n := uint64(3); n <= 4; n++ {
		block := testBlock(n)
		require.NoError(t, exporter.ArchiveBlock(t.Context(), &block))
	}
	// The batch is written only once it holds every block it held before, whatever the time.
	time.Sleep(3 * flushInterval)
	require.Equal(t, uint64(2), exporter.LatestBlock())
	block = testBlock(5)
	require.NoError(t, exporter.ArchiveBlock(t.Context(), &block))
	require.Eventually(t, func() bool { return exporter.LatestBlock() == 5 }, 30*time.Second, 50*time.Millisecond)
	requireEachBlockOnce(t, cfg, 5)
	require.Equal(t, []uint64{2}, query(t, cfg, "SELECT count() AS a FROM "+tableCommits+" WHERE end_block = 5"),
		"the batch's pending row, written again, is dropped")

	// Blocks after it are batched as usual.
	block = testBlock(6)
	require.NoError(t, exporter.ArchiveBlock(t.Context(), &block))
	require.NoError(t, exporter.Close())
	requireEachBlockOnce(t, cfg, 6)
}

func TestCloseKeepsAPartlyResentBatchForTheNextStart(t *testing.T) {
	cfg := testConfig(t)
	require.NoError(t, migrate(t.Context(), cfg))
	w := testWriter(t, cfg)
	require.NoError(t, w.insertMeta(t.Context(), testChain))
	require.NoError(t, w.write(t.Context(), testBatch(t, 1, 2), time.Now()))
	writePart(t, w, testBatch(t, 3, 5), time.Now(), tableLogs)

	exporter, err := StartExporter(t.Context(), cfg, testChain, 1)
	require.NoError(t, err)
	block := testBlock(3)
	require.NoError(t, exporter.ArchiveBlock(t.Context(), &block))
	require.NoError(t, exporter.Close())

	exporter, err = StartExporter(t.Context(), cfg, testChain, 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = exporter.Close() })
	for n := uint64(3); n <= 5; n++ {
		block := testBlock(n)
		require.NoError(t, exporter.ArchiveBlock(t.Context(), &block))
	}
	require.Eventually(t, func() bool { return exporter.LatestBlock() == 5 }, 30*time.Second, 50*time.Millisecond)
	requireEachBlockOnce(t, cfg, 5)
}

func TestExporterWritesExecutedBlocks(t *testing.T) {
	cfg := testConfig(t)
	exporter, err := StartExporter(t.Context(), cfg, testChain, 1)
	require.NoError(t, err)
	store := func(n uint64) {
		block := testBlock(n)
		require.NoError(t, exporter.ArchiveBlock(t.Context(), &block))
	}
	for n := uint64(1); n <= 3; n++ {
		store(n)
	}
	require.NoError(t, exporter.Close())
	require.Equal(t, uint64(3), rowCounts(t, cfg)[tableBlocks])

	// A restarted exporter expects the block after the archived ones and refuses one it holds.
	exporter, err = StartExporter(t.Context(), cfg, testChain, 1)
	require.NoError(t, err)
	require.Equal(t, uint64(3), exporter.LatestBlock())
	block := testBlock(3)
	require.ErrorContains(t, exporter.ArchiveBlock(t.Context(), &block), "expects block 4")
	store(4)
	// A block that skips one is refused rather than archived.
	block = testBlock(6)
	require.ErrorContains(t, exporter.ArchiveBlock(t.Context(), &block), "expects block 5")
	require.NoError(t, exporter.Close())
	require.Equal(t, uint64(4), exporter.LatestBlock())
	counts := rowCounts(t, cfg)
	require.Equal(t, uint64(4), counts[tableBlocks])
	require.Equal(t, uint64(8), counts[tableTxs])
	// The archive's start at block 1, then the batches 1-3 and 4.
	require.Equal(t, []uint64{1, 1, 4}, query(t, cfg, "SELECT start_block AS a FROM archive_commits WHERE committed ORDER BY end_block"))
	require.Equal(t, []uint64{0, 3, 4}, query(t, cfg, "SELECT end_block AS a FROM archive_commits WHERE committed ORDER BY end_block"))

	// A closed exporter refuses blocks rather than dropping them.
	block = testBlock(5)
	require.ErrorContains(t, exporter.ArchiveBlock(t.Context(), &block), "closed")
}

func TestStartExporterRefusesATableWithoutADeduplicationWindow(t *testing.T) {
	cfg := testConfig(t)
	exporter, err := StartExporter(t.Context(), cfg, testChain, 1)
	require.NoError(t, err)
	require.NoError(t, exporter.Close())
	require.Len(t, retriedTables(), 11, "every table but archive_meta")

	for _, window := range []int{0, deduplicationWindow - 1} {
		exec(t, cfg, cfg.Database, fmt.Sprintf(
			"ALTER TABLE %s MODIFY SETTING non_replicated_deduplication_window = %d", tableStorageHistory, window))
		_, err = StartExporter(t.Context(), cfg, testChain, 1)
		require.ErrorContains(t, err, fmt.Sprintf("table %s keeps a deduplication window of %d parts", tableStorageHistory, window))
	}
	exec(t, cfg, cfg.Database, fmt.Sprintf(
		"ALTER TABLE %s MODIFY SETTING non_replicated_deduplication_window = %d", tableStorageHistory, 10*deduplicationWindow))
	exporter, err = StartExporter(t.Context(), cfg, testChain, 1)
	require.NoError(t, err, "a larger window is enough")
	require.NoError(t, exporter.Close())
}

func TestExporterRetriesAFailedWriteUntilItSucceeds(t *testing.T) {
	cfg := testConfig(t)
	proxy := newFaultProxy(t, cfg.Addr)
	via := cfg
	via.Addr = proxy.addr()
	exporter, err := StartExporter(t.Context(), via, testChain, 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = exporter.Close() })
	proxy.setMode(proxyDown)
	for n := uint64(1); n <= 3; n++ {
		block := testBlock(n)
		require.NoError(t, exporter.ArchiveBlock(t.Context(), &block))
	}
	// Long enough for the periodic flush and a few failed attempts.
	time.Sleep(3 * flushInterval)
	require.Zero(t, exporter.LatestBlock())
	proxy.setMode(proxyPass)

	require.Eventually(t, func() bool { return exporter.LatestBlock() == 3 }, 30*time.Second, 50*time.Millisecond)
	require.NoError(t, exporter.Close())
	requireEachBlockOnce(t, cfg, 3)
}

func TestExporterGivesUpOnAFailedWriteWhenItCloses(t *testing.T) {
	cfg := testConfig(t)
	proxy := newFaultProxy(t, cfg.Addr)
	via := cfg
	via.Addr = proxy.addr()
	exporter, err := StartExporter(t.Context(), via, testChain, 1)
	require.NoError(t, err)
	proxy.setMode(proxyDown)
	block := testBlock(1)
	require.NoError(t, exporter.ArchiveBlock(t.Context(), &block))
	require.ErrorContains(t, exporter.Close(), fmt.Sprintf("blocks 1-1 not archived after %d attempts", closingAttempts))
	proxy.setMode(proxyPass)

	// The next exporter expects the batch again and writes it once.
	exporter, err = StartExporter(t.Context(), cfg, testChain, 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = exporter.Close() })
	require.Zero(t, exporter.LatestBlock())
	require.NoError(t, exporter.ArchiveBlock(t.Context(), &block))
	require.Eventually(t, func() bool { return exporter.LatestBlock() == 1 }, 30*time.Second, 50*time.Millisecond)
	requireEachBlockOnce(t, cfg, 1)
}

func TestExporterStopsAtAnUnrecoverableError(t *testing.T) {
	cfg := testConfig(t)
	exporter, err := StartExporter(t.Context(), cfg, testChain, 1)
	require.NoError(t, err)
	exec(t, cfg, cfg.Database, "DETACH TABLE "+tableTxLocator)
	block := testBlock(1)
	require.NoError(t, exporter.ArchiveBlock(t.Context(), &block))

	// The periodic flush hands the batch over, and its first attempt fails for good.
	require.Eventually(t, func() bool { return exporter.writeFailure() != nil }, 10*time.Second, 50*time.Millisecond)
	next := testBlock(2)
	err = exporter.ArchiveBlock(t.Context(), &next)
	require.True(t, ch.IsErr(err, proto.ErrUnknownTable), "ArchiveBlock refuses blocks once the batch is given up on: %v", err)
	require.True(t, ch.IsErr(exporter.Close(), proto.ErrUnknownTable))
	exec(t, cfg, cfg.Database, "ATTACH TABLE "+tableTxLocator)

	// Once the table is back, the next exporter writes the batch again, once.
	exporter, err = StartExporter(t.Context(), cfg, testChain, 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = exporter.Close() })
	require.Zero(t, exporter.LatestBlock())
	require.NoError(t, exporter.ArchiveBlock(t.Context(), &block))
	require.Eventually(t, func() bool { return exporter.LatestBlock() == 1 }, 30*time.Second, 50*time.Millisecond)
	requireEachBlockOnce(t, cfg, 1)
}

func TestEmptyArchiveRecordsItsStartWhenOpened(t *testing.T) {
	cfg := testConfig(t)
	_, err := StartExporter(t.Context(), cfg, testChain, 0)
	require.ErrorContains(t, err, "block 0")

	exporter, err := StartExporter(t.Context(), cfg, testChain, 1)
	require.NoError(t, err)
	// Recorded before any block, as a committed row that ends at the block before the start.
	require.Equal(t, []uint64{0}, query(t, cfg, "SELECT end_block AS a FROM archive_commits WHERE committed"))
	require.Zero(t, exporter.LatestBlock())
	require.NoError(t, exporter.Close())

	// A restart that lost the first batch keeps the start, however far the node has moved on.
	exporter, err = StartExporter(t.Context(), cfg, testChain, 50)
	require.NoError(t, err)
	t.Cleanup(func() { _ = exporter.Close() })
	require.Zero(t, exporter.LatestBlock())
	for _, n := range []uint64{0, 50} {
		block := testBlock(n)
		require.ErrorContains(t, exporter.ArchiveBlock(t.Context(), &block), "expects block 1")
	}
	block := testBlock(1)
	require.NoError(t, exporter.ArchiveBlock(t.Context(), &block))
}

func TestEmptyArchiveStartsMidChain(t *testing.T) {
	cfg := testConfig(t)
	exporter, err := StartExporter(t.Context(), cfg, testChain, 234234)
	require.NoError(t, err)
	t.Cleanup(func() { _ = exporter.Close() })
	require.Equal(t, uint64(234233), exporter.LatestBlock())
	block := testBlock(234234)
	require.NoError(t, exporter.ArchiveBlock(t.Context(), &block))
}

func TestArchiveRefusesAnotherChain(t *testing.T) {
	cfg := testConfig(t)
	exporter, err := StartExporter(t.Context(), cfg, 1329, 1)
	require.NoError(t, err)
	require.NoError(t, exporter.Close())
	require.Equal(t, []uint64{1329}, query(t, cfg, "SELECT chain_id AS a FROM "+tableMeta))

	_, err = StartExporter(t.Context(), cfg, 1328, 1)
	require.ErrorContains(t, err, "the archive holds EVM chain 1329, not 1328")
	exporter, err = StartExporter(t.Context(), cfg, 1329, 1)
	require.NoError(t, err, "the chain the archive records reopens it")
	require.NoError(t, exporter.Close())

	// A lost or removed metadata row leaves an archive no chain can claim, until the row is restored.
	exec(t, cfg, cfg.Database, "TRUNCATE TABLE "+tableMeta)
	for _, chain := range []uint64{1328, 1329} {
		_, err = StartExporter(t.Context(), cfg, chain, 1)
		require.ErrorContains(t, err, "the archive is not empty but records no chain")
	}
	exec(t, cfg, cfg.Database, "INSERT INTO "+tableMeta+" VALUES (1329)")
	exporter, err = StartExporter(t.Context(), cfg, 1329, 1)
	require.NoError(t, err, "the restored row reopens the archive")
	require.NoError(t, exporter.Close())
}

// TestExporterSurvivesClickHouseOutages archives blocks while ClickHouse repeatedly becomes unreachable
// and while its answers are lost after it ran the statements, then checks the archive holds every block
// once.
func TestExporterSurvivesClickHouseOutages(t *testing.T) {
	cfg := testConfig(t)
	proxy := newFaultProxy(t, cfg.Addr)
	via := cfg
	via.Addr = proxy.addr()
	exporter, err := StartExporter(t.Context(), via, testChain, 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = exporter.Close() })

	const last = 20 * maxBatchBlocks
	archived := make(chan error, 1)
	go func() {
		for n := uint64(1); n <= last; n++ {
			block := testBlock(n)
			if err := exporter.ArchiveBlock(context.Background(), &block); err != nil {
				archived <- err
				return
			}
		}
		archived <- nil
	}()

	faults := []proxyMode{proxyDown, proxyMute}
	for i := range 10 {
		// Each fault comes once the archive has committed a batch since the one before, at a different
		// point of a write.
		from := exporter.LatestBlock()
		if from == last {
			break
		}
		require.Eventually(t, func() bool { return exporter.LatestBlock() > from }, 15*time.Second, 5*time.Millisecond,
			"the archive commits again after fault %d", i)
		time.Sleep(time.Duration(i*37%200) * time.Millisecond)
		proxy.setMode(faults[i%len(faults)])
		time.Sleep(time.Duration(300+i*53%700) * time.Millisecond)
		proxy.setMode(proxyPass)
	}
	require.NoError(t, <-archived)
	require.Eventually(t, func() bool { return exporter.LatestBlock() == last }, time.Minute, 50*time.Millisecond)
	require.NoError(t, exporter.Close())
	requireEachBlockOnce(t, cfg, last)
}

// requireEachBlockOnce fails unless the archive commits blocks 1 through last, one batch after another,
// and every data table holds the rows of each of them once.
func requireEachBlockOnce(t *testing.T, cfg clickhouse.Config, last uint64) {
	starts := query(t, cfg, "SELECT start_block AS a FROM "+tableCommits+" WHERE committed ORDER BY end_block")
	ends := query(t, cfg, "SELECT end_block AS a FROM "+tableCommits+" WHERE committed ORDER BY end_block")
	require.Equal(t, uint64(1), starts[0], "the archive's first block")
	for i := 1; i < len(ends); i++ {
		require.Equal(t, ends[i-1]+1, starts[i], "batch %d follows the one before it", i)
		require.LessOrEqual(t, starts[i], ends[i])
	}
	require.Equal(t, last, ends[len(ends)-1])

	// The rows each block of testBlock writes to each table.
	for _, c := range []struct {
		table string
		key   string
		rows  uint64
	}{
		{tableBlocks, "block_number", last},
		{tableTxs, "block_number, transaction_index", 2 * last},
		{tableBlockLocator, "hash_prefix, block_number", last},
		{tableTxLocator, "hash_prefix, location", last},
		{tableLogs, "block_number, transaction_index, log_index", last},
		{tableAccountChanges, "block_number, address", 2 * last},
		{tableAccountHistory, "k_hi, k_lo, block_number", 2 * last},
		{tableStorageChanges, "block_number, address, slot", 2 * last},
		{tableStorageHistory, "k_hi, k_lo, block_number", 2 * last},
	} {
		require.Equal(t, []uint64{c.rows, c.rows}, query(t, cfg, fmt.Sprintf(
			"SELECT arrayJoin([count(), uniqExact(%s)]) AS a FROM %s", c.key, c.table)), "%s holds each row once", c.table)
	}
	// testBlock deploys one of 256 bytecodes.
	require.Equal(t, []uint64{min(last, 256)}, query(t, cfg, "SELECT uniqExact(code_hash) AS a FROM "+tableCode))
}

// proxyMode is what a faultProxy does with the connections through it.
type proxyMode int

const (
	// proxyPass forwards both ways.
	proxyPass proxyMode = iota
	// proxyDown cuts every connection and refuses new ones, as an unreachable server does.
	proxyDown
	// proxyMute forwards the client's bytes but drops the server's, and cuts the client off after
	// muteFor: the server runs what it was sent while its answers are lost.
	proxyMute
)

// muteFor is how long a muted connection lasts before the proxy cuts the client off.
const muteFor = 300 * time.Millisecond

// faultProxy forwards TCP connections to a ClickHouse server and fails them on demand.
type faultProxy struct {
	ln     net.Listener
	target string

	mu    sync.Mutex
	mode  proxyMode
	conns map[net.Conn]struct{}
}

// newFaultProxy returns a proxy to target, closed when the test ends.
func newFaultProxy(t *testing.T, target string) *faultProxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &faultProxy{ln: ln, target: target, conns: map[net.Conn]struct{}{}}
	go p.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		p.setMode(proxyDown)
	})
	return p
}

// addr returns the address clients connect to.
func (p *faultProxy) addr() string { return p.ln.Addr().String() }

// setMode makes the proxy do mode from now on, cutting every open connection unless mode is proxyPass.
func (p *faultProxy) setMode(mode proxyMode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = mode
	if mode == proxyPass {
		return
	}
	for c := range p.conns {
		p.cut(c, mode)
	}
}

// cut fails c, a client connection, as mode does. The caller holds mu.
func (p *faultProxy) cut(c net.Conn, mode proxyMode) {
	if mode == proxyMute {
		time.AfterFunc(muteFor, func() { _ = c.Close() })
		return
	}
	_ = c.Close()
}

func (p *faultProxy) serve() {
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		go p.forward(client)
	}
}

// forward relays client to the target until either side closes or the proxy cuts it.
func (p *faultProxy) forward(client net.Conn) {
	p.mu.Lock()
	mode := p.mode
	if mode == proxyDown {
		p.mu.Unlock()
		_ = client.Close()
		return
	}
	p.conns[client] = struct{}{}
	if mode == proxyMute {
		p.cut(client, mode)
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.conns, client)
		p.mu.Unlock()
		_ = client.Close()
	}()

	server, err := net.Dial("tcp", p.target)
	if err != nil {
		return
	}
	defer func() { _ = server.Close() }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The server gets everything the client sent, then the end of its stream.
		_, _ = io.Copy(server, client)
		_ = server.(*net.TCPConn).CloseWrite()
	}()
	buf := make([]byte, 64<<10)
	for {
		n, err := server.Read(buf)
		if n > 0 && p.currentMode() == proxyPass {
			if _, werr := client.Write(buf[:n]); werr != nil {
				break
			}
		}
		if err != nil {
			break
		}
	}
	// The server is done with the connection, so the client is too.
	_ = client.Close()
	<-done
}

func (p *faultProxy) currentMode() proxyMode {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mode
}
