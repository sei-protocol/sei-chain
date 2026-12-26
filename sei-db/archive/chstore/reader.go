package chstore

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/proto"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/holiman/uint256"
	"golang.org/x/sync/errgroup"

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

const feeHeadersQuery = `SELECT block_number, gas_used, base_fee_per_gas, transaction_count
FROM ` + tableBlocks + `
WHERE block_number BETWEEN {from:UInt64} AND {to:UInt64}`

const feeRewardsQuery = `SELECT block_number, gas_used, effective_gas_price
FROM ` + tableTxs + `
WHERE block_number BETWEEN {from:UInt64} AND {to:UInt64}
ORDER BY block_number, transaction_index`

// firstBlockQuery returns the first committed start, including the empty archive marker.
const firstBlockQuery = `SELECT start_block FROM ` + tableCommits + `
WHERE committed ORDER BY end_block LIMIT 1`

// codeQuery returns the bytecode whose hash is {hash}.
const codeQuery = `SELECT code FROM ` + tableCode + ` WHERE code_hash = unhex({hash:String}) LIMIT 1`

// Forward reads stop at the committed head even when the next batch is partly visible.
const accountChangeQuery = `WITH
    BLAKE3(unhex({address:String})) AS key,
    reinterpretAsUInt64(reverse(substring(key, 1, 8))) AS key_hi,
    reinterpretAsUInt64(reverse(substring(key, 9, 8))) AS key_lo
SELECT block_number FROM ` + tableAccountHistory + `
    WHERE k_hi = key_hi AND k_lo = key_lo AND block_number > {block:UInt64} AND block_number <= {head:UInt64}
    ORDER BY block_number LIMIT 1`

const storageChangeQuery = `WITH
    BLAKE3(concat(unhex({address:String}), unhex({slot:String}))) AS key,
    reinterpretAsUInt64(reverse(substring(key, 1, 8))) AS key_hi,
    reinterpretAsUInt64(reverse(substring(key, 9, 8))) AS key_lo
SELECT block_number FROM ` + tableStorageHistory + `
    WHERE k_hi = key_hi AND k_lo = key_lo AND block_number > {block:UInt64} AND block_number <= {head:UInt64}
    ORDER BY block_number LIMIT 1`

// accountQuery returns the state of account {address} before block {block}.
const accountQuery = `SELECT nonce, balance, code_hash
FROM ` + tableAccountUndo + `
WHERE block_number = {block:UInt64} AND address = unhex({address:String})
LIMIT 1`

// storageQuery returns the value of slot {slot} of account {address} before block {block}.
const storageQuery = `SELECT value
FROM ` + tableStorageUndo + `
WHERE block_number = {block:UInt64} AND address = unhex({address:String}) AND slot = unhex({slot:String})
LIMIT 1`

const blockStartAccountsQuery = `SELECT address, nonce, balance, code_hash FROM ` + tableAccountUndo + `
WHERE block_number = {number:UInt64}`

const blockStartSlotsQuery = `SELECT address, slot, value FROM ` + tableStorageUndo + `
WHERE block_number = {number:UInt64}`

// codesQuery returns one copy of each requested bytecode.
const codesQuery = `SELECT code_hash, code
FROM ` + tableCode + `
WHERE code_hash IN (SELECT hash FROM requested)
LIMIT 1 BY code_hash`

// Reader reads the blocks the archive has committed. It is safe for concurrent use.
type Reader struct {
	client   *clickhouse.Client
	first    uint64
	latest   func() uint64
	exporter *Exporter
	// A slot qualifies for a short first search after two nearby hits.
	nearby *lru.Cache[archive.Slot, bool]
}

var _ archive.ArchivalReader = (*Reader)(nil)

// OpenReader opens a reader that can also resolve undo records awaiting export.
func (e *Exporter) OpenReader(ctx context.Context) (*Reader, error) {
	r, err := OpenReader(ctx, e.writer.cfg, e.LatestBlock)
	if err != nil {
		return nil, err
	}
	r.exporter = e
	return r, nil
}

// OpenReader opens an initialized archive. latest reports its newest committed block.
func OpenReader(ctx context.Context, cfg clickhouse.Config, latest func() uint64) (*Reader, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	r, err := newReader(cfg, latest)
	if err != nil {
		return nil, err
	}
	var start proto.ColUInt64
	err = r.client.Do(ctx, ch.Query{
		Body:   firstBlockQuery,
		Result: proto.Results{{Name: "start_block", Data: &start}},
		OnResult: func(context.Context, proto.Block) error {
			if len(start) > 0 {
				r.first = start[0]
			}
			return nil
		},
	})
	if err != nil {
		r.client.Close()
		return nil, fmt.Errorf("read the archive's first block: %w", err)
	}
	if r.first == 0 {
		r.client.Close()
		return nil, errors.New("archive has no recorded start")
	}
	return r, nil
}

