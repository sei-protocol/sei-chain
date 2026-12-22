package chstore

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/proto"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/clickhouse"
	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
)

const (
	// readerConns is how many lookups a reader runs at once. Further lookups wait for one to end.
	readerConns = 8
	// lookupTimeout bounds one lookup, its wait for a connection included.
	lookupTimeout = 2 * time.Second
	// Bound the first pass by the leading sort key of both changes tables.
	preloadBlocks = 32
	// A handful of misses can use indexed point reads without scanning a long
	// history. Batch larger sets to avoid a round trip for every key.
	batchMisses = 16
)

// txByHashFilter selects the earliest transaction with hash {hash} that transaction_hash_locator places at or below
// block {head}, the archive's newest committed block. The rows above that block belong to a batch not yet committed.
const txByHashFilter = `
FROM ` + tableTxs + `
WHERE (block_number, transaction_index) IN (
        SELECT block_number, transaction_index FROM ` + tableTxLocator + ` WHERE hash_prefix = {prefix:UInt64})
  AND transaction_hash = unhex({hash:String})
  AND block_number <= {head:UInt64}
ORDER BY block_number, transaction_index
LIMIT 1`

// transactionByHashQuery returns the transaction txByHashFilter selects.
const transactionByHashQuery = `SELECT block_number, transaction_index, sender, transaction_payload` + txByHashFilter

// receiptSelect selects the columns receiptColumns decodes: a transaction with its receipt.
const receiptSelect = `SELECT block_number, transaction_index, transaction_hash, sender, transaction_type,
    transaction_payload, receipt_status, cumulative_gas_used, gas_used, effective_gas_price, has_contract_address,
    contract_address`

// receiptByHashQuery returns the transaction txByHashFilter selects with its receipt.
const receiptByHashQuery = receiptSelect + txByHashFilter

// blockReceiptsQuery returns the transactions of block {number} with their receipts, in the block's order.
const blockReceiptsQuery = receiptSelect + `
FROM ` + tableTxs + `
WHERE block_number = {number:UInt64}
ORDER BY transaction_index`

// blockLogsQuery returns the logs of block {number} in the block's order.
const blockLogsQuery = `SELECT transaction_index, log_index, address, topics, data
FROM ` + tableLogs + `
WHERE block_number = {number:UInt64}
ORDER BY transaction_index, log_index`

// transactionLogsQuery returns the logs of transaction {index} of block {number} in the block's order.
const transactionLogsQuery = `SELECT log_index, address, topics, data
FROM ` + tableLogs + `
WHERE block_number = {number:UInt64} AND transaction_index = {index:UInt32}
ORDER BY log_index`

// blockHeaderQuery returns the hash, unix time in nanoseconds and base fee of block {number}.
const blockHeaderQuery = `SELECT block_hash, toUInt64(toUnixTimestamp64Nano(block_time)) AS time, base_fee_per_gas
FROM ` + tableBlocks + `
WHERE block_number = {number:UInt64}
LIMIT 1`

// blockHeaderSelect selects the header columns of a block.
const blockHeaderSelect = `SELECT block_number, block_hash, parent_hash, toUInt64(toUnixTimestamp64Nano(block_time)) AS time, transaction_count,
    gas_used, base_fee_per_gas
FROM ` + tableBlocks

// blockByNumberQuery returns the header of block {number}.
const blockByNumberQuery = blockHeaderSelect + `
WHERE block_number = {number:UInt64}
LIMIT 1`

// blockByHashQuery returns the header of the block with hash {hash}, which block_hash_locator lists under {prefix}.
const blockByHashQuery = blockHeaderSelect + `
WHERE block_number IN (SELECT block_number FROM ` + tableBlockLocator + ` WHERE hash_prefix = {prefix:UInt64})
  AND block_hash = unhex({hash:String})
LIMIT 1`

// blockTransactionsQuery returns the transactions of block {number} in the block's order.
const blockTransactionsQuery = `SELECT transaction_payload
FROM ` + tableTxs + `
WHERE block_number = {number:UInt64}
ORDER BY transaction_index`

const feeHeadersQuery = `SELECT block_number, gas_used, transaction_count
FROM ` + tableBlocks + `
WHERE block_number BETWEEN {from:UInt64} AND {to:UInt64}`

// baseFeesQuery returns the base fee of each block in [{from}, {to}].
const baseFeesQuery = `SELECT block_number, base_fee_per_gas
FROM ` + tableBlocks + `
WHERE block_number BETWEEN {from:UInt64} AND {to:UInt64}`

const feeRewardsQuery = `SELECT block_number, gas_used, effective_gas_price
FROM ` + tableTxs + `
WHERE block_number BETWEEN {from:UInt64} AND {to:UInt64}
ORDER BY block_number, transaction_index`

// firstBlockQuery returns the archive's first block, or 0 when it has recorded no start.
const firstBlockQuery = `SELECT
    toUInt64(ifNull((SELECT start_block FROM ` + tableCommits + ` WHERE committed ORDER BY end_block LIMIT 1), 0)) AS first`

// accountChangeQuery returns the newest block at or below {block} that changed account {address}, or 0 when
// there is none.
const accountChangeQuery = `WITH
    BLAKE3(unhex({address:String})) AS key,
    reinterpretAsUInt64(reverse(substring(key, 1, 8))) AS key_hi,
    reinterpretAsUInt64(reverse(substring(key, 9, 8))) AS key_lo
SELECT toUInt64(ifNull((SELECT block_number FROM ` + tableAccountHistory + `
    WHERE k_hi = key_hi AND k_lo = key_lo AND block_number <= {block:UInt64}
    ORDER BY block_number DESC LIMIT 1), 0)) AS changed`

// storageChangeQuery returns the newest block at or below {block} that changed slot {slot} of account
// {address}, or 0 when there is none.
const storageChangeQuery = `WITH
    BLAKE3(concat(unhex({address:String}), unhex({slot:String}))) AS key,
    reinterpretAsUInt64(reverse(substring(key, 1, 8))) AS key_hi,
    reinterpretAsUInt64(reverse(substring(key, 9, 8))) AS key_lo
SELECT toUInt64(ifNull((SELECT block_number FROM ` + tableStorageHistory + `
    WHERE k_hi = key_hi AND k_lo = key_lo AND block_number <= {block:UInt64}
    ORDER BY block_number DESC LIMIT 1), 0)) AS changed`

// accountQuery returns the state of account {address} that block {block} left.
const accountQuery = `SELECT nonce, balance, code_hash
FROM ` + tableAccountChanges + `
WHERE block_number = {block:UInt64} AND address = unhex({address:String})
LIMIT 1`

// storageQuery returns the value of slot {slot} of account {address} that block {block} left.
const storageQuery = `SELECT value
FROM ` + tableStorageChanges + `
WHERE block_number = {block:UInt64} AND address = unhex({address:String}) AND slot = unhex({slot:String})
LIMIT 1`

// codeQuery returns the bytecode whose hash is {hash}.
const codeQuery = `SELECT code FROM ` + tableCode + ` WHERE code_hash = unhex({hash:String}) LIMIT 1`

