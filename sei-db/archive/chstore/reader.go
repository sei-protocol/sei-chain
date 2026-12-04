package chstore

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/big"
	"time"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/proto"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/clickhouse"
)

const (
	// readerConns is how many lookups a reader runs at once. Further lookups wait for one to end.
	readerConns = 8
	// lookupTimeout bounds one lookup, its wait for a connection included.
	lookupTimeout = 2 * time.Second
)

// transactionByHashQuery returns the earliest transaction with hash {hash} that transaction_hash_locator
// places at or below the archive's newest committed block. The rows above that block belong to a batch
// interrupted before its commit.
const transactionByHashQuery = `SELECT block_number, transaction_index, sender, transaction_payload
FROM ` + tableTxs + `
WHERE (block_number, transaction_index) IN (
        SELECT block_number, transaction_index FROM ` + tableTxLocator + ` WHERE hash_prefix = {prefix:UInt64})
  AND transaction_hash = unhex({hash:String})
  AND block_number <= (SELECT end_block FROM ` + tableCommits + ` WHERE committed ORDER BY end_block DESC LIMIT 1)
ORDER BY block_number, transaction_index
LIMIT 1`

// blockHeaderQuery returns the hash, unix time and base fee of block {number}.
const blockHeaderQuery = `SELECT block_hash, toUnixTimestamp(block_time) AS time, base_fee_per_gas
FROM ` + tableBlocks + `
WHERE block_number = {number:UInt64}
LIMIT 1`

// Reader reads the blocks the archive has committed. It is safe for concurrent use.
type Reader struct {
	client *clickhouse.Client
}

var _ archive.ArchivalReader = (*Reader)(nil)

// OpenReader returns a reader of the archive in cfg, which connects when a read needs it.
func OpenReader(cfg clickhouse.Config) (*Reader, error) {
	client, err := clickhouse.Open(cfg, clickhouse.Options{Name: "sei-archive-reader", MaxConns: readerConns})
	if err != nil {
		return nil, err
	}
	return &Reader{client: client}, nil
}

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