func newReader(cfg clickhouse.Config, latest func() uint64) (*Reader, error) {
	nearby, err := lru.New[archive.Slot, bool](4096)
	if err != nil {
		return nil, err
	}
	client, err := clickhouse.Open(cfg, clickhouse.Options{
		Name:     "sei-archive-reader",
		MaxConns: readerConns,
		// A truncated undo lookup can make a changed key look unchanged and return live state.
		Settings: []ch.Setting{
			{Key: "timeout_overflow_mode", Value: "throw", Important: true},
			{Key: "read_overflow_mode", Value: "throw", Important: true},
			{Key: "result_overflow_mode", Value: "throw", Important: true},
		},
	})
	if err != nil {
		return nil, err
	}
	return &Reader{client: client, latest: latest, nearby: nearby}, nil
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

// BlockStatsRange returns committed blocks in [from, to] with the requested gas-weighted rewards.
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
		baseFee     proto.ColUInt256
		count       proto.ColUInt32
		txs         uint64
	)
	err := r.client.Do(ctx, ch.Query{
		Body:       feeHeadersQuery,
		Parameters: params,
		Result: proto.Results{
			{Name: "block_number", Data: &number},
			{Name: "gas_used", Data: &gas},
			{Name: "base_fee_per_gas", Data: &baseFee},
			{Name: "transaction_count", Data: &count},
		},
		OnResult: func(context.Context, proto.Block) error {
			for i, n := range number {
				rows[n] = receipttypes.BlockStats{TotalGasUsed: gas[i], BaseFee: bigFromU256(baseFee[i]), TxCount: count[i]}
				txs += uint64(count[i])
			}
			return nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("read fee headers: %w", err)
	}
	if len(percentiles) > 0 && txs > 0 {
		if err := r.readRewards(ctx, params, rows, percentiles, txs); err != nil {
			return nil, fmt.Errorf("read fee rewards: %w", err)
		}
	}
	return rows, nil
}

// readRewards fills the reward percentiles of rows, keeping only one block's transactions in memory.
func (r *Reader) readRewards(ctx context.Context, params []proto.Parameter, rows map[uint64]receipttypes.BlockStats, percentiles []float64, expected uint64) error {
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
		rewards := builder.Stats(percentiles)
		if rewards.TxCount != stats.TxCount {
			return fmt.Errorf("archived block %d lists %d transactions but holds %d", current, stats.TxCount, rewards.TxCount)
		}
		stats.RewardGasUsed = rewards.RewardGasUsed
		stats.RewardPercentiles = rewards.RewardPercentiles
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
				builder.Add(gas[i], receiptmetrics.PriorityFee(bigFromU256(price[i]), rows[n].BaseFee))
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

// AccountAt returns the prior account from its first change in (block, through].
func (r *Reader) AccountAt(ctx context.Context, addr common.Address, block, through uint64) (gigatypes.Account, error) {
	return readUndo(ctx, r, block, through, func(ctx context.Context, head uint64) (gigatypes.Account, error) {
		changed, err := r.nextChange(ctx, accountChangeQuery, map[string]any{"address": hex.EncodeToString(addr[:])}, block, head)
		if err != nil {
			return gigatypes.Account{}, err
		}
		return r.readAccount(ctx, addr, changed)
	}, func(b pendingBlock) (gigatypes.Account, bool) { return b.account(addr) })
}

// StorageAt returns the prior slot value from its first change in (block, through].
func (r *Reader) StorageAt(ctx context.Context, addr common.Address, slot common.Hash, block, through uint64) (common.Hash, error) {
	return readUndo(ctx, r, block, through, func(ctx context.Context, head uint64) (common.Hash, error) {
		changed, err := r.nextStorageChange(ctx, archive.Slot{Address: addr, Key: slot}, block, head)
		if err != nil {
			return common.Hash{}, err
		}
		return r.readStorage(ctx, addr, slot, changed)
	}, func(b pendingBlock) (common.Hash, bool) { return b.storage(addr, slot) })
}

const nearbyBlocks = 256

// nextStorageChange returns the first change in (block, head] or archive.ErrUnchanged.
func (r *Reader) nextStorageChange(ctx context.Context, slot archive.Slot, block, head uint64) (uint64, error) {
	params := map[string]any{"address": hex.EncodeToString(slot.Address[:]), "slot": hex.EncodeToString(slot.Key[:])}
	if head-block <= nearbyBlocks {
		return r.nextChange(ctx, storageChangeQuery, params, block, head)
	}
	end := block + nearbyBlocks
	hot, seen := r.nearby.Get(slot)
	if hot {
		// Height statistics skip distant parts. A Bloom filter rarely excludes
		// a granule for a frequently changed slot.
		changed, err := r.nextChange(ctx, storageChangeQuery+" SETTINGS use_skip_indexes = 0", params, block, end)
		if !errors.Is(err, archive.ErrUnchanged) {
			return changed, err
		}
		// A hint affects only the search order. Finish the same snapshot.
		r.nearby.Remove(slot)
		return r.nextChange(ctx, storageChangeQuery, params, end, head)
	}
	changed, err := r.nextChange(ctx, storageChangeQuery, params, block, head)
	if err == nil && changed <= end {
		r.nearby.Add(slot, seen)
	} else if seen {
		r.nearby.Remove(slot)
	}
	return changed, err
}

// nextChange returns the earliest matching height in (block, head].
func (r *Reader) nextChange(ctx context.Context, query string, params map[string]any, block, head uint64) (uint64, error) {
	params["block"], params["head"] = block, head
	var heights proto.ColUInt64
	var changed uint64
	err := r.client.Do(ctx, ch.Query{
		Body:       query,
		Parameters: ch.Parameters(params),
		Result:     proto.Results{{Name: "block_number", Data: &heights}},
		OnResult: func(context.Context, proto.Block) error {
			if len(heights) > 0 {
				changed = heights[0]
			}
			return nil
		},
	})
	if err != nil {
		return 0, fmt.Errorf("read changes after block %d through %d: %w", block, head, err)
	}
	if changed == 0 {
		return 0, archive.ErrUnchanged
	}
	return changed, nil
}

// readAccount returns addr's state before block, which block must have changed.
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
		return gigatypes.Account{}, fmt.Errorf("read account %s before block %d from the archive: %w", addr, block, err)
	}
	if !found {
		// The change was of another account with the same key.
		return gigatypes.Account{}, fmt.Errorf("the archive lists a change of account %s in block %d but holds none", addr, block)
	}
	return account, nil
}