// blockStartAccountsQuery returns the recent prior state of accounts touched by block {number}.
const blockStartAccountsQuery = `WITH keys AS (
    SELECT address FROM ` + tableAccountChanges + ` WHERE block_number = {number:UInt64}
    UNION DISTINCT
    SELECT address FROM ` + tableStorageChanges + ` WHERE block_number = {number:UInt64}
)
SELECT k.address AS address, p.prior_block AS prior_block,
    p.data.1 AS nonce, p.data.2 AS balance, p.data.3 AS code_hash
FROM keys AS k
LEFT JOIN (
    SELECT address, max(block_number) AS prior_block, argMax((nonce, balance, code_hash), block_number) AS data
    FROM ` + tableAccountChanges + `
    WHERE block_number >= {start:UInt64} AND block_number < {number:UInt64} AND address IN (SELECT address FROM keys)
    GROUP BY address
) AS p ON p.address = k.address
SETTINGS join_use_nulls = 0`

// blockStartSlotsQuery returns the recent prior state of storage slots written by block {number}.
const blockStartSlotsQuery = `WITH keys AS (
    SELECT DISTINCT address, slot FROM ` + tableStorageChanges + ` WHERE block_number = {number:UInt64}
)
SELECT k.address AS address, k.slot AS slot, p.prior_block AS prior_block, p.prior_value AS value
FROM keys AS k
LEFT JOIN (
    SELECT address, slot, max(block_number) AS prior_block, argMax(value, block_number) AS prior_value
    FROM ` + tableStorageChanges + `
    WHERE block_number >= {start:UInt64} AND block_number < {number:UInt64} AND (address, slot) IN (SELECT address, slot FROM keys)
    GROUP BY address, slot
) AS p ON p.address = k.address AND p.slot = k.slot
SETTINGS join_use_nulls = 0`

// olderChangesQuery looks up prior block numbers in the account or storage history table.
const olderChangesQuery = `WITH keys AS (
    SELECT identity, BLAKE3(identity) AS key,
        reinterpretAsUInt64(reverse(substring(key, 1, 8))) AS key_hi,
        reinterpretAsUInt64(reverse(substring(key, 9, 8))) AS key_lo
    FROM missing
)
SELECT k.identity AS identity, h.newest AS newest
FROM keys AS k
LEFT JOIN (
    SELECT k_hi, k_lo, max(block_number) AS newest FROM %s
    WHERE block_number < {start:UInt64} AND (k_hi, k_lo) IN (SELECT key_hi, key_lo FROM keys)
    GROUP BY k_hi, k_lo
) AS h ON h.k_hi = k.key_hi AND h.k_lo = k.key_lo
SETTINGS join_use_nulls = 0`

// olderAccountValues and olderSlotValues read exact change rows located by a history batch.
const olderAccountValues = `SELECT address, block_number AS prior_block, nonce, balance, code_hash
FROM ` + tableAccountChanges + `
WHERE (block_number, address) IN (SELECT height, identity FROM prior)`

const olderSlotValues = `SELECT address, slot, block_number AS prior_block, value
FROM ` + tableStorageChanges + `
WHERE (block_number, address, slot) IN (
    SELECT height, toFixedString(substring(identity, 1, 20), 20), toFixedString(substring(identity, 21), 32) FROM prior
)`

// codesQuery returns one copy of each requested bytecode.
const codesQuery = `SELECT code_hash, code
FROM ` + tableCode + `
WHERE code_hash IN (SELECT hash FROM requested)
LIMIT 1 BY code_hash`

// Reader reads the blocks the archive has committed. It is safe for concurrent use.
type Reader struct {
	client *clickhouse.Client
	// chainFirst is the chain's first block.
	chainFirst uint64
	first      uint64
	latest     func() uint64
}

var _ archive.ArchivalReader = (*Reader)(nil)

// OpenReader opens an initialized archive. latest reports its newest committed block.
func OpenReader(ctx context.Context, cfg clickhouse.Config, chainFirst uint64, latest func() uint64) (*Reader, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	r, err := newReader(cfg, chainFirst, latest)
	if err != nil {
		return nil, err
	}
	row, err := r.uint64Row(ctx, firstBlockQuery, nil, "first")
	if err != nil {
		r.client.Close()
		return nil, fmt.Errorf("read the archive's first block: %w", err)
	}
	if row[0] == 0 {
		r.client.Close()
		return nil, errors.New("archive has no recorded start")
	}
	r.first = row[0]
	return r, nil
}

func newReader(cfg clickhouse.Config, chainFirst uint64, latest func() uint64) (*Reader, error) {
	client, err := clickhouse.Open(cfg, clickhouse.Options{Name: "sei-archive-reader", MaxConns: readerConns})
	if err != nil {
		return nil, err
	}
	return &Reader{client: client, chainFirst: chainFirst, latest: latest}, nil
}

// FirstBlock returns the archive's recorded start.
func (r *Reader) FirstBlock() uint64 { return r.first }

// LatestBlock returns the newest committed block, or the block before FirstBlock for an empty archive.
func (r *Reader) LatestBlock() uint64 { return r.latest() }

// Close closes the reader's connections.
func (r *Reader) Close() error {
	r.client.Close()
	return nil
}

// TransactionByHash returns the earliest committed transaction found by hash, or archive.ErrNotFound
// when there is none. It gives up after lookupTimeout.
func (r *Reader) TransactionByHash(ctx context.Context, hash common.Hash) (*archive.Transaction, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	tx, err := r.findTransaction(ctx, hash)
	if err != nil {
		return nil, err
	}
	if err := r.readBlockHeader(ctx, tx); err != nil {
		return nil, err
	}
	return tx, nil
}

