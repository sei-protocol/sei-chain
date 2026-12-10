package chstore

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"sync/atomic"
	"time"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/proto"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/clickhouse"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
)

const (
	// readerConns is how many lookups a reader runs at once. Further lookups wait for one to end.
	readerConns = 8
	// lookupTimeout bounds one lookup, its wait for a connection included.
	lookupTimeout = 2 * time.Second
)

// transactionByHashQuery returns the earliest transaction with hash {hash} that transaction_hash_locator
// places at or below block {head}, the archive's newest committed block. The rows above that block belong to
// a batch not yet committed.
const transactionByHashQuery = `SELECT block_number, transaction_index, sender, transaction_payload
FROM ` + tableTxs + `
WHERE (block_number, transaction_index) IN (
        SELECT block_number, transaction_index FROM ` + tableTxLocator + ` WHERE hash_prefix = {prefix:UInt64})
  AND transaction_hash = unhex({hash:String})
  AND block_number <= {head:UInt64}
ORDER BY block_number, transaction_index
LIMIT 1`

// blockHeaderQuery returns the hash, unix time and base fee of block {number}.
const blockHeaderQuery = `SELECT block_hash, toUnixTimestamp(block_time) AS time, base_fee_per_gas
FROM ` + tableBlocks + `
WHERE block_number = {number:UInt64}
LIMIT 1`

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

// Reader reads the blocks the archive has committed. It is safe for concurrent use.
type Reader struct {
	client *clickhouse.Client
	// chainFirst is the chain's first block.
	chainFirst uint64
	// head is the newest block the archive has committed, as SetHead last recorded it.
	head atomic.Uint64
	// first is the archive's first block, or 0 until a read finds the archive's start.
	first atomic.Uint64
}

var _ archive.ArchivalReader = (*Reader)(nil)

// OpenReader returns a reader of the archive in cfg of a chain whose first block is chainFirst, which connects
// when a read needs it. It reads no block until SetHead records one.
func OpenReader(cfg clickhouse.Config, chainFirst uint64) (*Reader, error) {
	client, err := clickhouse.Open(cfg, clickhouse.Options{Name: "sei-archive-reader", MaxConns: readerConns})
	if err != nil {
		return nil, err
	}
	return &Reader{client: client, chainFirst: chainFirst}, nil
}

// SetHead records block as the newest block the archive has committed. The reader reads no block above it.
func (r *Reader) SetHead(block uint64) { r.head.Store(block) }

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
		Body: transactionByHashQuery,
		Parameters: ch.Parameters(map[string]any{
			"prefix": binary.BigEndian.Uint64(hash[:8]),
			"hash":   hex.EncodeToString(hash[:]),
			"head":   r.head.Load(),
		}),
		Result: proto.Results{
			{Name: "block_number", Data: &number},
			{Name: "transaction_index", Data: &index},
			{Name: "sender", Data: sender},
			{Name: "transaction_payload", Data: &payload},
		},
		OnResult: func(context.Context, proto.Block) error {
			if tx == nil && number.Rows() > 0 {
				tx = &archive.Transaction{
					BlockNumber: abevm.EvmHeight(number[0]),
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
		blockTime proto.ColUInt32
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
				tx.BlockTime = uint64(blockTime[0])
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

// AccountAt returns addr's account after block, and the newest block the archive holds. It returns
// archive.ErrUnchanged or archive.ErrNotFound as archive.ArchivalReader's AccountAt does, and gives up after
// lookupTimeout.
func (r *Reader) AccountAt(ctx context.Context, addr common.Address, block abevm.EvmHeight) (gigatypes.Account, abevm.EvmHeight, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	changed, head, err := r.changeAt(ctx, accountChangeQuery, map[string]any{"address": hex.EncodeToString(addr[:])}, uint64(block))
	if err != nil {
		return gigatypes.Account{}, abevm.EvmHeight(head), err
	}
	if changed == 0 {
		return gigatypes.Account{CodeHash: gigatypes.EmptyCodeHash}, abevm.EvmHeight(head), nil
	}
	account, err := r.readAccount(ctx, addr, changed)
	return account, abevm.EvmHeight(head), err
}

// StorageAt returns the value at slot in addr's storage after block, and the newest block the archive holds.
// It fails as AccountAt does, and gives up after lookupTimeout.
func (r *Reader) StorageAt(ctx context.Context, addr common.Address, slot common.Hash, block abevm.EvmHeight) (common.Hash, abevm.EvmHeight, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	changed, head, err := r.changeAt(ctx, storageChangeQuery, map[string]any{
		"address": hex.EncodeToString(addr[:]),
		"slot":    hex.EncodeToString(slot[:]),
	}, uint64(block))
	if err != nil || changed == 0 {
		return common.Hash{}, abevm.EvmHeight(head), err
	}
	value, err := r.readStorage(ctx, addr, slot, changed)
	return value, abevm.EvmHeight(head), err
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
	head := r.head.Load()
	first, err := r.firstBlock(ctx)
	if err != nil {
		return 0, head, err
	}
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

// firstBlock returns the archive's first block, or 0 when it has recorded no start. It reads it from the
// archive until it finds one.
func (r *Reader) firstBlock(ctx context.Context) (uint64, error) {
	if first := r.first.Load(); first != 0 {
		return first, nil
	}
	row, err := r.uint64Row(ctx, firstBlockQuery, nil, "first")
	if err != nil {
		return 0, fmt.Errorf("read the archive's first block: %w", err)
	}
	r.first.Store(row[0])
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