// readStorage returns the value of slot in addr's storage before block, which block must have changed.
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
		return common.Hash{}, fmt.Errorf("read slot %s of %s before block %d from the archive: %w", slot, addr, block, err)
	}
	if !found {
		// The change was of another slot with the same key.
		return common.Hash{}, fmt.Errorf("the archive lists a change of slot %s of %s in block %d but holds none", slot, addr, block)
	}
	return value, nil
}

// Code returns the bytecode whose hash is codeHash, or archive.ErrNotFound when the archive holds none. It
// gives up after lookupTimeout.
func (r *Reader) Code(ctx context.Context, codeHash common.Hash, through uint64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	if through > r.LatestBlock() {
		code, _, err := pendingValue(ctx, r.exporter, through, func(b pendingBlock) ([]byte, bool) {
			return b.code(codeHash)
		})
		if !errors.Is(err, archive.ErrUnchanged) {
			return code, err
		}
	}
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
	var group errgroup.Group
	group.Go(func() error {
		if err := r.readBlockStartAccounts(ctx, number, state.Accounts); err != nil {
			return err
		}
		return r.readCodes(ctx, state)
	})
	group.Go(func() error { return r.readBlockStartSlots(ctx, number, state.Slots) })
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return state, nil
}

func (r *Reader) readBlockStartAccounts(ctx context.Context, number uint64, accounts map[common.Address]gigatypes.Account) error {
	address := fixedString(20)
	var nonce proto.ColUInt64
	var balance proto.ColUInt256
	var codeHash proto.ColFixedStr32
	err := r.client.Do(ctx, ch.Query{
		Body:       blockStartAccountsQuery,
		Parameters: ch.Parameters(map[string]any{"number": number}),
		Result: proto.Results{
			{Name: "address", Data: address},
			{Name: "nonce", Data: &nonce},
			{Name: "balance", Data: &balance},
			{Name: "code_hash", Data: &codeHash},
		},
		OnResult: func(context.Context, proto.Block) error {
			for i := range nonce {
				accounts[common.BytesToAddress(address.Row(i))] = gigatypes.Account{
					Balance: hashFromU256(balance[i]), Nonce: nonce[i], CodeHash: codeHash[i],
				}
			}
			return nil
		},
	})
	if err != nil {
		return fmt.Errorf("read the accounts archived block %d executed against: %w", number, err)
	}
	return nil
}

func (r *Reader) readBlockStartSlots(ctx context.Context, number uint64, slots map[archive.Slot]common.Hash) error {
	address := fixedString(20)
	var slot, value proto.ColFixedStr32
	err := r.client.Do(ctx, ch.Query{
		Body:       blockStartSlotsQuery,
		Parameters: ch.Parameters(map[string]any{"number": number}),
		Result: proto.Results{
			{Name: "address", Data: address},
			{Name: "slot", Data: &slot},
			{Name: "value", Data: &value},
		},
		OnResult: func(context.Context, proto.Block) error {
			for i := range slot {
				key := archive.Slot{Address: common.BytesToAddress(address.Row(i)), Key: slot[i]}
				slots[key] = value[i]
			}
			return nil
		},
	})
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