// findTransaction returns the earliest committed transaction found by hash, without its block's header.
func (r *Reader) findTransaction(ctx context.Context, hash common.Hash) (*archive.Transaction, error) {
	var (
		number  proto.ColUInt64
		index   proto.ColUInt32
		sender  = fixedString(20)
		payload proto.ColStr
		tx      *archive.Transaction
		raw     []byte
	)
	err := r.client.Do(ctx, ch.Query{
		Body:       transactionByHashQuery,
		Parameters: r.txByHashParameters(hash),
		Result: proto.Results{
			{Name: "block_number", Data: &number},
			{Name: "transaction_index", Data: &index},
			{Name: "sender", Data: sender},
			{Name: "transaction_payload", Data: &payload},
		},
		OnResult: func(context.Context, proto.Block) error {
			if tx == nil && number.Rows() > 0 {
				tx = &archive.Transaction{
					BlockNumber: number[0],
					Index:       index[0],
					Sender:      common.BytesToAddress(sender.Row(0)),
				}
				// The column reuses its buffer for the next block of rows.
				raw = append([]byte(nil), payload.RowBytes(0)...)
			}
			return nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("find transaction %s in the archive: %w", hash, err)
	}
	if tx == nil {
		return nil, archive.ErrNotFound
	}
	tx.Tx = new(ethtypes.Transaction)
	if err := tx.Tx.UnmarshalBinary(raw); err != nil {
		return nil, fmt.Errorf("decode archived transaction %d of block %d: %w", tx.Index, tx.BlockNumber, err)
	}
	return tx, nil
}

// readBlockHeader sets the header fields of tx's block, which the archive has committed.
func (r *Reader) readBlockHeader(ctx context.Context, tx *archive.Transaction) error {
	var (
		hash      proto.ColFixedStr32
		blockTime proto.ColUInt64
		baseFee   proto.ColUInt256
		found     bool
	)
	err := r.client.Do(ctx, ch.Query{
		Body:       blockHeaderQuery,
		Parameters: ch.Parameters(map[string]any{"number": tx.BlockNumber}),
		Result: proto.Results{
			{Name: "block_hash", Data: &hash},
			{Name: "time", Data: &blockTime},
			{Name: "base_fee_per_gas", Data: &baseFee},
		},
		OnResult: func(context.Context, proto.Block) error {
			if !found && hash.Rows() > 0 {
				found = true
				tx.BlockHash = hash[0]
				tx.BlockUnixNano = blockTime[0]
				tx.BaseFee = bigFromU256(baseFee[0])
			}
			return nil
		},
	})
	if err != nil {
		return fmt.Errorf("read header of archived block %d: %w", tx.BlockNumber, err)
	}
	if !found {
		return fmt.Errorf("archived block %d has no header", tx.BlockNumber)
	}
	return nil
}

// bigFromU256 returns v as a big.Int.
func bigFromU256(v proto.UInt256) *big.Int {
	return (&uint256.Int{v.Low.Low, v.Low.High, v.High.Low, v.High.High}).ToBig()
}

// ReceiptByHash returns the earliest committed transaction found by hash with its receipt, or
// archive.ErrNotFound when there is none. It gives up after lookupTimeout.
func (r *Reader) ReceiptByHash(ctx context.Context, hash common.Hash) (*archive.Tx, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	tx, err := r.findReceipt(ctx, hash)
	if err != nil {
		return nil, err
	}
	// The transaction is at or below the newest committed block, so its block is committed.
	block, _, err := r.findBlock(ctx, blockByNumberQuery, map[string]any{"number": tx.Receipt.BlockNumber.Uint64()})
	if err != nil {
		return nil, fmt.Errorf("read the block of archived transaction %s: %w", hash, err)
	}
	tx.Receipt.BlockHash = block.Hash
	if tx.Receipt.Logs, err = r.readTransactionLogs(ctx, tx.Receipt); err != nil {
		return nil, err
	}
	tx.Receipt.Bloom = ethtypes.CreateBloom(tx.Receipt)
	return tx, nil
}

// txByHashParameters returns the parameters of txByHashFilter for hash.
func (r *Reader) txByHashParameters(hash common.Hash) []proto.Parameter {
	return ch.Parameters(map[string]any{
		"prefix": binary.BigEndian.Uint64(hash[:8]),
		"hash":   hex.EncodeToString(hash[:]),
		"head":   r.LatestBlock(),
	})
}

// findReceipt returns the earliest committed transaction found by hash with its receipt, without the receipt's
// logs and bloom.
func (r *Reader) findReceipt(ctx context.Context, hash common.Hash) (*archive.Tx, error) {
	var (
		rows = newReceiptColumns()
		tx   *archive.Tx
	)
	err := r.client.Do(ctx, ch.Query{
		Body:       receiptByHashQuery,
		Parameters: r.txByHashParameters(hash),
		Result:     rows.results(),
		OnResult: func(context.Context, proto.Block) error {
			if tx != nil || rows.number.Rows() == 0 {
				return nil
			}
			var err error
			tx, err = rows.tx(0)
			return err
		},
	})
	if err != nil {
		return nil, fmt.Errorf("find transaction %s in the archive: %w", hash, err)
	}
	if tx == nil {
		return nil, archive.ErrNotFound
	}
	return tx, nil
}

// BlockReceipts returns the committed transactions of block number with their receipts, in the block's order, or
// archive.ErrNotFound when there is no such block. It gives up after lookupTimeout.
func (r *Reader) BlockReceipts(ctx context.Context, number uint64) ([]*archive.Tx, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	block, txCount, err := r.findCommittedBlock(ctx, blockByNumberQuery, map[string]any{"number": number})
	if err != nil {
		return nil, err
	}
	txs, err := r.readBlockReceipts(ctx, number)
	if err != nil {
		return nil, err
	}
	if len(txs) != int(txCount) {
		return nil, fmt.Errorf("archived block %d lists %d transactions but holds %d", number, txCount, len(txs))
	}
	for _, tx := range txs {
		tx.Receipt.BlockHash = block.Hash
	}
	if err := r.readBlockLogs(ctx, number, txs); err != nil {
		return nil, err
	}
	for _, tx := range txs {
		tx.Receipt.Bloom = ethtypes.CreateBloom(tx.Receipt)
	}
	return txs, nil
}

// readBlockReceipts returns the transactions of block number, which the archive has committed, with their receipts
// without logs, block hash and bloom, in the block's order.
func (r *Reader) readBlockReceipts(ctx context.Context, number uint64) ([]*archive.Tx, error) {
	var (
		rows = newReceiptColumns()
		txs  []*archive.Tx
	)
	err := r.client.Do(ctx, ch.Query{
		Body:       blockReceiptsQuery,
		Parameters: ch.Parameters(map[string]any{"number": number}),
		Result:     rows.results(),
		OnResult: func(context.Context, proto.Block) error {
			for i := range rows.number.Rows() {
				tx, err := rows.tx(i)
				if err != nil {
					return err
				}
				txs = append(txs, tx)
			}
			return nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("read the receipts of archived block %d: %w", number, err)
	}
	return txs, nil
}

func newLogColumns() *logColumns {
	return &logColumns{address: fixedString(20), topics: proto.NewArray[[32]byte](new(proto.ColFixedStr32))}
}

func (c *logColumns) results() proto.Results {
	return proto.Results{
		{Name: "log_index", Data: &c.logIndex},
		{Name: "address", Data: c.address},
		{Name: "topics", Data: c.topics},
		{Name: "data", Data: &c.data},
	}
}

// log returns a log independent of the column buffers, with an empty topics array for LOG0.
func (c *logColumns) log(i int, number uint64, blockHash, txHash common.Hash, txIndex uint) *ethtypes.Log {
	raw := c.topics.Row(i)
	topics := make([]common.Hash, len(raw))
	for j, topic := range raw {
		topics[j] = topic
	}
	return &ethtypes.Log{
		Address:     common.BytesToAddress(c.address.Row(i)),
		Topics:      topics,
		Data:        append([]byte(nil), c.data.RowBytes(i)...),
		BlockNumber: number,
		BlockHash:   blockHash,
		TxHash:      txHash,
		TxIndex:     txIndex,
		Index:       uint(c.logIndex[i]),
	}
}

// readBlockLogs sets the logs of each of txs, the transactions of block number in the block's order, which the
// archive has committed.
func (r *Reader) readBlockLogs(ctx context.Context, number uint64, txs []*archive.Tx) error {
	cols := newLogColumns()
	err := r.client.Do(ctx, ch.Query{
		Body:       blockLogsQuery,
		Parameters: ch.Parameters(map[string]any{"number": number}),
		Result:     append(proto.Results{{Name: "transaction_index", Data: &cols.txIndex}}, cols.results()...),
		OnResult: func(context.Context, proto.Block) error {
			for i := range cols.txIndex {
				if int(cols.txIndex[i]) >= len(txs) {
					return fmt.Errorf("log %d names transaction %d of a block of %d transactions", cols.logIndex[i], cols.txIndex[i], len(txs))
				}
				receipt := txs[cols.txIndex[i]].Receipt
				receipt.Logs = append(receipt.Logs, cols.log(i, number, receipt.BlockHash, receipt.TxHash, receipt.TransactionIndex))
			}
			return nil
		},
	})
	if err != nil {
		return fmt.Errorf("read the logs of archived block %d: %w", number, err)
	}
	return nil
}

// receiptColumns holds the rows a query selecting receiptSelect returns.
type receiptColumns struct {
	number, cumGas, gasUsed     proto.ColUInt64
	index                       proto.ColUInt32
	hash, sender, contract      *proto.ColFixedStr
	txType, status, hasContract proto.ColUInt8
	payload                     proto.ColStr
	price                       proto.ColUInt256
}

// newReceiptColumns returns empty receiptColumns.
func newReceiptColumns() *receiptColumns {
	return &receiptColumns{hash: fixedString(32), sender: fixedString(20), contract: fixedString(20)}
}

// results returns the query results that fill c.
func (c *receiptColumns) results() proto.Results {
	return proto.Results{
		{Name: "block_number", Data: &c.number},
		{Name: "transaction_index", Data: &c.index},
		{Name: "transaction_hash", Data: c.hash},
		{Name: "sender", Data: c.sender},
		{Name: "transaction_type", Data: &c.txType},
		{Name: "transaction_payload", Data: &c.payload},
		{Name: "receipt_status", Data: &c.status},
		{Name: "cumulative_gas_used", Data: &c.cumGas},
		{Name: "gas_used", Data: &c.gasUsed},
		{Name: "effective_gas_price", Data: &c.price},
		{Name: "has_contract_address", Data: &c.hasContract},
		{Name: "contract_address", Data: c.contract},
	}
}

// tx returns row i as a transaction with its receipt, without the receipt's logs, block hash and bloom.
func (c *receiptColumns) tx(i int) (*archive.Tx, error) {
	receipt := &ethtypes.Receipt{
		Type:              c.txType[i],
		Status:            uint64(c.status[i]),
		CumulativeGasUsed: c.cumGas[i],
		TxHash:            common.BytesToHash(c.hash.Row(i)),
		GasUsed:           c.gasUsed[i],
		EffectiveGasPrice: bigFromU256(c.price[i]),
		BlockNumber:       new(big.Int).SetUint64(c.number[i]),
		TransactionIndex:  uint(c.index[i]),
	}
	if c.hasContract[i] != 0 {
		receipt.ContractAddress = common.BytesToAddress(c.contract.Row(i))
	}
	// Decoding copies the payload out of the column, which reuses its buffer for the next block of rows.
	tx := new(ethtypes.Transaction)
	if err := tx.UnmarshalBinary(c.payload.RowBytes(i)); err != nil {
		return nil, fmt.Errorf("decode archived transaction %d of block %d: %w", c.index[i], c.number[i], err)
	}
	return &archive.Tx{Tx: tx, Sender: common.BytesToAddress(c.sender.Row(i)), Receipt: receipt}, nil
}

// readTransactionLogs returns the logs of receipt's transaction, which the archive has committed, in the block's
// order.
func (r *Reader) readTransactionLogs(ctx context.Context, receipt *ethtypes.Receipt) ([]*ethtypes.Log, error) {
	var logs []*ethtypes.Log
	cols := newLogColumns()
	number := receipt.BlockNumber.Uint64()
	err := r.client.Do(ctx, ch.Query{
		Body: transactionLogsQuery,
		Parameters: ch.Parameters(map[string]any{
			"number": number,
			"index":  receipt.TransactionIndex,
		}),
		Result: cols.results(),
		OnResult: func(context.Context, proto.Block) error {
			for i := range cols.logIndex {
				logs = append(logs, cols.log(i, number, receipt.BlockHash, receipt.TxHash, receipt.TransactionIndex))
			}
			return nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("read the logs of archived transaction %d of block %d: %w", receipt.TransactionIndex, number, err)
	}
	return logs, nil
}

// rangeTimeout bounds a read spanning multiple blocks.
const rangeTimeout = 10 * time.Second

// logsInRangeQuery returns the committed logs of blocks {from} through {to} that the filter parameters admit, in
// block, transaction and log order. Each address and topic parameter is a comma-separated list of hex values, and
// an empty one leaves its position unconstrained. {ntopics} is the filter's topic-position count, and a log must
// have at least that many topics, as go-ethereum's filter requires.
const logsInRangeQuery = `SELECT block_number, transaction_index, block_hash, transaction_hash, log_index, address, topics, data
FROM ` + tableLogs + `
WHERE block_number BETWEEN {from:UInt64} AND {to:UInt64}
  AND block_number <= {head:UInt64}
  AND length(topics) >= {ntopics:UInt64}
  AND (empty({addrs:String}) OR has(arrayMap(a -> toFixedString(unhex(a), 20), splitByChar(',', {addrs:String})), address))
  AND (empty({t0:String}) OR has(arrayMap(t -> toFixedString(unhex(t), 32), splitByChar(',', {t0:String})), topics[1]))
  AND (empty({t1:String}) OR has(arrayMap(t -> toFixedString(unhex(t), 32), splitByChar(',', {t1:String})), topics[2]))
  AND (empty({t2:String}) OR has(arrayMap(t -> toFixedString(unhex(t), 32), splitByChar(',', {t2:String})), topics[3]))
  AND (empty({t3:String}) OR has(arrayMap(t -> toFixedString(unhex(t), 32), splitByChar(',', {t3:String})), topics[4]))
ORDER BY block_number, transaction_index, log_index`

// FilterLogs calls yield with each committed log in blocks fromBlock through toBlock whose address and topic
// positions crit names. It stops and returns the error yield returns.
func (r *Reader) FilterLogs(ctx context.Context, fromBlock, toBlock uint64, crit filters.FilterCriteria, yield func(*ethtypes.Log) error) error {
	ctx, cancel := context.WithTimeout(ctx, rangeTimeout)
	defer cancel()
	var (
		cols     = newLogColumns()
		yieldErr error
	)
	err := r.client.Do(ctx, ch.Query{
		Body:       logsInRangeQuery,
		Parameters: ch.Parameters(logFilterParameters(fromBlock, toBlock, r.LatestBlock(), crit)),
		Result: append(proto.Results{
			{Name: "block_number", Data: &cols.number},
			{Name: "transaction_index", Data: &cols.txIndex},
			{Name: "block_hash", Data: &cols.blockHash},
			{Name: "transaction_hash", Data: &cols.txHash},
		}, cols.results()...),
		OnResult: func(context.Context, proto.Block) error {
			for i := range cols.number {
				lg := cols.log(i, cols.number[i], cols.blockHash[i], cols.txHash[i], uint(cols.txIndex[i]))
				if yieldErr = yield(lg); yieldErr != nil {
					return yieldErr
				}
			}
			return nil
		},
	})
	// yield's error is returned as it is, so the caller can tell its own failure from a failed read.
	if yieldErr != nil {
		return yieldErr
	}
	if err != nil {
		return fmt.Errorf("read the logs of archived blocks %d through %d: %w", fromBlock, toBlock, err)
	}
	return nil
}

// logFilterParameters returns the parameters of logsInRangeQuery for crit over blocks from through to, read at head.
// Each address and topic position is a comma-separated list of hex values, so the values never enter the SQL text.
func logFilterParameters(from, to, head uint64, crit filters.FilterCriteria) map[string]any {
	addrs := make([]string, 0, len(crit.Addresses))
	for _, addr := range crit.Addresses {
		addrs = append(addrs, hex.EncodeToString(addr[:]))
	}
	params := map[string]any{
		"from":    from,
		"to":      to,
		"head":    head,
		"ntopics": uint64(len(crit.Topics)),
		"addrs":   strings.Join(addrs, ","),
	}
	// logsInRangeQuery constrains the first four topic positions, the most a log holds.
	for i, key := range [...]string{"t0", "t1", "t2", "t3"} {
		var topics []string
		if i < len(crit.Topics) {
			for _, topic := range crit.Topics[i] {
				topics = append(topics, hex.EncodeToString(topic[:]))
			}
		}
		params[key] = strings.Join(topics, ",")
	}
	return params
}

// BlockByNumber returns the committed block numbered number, or archive.ErrNotFound when there is none. It gives
// up after lookupTimeout.
func (r *Reader) BlockByNumber(ctx context.Context, number uint64) (*archive.Block, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	return r.readBlock(ctx, blockByNumberQuery, map[string]any{"number": number})
}

// BlockByHash returns the committed block found by hash, or archive.ErrNotFound when there is none. It gives up
// after lookupTimeout.
func (r *Reader) BlockByHash(ctx context.Context, hash common.Hash) (*archive.Block, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	return r.readBlock(ctx, blockByHashQuery, map[string]any{
		"prefix": binary.BigEndian.Uint64(hash[:8]),
		"hash":   hex.EncodeToString(hash[:]),
	})
}

// BlockHeader returns the committed block numbered number without its transactions, or archive.ErrNotFound when
// there is none. It gives up after lookupTimeout.
func (r *Reader) BlockHeader(ctx context.Context, number uint64) (*archive.Block, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	block, _, err := r.findCommittedBlock(ctx, blockByNumberQuery, map[string]any{"number": number})
	return block, err
}

// readBlock returns the committed block whose header query selects when run with params, or archive.ErrNotFound
// when there is none.
func (r *Reader) readBlock(ctx context.Context, query string, params map[string]any) (*archive.Block, error) {
	block, txCount, err := r.findCommittedBlock(ctx, query, params)
	if err != nil {
		return nil, err
	}
	if block.Txs, err = r.readBlockTransactions(ctx, block.Number); err != nil {
		return nil, err
	}
	if len(block.Txs) != int(txCount) {
		return nil, fmt.Errorf("archived block %d lists %d transactions but holds %d", block.Number, txCount, len(block.Txs))
	}
	return block, nil
}

// BlockBloom returns the union of a committed block's log blooms.
func (r *Reader) BlockBloom(ctx context.Context, number uint64) (ethtypes.Bloom, error) {
	if number < r.first || number > r.LatestBlock() {
		return ethtypes.Bloom{}, archive.ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	var bloom ethtypes.Bloom
	cols := newLogColumns()
	err := r.client.Do(ctx, ch.Query{
		Body:       `SELECT address, topics FROM ` + tableLogs + ` WHERE block_number = {number:UInt64}`,
		Parameters: ch.Parameters(map[string]any{"number": number}),
		Result: proto.Results{
			{Name: "address", Data: cols.address},
			{Name: "topics", Data: cols.topics},
		},
		OnResult: func(context.Context, proto.Block) error {
			var buf [6]byte
			for i := range cols.address.Rows() {
				bloom.AddWithBuffer(cols.address.Row(i), &buf)
				for _, topic := range cols.topics.Row(i) {
					bloom.AddWithBuffer(topic[:], &buf)
				}
			}
			return nil
		},
	})
	if err != nil {
		return ethtypes.Bloom{}, fmt.Errorf("read the bloom of archived block %d: %w", number, err)
	}
	return bloom, nil
}

// findCommittedBlock returns the header of the committed block that query selects when run with params, without
// its transactions, and the number of transactions the block lists. It returns archive.ErrNotFound when query
// selects none.
func (r *Reader) findCommittedBlock(ctx context.Context, query string, params map[string]any) (*archive.Block, uint32, error) {
	block, txCount, err := r.findBlock(ctx, query, params)
	if err == nil && block.Number > r.LatestBlock() {
		// The rows above the newest committed block belong to a batch not yet committed.
		return nil, 0, archive.ErrNotFound
	}
	return block, txCount, err
}

// findBlock returns the header of the block that query selects when run with params, without its transactions,
// and the number of transactions the block lists. It returns archive.ErrNotFound when query selects none.
func (r *Reader) findBlock(ctx context.Context, query string, params map[string]any) (*archive.Block, uint32, error) {
	var (
		number, gasUsed proto.ColUInt64
		hash, parent    proto.ColFixedStr32
		blockTime       proto.ColUInt64
		txCount         proto.ColUInt32
		baseFee         proto.ColUInt256
		block           *archive.Block
		count           uint32
	)
	err := r.client.Do(ctx, ch.Query{
		Body:       query,
		Parameters: ch.Parameters(params),
		Result: proto.Results{
			{Name: "block_number", Data: &number},
			{Name: "block_hash", Data: &hash},
			{Name: "parent_hash", Data: &parent},
			{Name: "time", Data: &blockTime},
			{Name: "transaction_count", Data: &txCount},
			{Name: "gas_used", Data: &gasUsed},
			{Name: "base_fee_per_gas", Data: &baseFee},
		},
		OnResult: func(context.Context, proto.Block) error {
			if block == nil && number.Rows() > 0 {
				block = &archive.Block{
					Number:     number[0],
					Hash:       hash[0],
					ParentHash: parent[0],
					UnixNano:   blockTime[0],
					GasUsed:    gasUsed[0],
					BaseFee:    bigFromU256(baseFee[0]),
				}
				count = txCount[0]
			}
			return nil
		},
	})
	if err != nil {
		return nil, 0, fmt.Errorf("find a block in the archive: %w", err)
	}
	if block == nil {
		return nil, 0, archive.ErrNotFound
	}
	return block, count, nil
}

// readBlockTransactions returns the transactions of block number, which the archive has committed, in the block's
// order.
func (r *Reader) readBlockTransactions(ctx context.Context, number uint64) ([][]byte, error) {
	var (
		payload proto.ColStr
		txs     [][]byte
	)
	err := r.client.Do(ctx, ch.Query{
		Body:       blockTransactionsQuery,
		Parameters: ch.Parameters(map[string]any{"number": number}),
		Result:     proto.Results{{Name: "transaction_payload", Data: &payload}},
		OnResult: func(context.Context, proto.Block) error {
			for i := range payload.Rows() {
				// The column reuses its buffer for the next block of rows.
				txs = append(txs, append([]byte(nil), payload.RowBytes(i)...))
			}
			return nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("read the transactions of archived block %d: %w", number, err)
	}
	return txs, nil
}

// BlockStatsRange returns committed blocks in [from, to] with the requested gas-weighted price percentiles.
func (r *Reader) BlockStatsRange(ctx context.Context, from, to uint64, percentiles []float64) (map[uint64]receipttypes.BlockStats, error) {
	ctx, cancel := context.WithTimeout(ctx, rangeTimeout)
	defer cancel()
	rows := make(map[uint64]receipttypes.BlockStats)
	from, to = max(from, r.first), min(to, r.LatestBlock())
	if from > to {
		return rows, nil
	}
	params := ch.Parameters(map[string]any{"from": from, "to": to})
	var (
		number, gas proto.ColUInt64
		count       proto.ColUInt32
		txs         uint64
	)
	err := r.client.Do(ctx, ch.Query{
		Body:       feeHeadersQuery,
		Parameters: params,
		Result: proto.Results{
			{Name: "block_number", Data: &number},
			{Name: "gas_used", Data: &gas},
			{Name: "transaction_count", Data: &count},
		},
		OnResult: func(context.Context, proto.Block) error {
			for i, n := range number {
				rows[n] = receipttypes.BlockStats{TotalGasUsed: gas[i], TxCount: count[i]}
				txs += uint64(count[i])
			}
			return nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("read fee headers: %w", err)
	}
	if len(percentiles) > 0 && txs > 0 {
		if err := r.readPrices(ctx, params, rows, percentiles, txs); err != nil {
			return nil, fmt.Errorf("read fee prices: %w", err)
		}
	}
	return rows, nil
}

// BaseFeeRange returns the base fee of each committed block in [from, to].
func (r *Reader) BaseFeeRange(ctx context.Context, from, to uint64) (map[uint64]*big.Int, error) {
	ctx, cancel := context.WithTimeout(ctx, rangeTimeout)
	defer cancel()
	fees := make(map[uint64]*big.Int)
	from, to = max(from, r.first), min(to, r.LatestBlock())
	if from > to {
		return fees, nil
	}
	var (
		number  proto.ColUInt64
		baseFee proto.ColUInt256
	)
	err := r.client.Do(ctx, ch.Query{
		Body:       baseFeesQuery,
		Parameters: ch.Parameters(map[string]any{"from": from, "to": to}),
		Result: proto.Results{
			{Name: "block_number", Data: &number},
			{Name: "base_fee_per_gas", Data: &baseFee},
		},
		OnResult: func(context.Context, proto.Block) error {
			for i, n := range number {
				fees[n] = bigFromU256(baseFee[i])
			}
			return nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("read the base fees of archived blocks %d through %d: %w", from, to, err)
	}
	return fees, nil
}

// readPrices fills the price percentiles of rows, keeping only one block's transactions in memory.
func (r *Reader) readPrices(
	ctx context.Context,
	params []proto.Parameter,
	rows map[uint64]receipttypes.BlockStats,
	percentiles []float64,
	expected uint64,
) error {
	var (
		number, gas   proto.ColUInt64
		price         proto.ColUInt256
		current, seen uint64
		builder       receiptmetrics.BlockStatsBuilder
	)
	finish := func() error {
		if current == 0 {
			return nil
		}
		stats := rows[current]
		prices := builder.Stats(percentiles)
		if prices.TxCount != stats.TxCount {
			return fmt.Errorf("archived block %d lists %d transactions but holds %d",
				current, stats.TxCount, prices.TxCount)
		}
		stats.PricedGasUsed = prices.PricedGasUsed
		stats.PricePercentiles = prices.PricePercentiles
		rows[current] = stats
		return nil
	}
	err := r.client.Do(ctx, ch.Query{
		Body:       feeRewardsQuery,
		Parameters: params,
		Result: proto.Results{
			{Name: "block_number", Data: &number},
			{Name: "gas_used", Data: &gas},
			{Name: "effective_gas_price", Data: &price},
		},
		OnResult: func(context.Context, proto.Block) error {
			for i, n := range number {
				if n != current {
					if err := finish(); err != nil {
						return err
					}
					current = n
					builder = receiptmetrics.BlockStatsBuilder{}
				}
				builder.Add(gas[i], bigFromU256(price[i]))
				seen++
			}
			return nil
		},
	})
	if err != nil {
		return err
	}
	if seen != expected {
		return fmt.Errorf("archive lists %d transactions but holds %d", expected, seen)
	}
	return finish()
}

// AccountAt returns addr's account after block, and the newest block the archive holds. It returns
// archive.ErrUnchanged or archive.ErrNotFound as archive.ArchivalReader's AccountAt does, and gives up after
// lookupTimeout.
func (r *Reader) AccountAt(ctx context.Context, addr common.Address, block uint64) (gigatypes.Account, uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	changed, head, err := r.changeAt(ctx, accountChangeQuery, map[string]any{"address": hex.EncodeToString(addr[:])}, block)
	if err != nil {
		return gigatypes.Account{}, head, err
	}
	if changed == 0 {
		return gigatypes.Account{CodeHash: gigatypes.EmptyCodeHash}, head, nil
	}
	account, err := r.readAccount(ctx, addr, changed)
	return account, head, err
}

// StorageAt returns the value at slot in addr's storage after block, and the newest block the archive holds.
// It fails as AccountAt does, and gives up after lookupTimeout.
func (r *Reader) StorageAt(ctx context.Context, addr common.Address, slot common.Hash, block uint64) (common.Hash, uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	changed, head, err := r.changeAt(ctx, storageChangeQuery, map[string]any{
		"address": hex.EncodeToString(addr[:]),
		"slot":    hex.EncodeToString(slot[:]),
	}, block)
	if err != nil || changed == 0 {
		return common.Hash{}, head, err
	}
	value, err := r.readStorage(ctx, addr, slot, changed)
	return value, head, err
}

// Code returns the bytecode whose hash is codeHash, or archive.ErrNotFound when the archive holds none. It
// gives up after lookupTimeout.
func (r *Reader) Code(ctx context.Context, codeHash common.Hash) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	var (
		code  proto.ColStr
		out   []byte
		found bool
	)
	err := r.client.Do(ctx, ch.Query{
		Body:       codeQuery,
		Parameters: ch.Parameters(map[string]any{"hash": hex.EncodeToString(codeHash[:])}),
		Result:     proto.Results{{Name: "code", Data: &code}},
		OnResult: func(context.Context, proto.Block) error {
			if !found && code.Rows() > 0 {
				found = true
				// The column reuses its buffer for the next block of rows.
				out = append([]byte{}, code.RowBytes(0)...)
			}
			return nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("read code %s from the archive: %w", codeHash, err)
	}
	if !found {
		return nil, archive.ErrNotFound
	}
	return out, nil
}

// changeAt returns the newest block at or below block in which the account or slot that key's parameters
// name changed, as the history table of query records it, and the newest block the archive holds. It returns 0
// when the state after block is the empty one the chain started with, and archive.ErrUnchanged or
// archive.ErrNotFound as AccountAt does.
func (r *Reader) changeAt(ctx context.Context, query string, key map[string]any, block uint64) (uint64, uint64, error) {
	head := r.LatestBlock()
	first := r.first
	if block < first || block > head {
		return 0, head, archive.ErrNotFound
	}
	changed, err := r.newestChange(ctx, query, key, block)
	if changed != 0 || err != nil {
		return changed, head, err
	}
	if first == r.chainFirst {
		// The archive holds every change since the chain started with no state.
		return 0, head, nil
	}
	// The state after block is the one from before the archive's first block. It is known only when no block up
	// to the head changed it either, as it is then the state after the head.
	latest, err := r.newestChange(ctx, query, key, head)
	if err != nil {
		return 0, head, err
	}
	if latest == 0 {
		return 0, head, archive.ErrUnchanged
	}
	return 0, head, archive.ErrNotFound
}

// newestChange returns the newest block at or below block in which the account or slot that key's parameters
// name changed, as the history table of query records it, or 0 when there is none.
func (r *Reader) newestChange(ctx context.Context, query string, key map[string]any, block uint64) (uint64, error) {
	params := map[string]any{"block": block}
	maps.Copy(params, key)
	row, err := r.uint64Row(ctx, query, params, "changed")
	if err != nil {
		return 0, fmt.Errorf("read the newest change up to block %d from the archive: %w", block, err)
	}
	return row[0], nil
}

// uint64Row returns the one row of the UInt64 columns names that body selects when run with params.
func (r *Reader) uint64Row(ctx context.Context, body string, params map[string]any, names ...string) ([]uint64, error) {
	columns := make([]proto.ColUInt64, len(names))
	results := make(proto.Results, len(names))
	for i, name := range names {
		results[i] = proto.ResultColumn{Name: name, Data: &columns[i]}
	}
	var row []uint64
	err := r.client.Do(ctx, ch.Query{
		Body:       body,
		Parameters: ch.Parameters(params),
		Result:     results,
		OnResult: func(context.Context, proto.Block) error {
			// The row is copied out before the columns take the next block of rows.
			if row == nil && columns[0].Rows() > 0 {
				row = make([]uint64, len(columns))
				for i := range columns {
					row[i] = columns[i][0]
				}
			}
			return nil
		},
	})
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, errors.New("the query returned no row")
	}
	return row, nil
}

// readAccount returns addr's state that block left, which block must have changed.
func (r *Reader) readAccount(ctx context.Context, addr common.Address, block uint64) (gigatypes.Account, error) {
	var (
		nonce    proto.ColUInt64
		balance  proto.ColUInt256
		codeHash proto.ColFixedStr32
		account  gigatypes.Account
		found    bool
	)
	err := r.client.Do(ctx, ch.Query{
		Body:       accountQuery,
		Parameters: ch.Parameters(map[string]any{"block": block, "address": hex.EncodeToString(addr[:])}),
		Result: proto.Results{
			{Name: "nonce", Data: &nonce},
			{Name: "balance", Data: &balance},
			{Name: "code_hash", Data: &codeHash},
		},
		OnResult: func(context.Context, proto.Block) error {
			if !found && nonce.Rows() > 0 {
				found = true
				account = gigatypes.Account{Balance: hashFromU256(balance[0]), Nonce: nonce[0], CodeHash: codeHash[0]}
			}
			return nil
		},
	})
	if err != nil {
		return gigatypes.Account{}, fmt.Errorf("read account %s after block %d from the archive: %w", addr, block, err)
	}
	if !found {
		// The change was of another account with the same key.
		return gigatypes.Account{}, fmt.Errorf("the archive lists a change of account %s in block %d but holds none", addr, block)
	}
	return account, nil
}

// readStorage returns the value of slot in addr's storage that block left, which block must have changed.
func (r *Reader) readStorage(ctx context.Context, addr common.Address, slot common.Hash, block uint64) (common.Hash, error) {
	var (
		values proto.ColFixedStr32
		value  common.Hash
		found  bool
	)
	err := r.client.Do(ctx, ch.Query{
		Body: storageQuery,
		Parameters: ch.Parameters(map[string]any{
			"block":   block,
			"address": hex.EncodeToString(addr[:]),
			"slot":    hex.EncodeToString(slot[:]),
		}),
		Result: proto.Results{{Name: "value", Data: &values}},
		OnResult: func(context.Context, proto.Block) error {
			if !found && values.Rows() > 0 {
				found = true
				value = values[0]
			}
			return nil
		},
	})
	if err != nil {
		return common.Hash{}, fmt.Errorf("read slot %s of %s after block %d from the archive: %w", slot, addr, block, err)
	}
	if !found {
		// The change was of another slot with the same key.
		return common.Hash{}, fmt.Errorf("the archive lists a change of slot %s of %s in block %d but holds none", slot, addr, block)
	}
	return value, nil
}

// hashFromU256 returns v as a 256-bit big-endian value.
func hashFromU256(v proto.UInt256) common.Hash {
	return (&uint256.Int{v.Low.Low, v.Low.High, v.High.Low, v.High.High}).Bytes32()
}

// BlockStart returns a partial snapshot of the state before block number for replay.
func (r *Reader) BlockStart(ctx context.Context, number uint64) (*archive.State, error) {
	ctx, cancel := context.WithTimeout(ctx, rangeTimeout)
	defer cancel()
	if number < r.first || number > r.LatestBlock() {
		return nil, archive.ErrNotFound
	}
	state := &archive.State{
		Accounts: map[common.Address]gigatypes.Account{},
		Slots:    map[archive.Slot]common.Hash{},
		Code:     map[common.Hash][]byte{},
	}
	if number == r.first {
		// The archive does not hold the state after block number-1.
		return state, nil
	}
	start := r.first
	if number-start > preloadBlocks {
		start = number - preloadBlocks
	}
	if err := r.readBlockStartAccounts(ctx, start, number, state.Accounts); err != nil {
		return nil, err
	}
	if err := r.readBlockStartSlots(ctx, start, number, state.Slots); err != nil {
		return nil, err
	}
	if err := r.readCodes(ctx, state); err != nil {
		return nil, err
	}
	return state, nil
}

// historyBatch locates older changes for keys missing from the recent window.
// Keys are addresses or the concatenation of address and slot.
type historyBatch struct {
	table       string
	keys        *proto.ColFixedStr
	valuesQuery string
	empty       func([]byte)
}

func (b historyBatch) add(key []byte, fromGenesis bool) {
	if fromGenesis {
		// A miss is a known empty value only when the search covered the entire chain.
		b.empty(key)
		return
	}
	b.keys.Append(key)
}

// preload reads the recent window, then batches any large set of unresolved keys.
func (r *Reader) preload(ctx context.Context, start, number uint64, recent ch.Query, misses historyBatch) error {
	recent.Parameters = ch.Parameters(map[string]any{"number": number, "start": start})
	if err := r.client.Do(ctx, recent); err != nil {
		return err
	}
	if misses.keys.Rows() < batchMisses || start == r.first {
		return nil
	}
	prior, err := r.olderChanges(ctx, start, misses)
	if err != nil || len(prior) == 0 {
		return err
	}
	return r.client.Do(ctx, ch.Query{
		Body:          misses.valuesQuery,
		ExternalTable: "prior",
		ExternalData:  prior,
		Result:        recent.Result,
		OnResult:      recent.OnResult,
	})
}

// olderChanges returns the last change before start for each key with an archived change.
func (r *Reader) olderChanges(ctx context.Context, start uint64, batch historyBatch) (proto.Input, error) {
	// Pass keys as external data so the history aggregation runs once, even
	// though the change values also need a filter on (block_number, key).
	identity, found := fixedString(batch.keys.Size), fixedString(batch.keys.Size)
	var newest, heights proto.ColUInt64
	err := r.client.Do(ctx, ch.Query{
		Body: fmt.Sprintf(olderChangesQuery, batch.table),
		// An inactive key may itself have a long history. Budget two default
		// index granules per key and fall back to point reads on overflow.
		Settings: []ch.Setting{
			{Key: "max_rows_to_read", Value: strconv.Itoa(batch.keys.Rows() * 2 * 8192)},
			{Key: "read_overflow_mode", Value: "throw"},
		},
		Parameters:    ch.Parameters(map[string]any{"start": start}),
		ExternalTable: "missing",
		ExternalData:  proto.Input{{Name: "identity", Data: batch.keys}},
		Result:        proto.Results{{Name: "identity", Data: identity}, {Name: "newest", Data: &newest}},
		OnResult: func(context.Context, proto.Block) error {
			for i, height := range newest {
				if height != 0 {
					found.Append(identity.Row(i))
					heights.Append(height)
				} else if r.first == r.chainFirst {
					batch.empty(identity.Row(i))
				}
			}
			return nil
		},
	})
	if errors.Is(err, proto.ErrTooManyRows) {
		return nil, nil
	}
	if err != nil || len(heights) == 0 {
		return nil, err
	}
	return proto.Input{{Name: "identity", Data: found}, {Name: "height", Data: &heights}}, nil
}

func (r *Reader) readBlockStartAccounts(ctx context.Context, start, number uint64, accounts map[common.Address]gigatypes.Account) error {
	var (
		address    = fixedString(20)
		priorBlock proto.ColUInt64
		nonce      proto.ColUInt64
		balance    proto.ColUInt256
		codeHash   proto.ColFixedStr32
	)
	misses := historyBatch{
		table:       tableAccountHistory,
		keys:        fixedString(common.AddressLength),
		valuesQuery: olderAccountValues,
		empty: func(key []byte) {
			accounts[common.BytesToAddress(key)] = gigatypes.Account{CodeHash: gigatypes.EmptyCodeHash}
		},
	}
	err := r.preload(ctx, start, number, ch.Query{
		Body: blockStartAccountsQuery,
		Result: proto.Results{
			{Name: "address", Data: address},
			{Name: "prior_block", Data: &priorBlock},
			{Name: "nonce", Data: &nonce},
			{Name: "balance", Data: &balance},
			{Name: "code_hash", Data: &codeHash},
		},
		OnResult: func(context.Context, proto.Block) error {
			for i := range priorBlock {
				if priorBlock[i] != 0 {
					accounts[common.BytesToAddress(address.Row(i))] = gigatypes.Account{
						Balance: hashFromU256(balance[i]), Nonce: nonce[i], CodeHash: codeHash[i],
					}
				} else {
					misses.add(address.Row(i), start == r.chainFirst)
				}
			}
			return nil
		},
	}, misses)
	if err != nil {
		return fmt.Errorf("read the accounts archived block %d executed against: %w", number, err)
	}
	return nil
}

func (r *Reader) readBlockStartSlots(ctx context.Context, start, number uint64, slots map[archive.Slot]common.Hash) error {
	var (
		address    = fixedString(20)
		slot       proto.ColFixedStr32
		priorBlock proto.ColUInt64
		value      proto.ColFixedStr32
	)
	misses := historyBatch{
		table:       tableStorageHistory,
		keys:        fixedString(common.AddressLength + common.HashLength),
		valuesQuery: olderSlotValues,
		empty: func(key []byte) {
			slots[archive.Slot{Address: common.BytesToAddress(key[:common.AddressLength]), Key: common.BytesToHash(key[common.AddressLength:])}] = common.Hash{}
		},
	}
	err := r.preload(ctx, start, number, ch.Query{
		Body: blockStartSlotsQuery,
		Result: proto.Results{
			{Name: "address", Data: address},
			{Name: "slot", Data: &slot},
			{Name: "prior_block", Data: &priorBlock},
			{Name: "value", Data: &value},
		},
		OnResult: func(context.Context, proto.Block) error {
			for i := range priorBlock {
				key := archive.Slot{Address: common.BytesToAddress(address.Row(i)), Key: slot[i]}
				if priorBlock[i] != 0 {
					slots[key] = value[i]
				} else {
					var identity [common.AddressLength + common.HashLength]byte
					copy(identity[:], key.Address[:])
					copy(identity[common.AddressLength:], key.Key[:])
					misses.add(identity[:], start == r.chainFirst)
				}
			}
			return nil
		},
	}, misses)
	if err != nil {
		return fmt.Errorf("read the slots archived block %d executed against: %w", number, err)
	}
	return nil
}

// readCodes adds the archived bytecode of the preloaded accounts to state.Code.
func (r *Reader) readCodes(ctx context.Context, state *archive.State) error {
	var hashes proto.ColFixedStr32
	seen := make(map[common.Hash]bool, len(state.Accounts))
	for _, account := range state.Accounts {
		if account.CodeHash != gigatypes.EmptyCodeHash && !seen[account.CodeHash] {
			seen[account.CodeHash] = true
			hashes.Append(account.CodeHash)
		}
	}
	if len(hashes) == 0 {
		return nil
	}
	var (
		codeHash proto.ColFixedStr32
		code     proto.ColStr
	)
	err := r.client.Do(ctx, ch.Query{
		Body:          codesQuery,
		ExternalTable: "requested",
		ExternalData:  proto.Input{{Name: "hash", Data: &hashes}},
		Result:        proto.Results{{Name: "code_hash", Data: &codeHash}, {Name: "code", Data: &code}},
		OnResult: func(context.Context, proto.Block) error {
			for i := range codeHash {
				// The column reuses its buffer for the next block of rows.
				state.Code[codeHash[i]] = append([]byte{}, code.RowBytes(i)...)
			}
			return nil
		},
	})
	if err != nil {
		return fmt.Errorf("read the code of %d archived accounts: %w", len(hashes), err)
	}
	return nil
}
