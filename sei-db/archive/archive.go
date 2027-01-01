// Package archive defines the history archive a Giga node writes its executed blocks to and reads them
// back from, and the block types an archive stores.
package archive

import (
	"context"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"

	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
)

// ArchivalStore is a history archive of executed blocks.
type ArchivalStore interface {
	// ArchiveBlock stores block, which must follow the block given before it, or LatestBlock when it
	// is the first; any other block is refused with an error. A block it returns an error for is not
	// stored. It keeps no reference to block or anything block refers to after it returns.
	ArchiveBlock(ctx context.Context, block *ExecutedBlock) error
	// LatestBlock returns the newest block the store holds, or the block before its first when it holds
	// none.
	LatestBlock() uint64
	// Close stores the blocks the store still holds and releases it.
	Close() error
}

var (
	// ErrNotFound reports that an archive does not hold what was read.
	ErrNotFound = errors.New("not found in the archive")
	// ErrUnchanged reports that no block an archive holds changed the state read, in an archive that starts after
	// the chain's first block.
	ErrUnchanged = errors.New("unchanged in the archive")
)

// ArchivalReader reads the blocks a history archive has committed. It is safe for concurrent use.
type ArchivalReader interface {
	// TransactionByHash returns the transaction found by hash, or ErrNotFound when the archive has
	// committed none. A hash found at several locations resolves to the earliest.
	TransactionByHash(ctx context.Context, hash common.Hash) (*Transaction, error)
	// ReceiptByHash returns the transaction found by hash with its receipt, which holds its logs, its block
	// number and hash and its index in the block, or ErrNotFound when the archive has committed none. A hash
	// found at several locations resolves to the earliest.
	ReceiptByHash(ctx context.Context, hash common.Hash) (*Tx, error)
	// BlockReceipts returns the transactions of the block numbered number with their receipts, as ReceiptByHash
	// returns them, in the block's order, or ErrNotFound when the archive has committed no such block.
	BlockReceipts(ctx context.Context, number uint64) ([]*Tx, error)
	// BlockByNumber returns the block numbered number, or ErrNotFound when the archive has committed none.
	BlockByNumber(ctx context.Context, number uint64) (*Block, error)
	// BlockByHash returns the block found by hash, or ErrNotFound when the archive has committed none.
	BlockByHash(ctx context.Context, hash common.Hash) (*Block, error)
	// BlockHeader returns the block numbered number without its transactions, or ErrNotFound when the archive
	// has committed none.
	BlockHeader(ctx context.Context, number uint64) (*Block, error)
	// BlockBloom returns the union of a committed block's log blooms.
	BlockBloom(ctx context.Context, number uint64) (ethtypes.Bloom, error)
	// BlockStatsRange returns committed blocks in [from, to] with the requested gas-weighted rewards.
	BlockStatsRange(ctx context.Context, from, to uint64, percentiles []float64) (map[uint64]receipttypes.BlockStats, error)
	// AccountAt returns addr's account after block, and the newest block the archive holds. It returns
	// ErrUnchanged when the archive starts after the chain's first block and no block it holds changed the
	// account, which then holds after block what it holds after the newest one. It returns ErrNotFound when the
	// archive does not hold block or the account's state after it.
	AccountAt(ctx context.Context, addr common.Address, block uint64) (gigatypes.Account, uint64, error)
	// StorageAt returns the value at slot in addr's storage after block, the zero hash for a cleared slot, and
	// the newest block the archive holds. It fails as AccountAt does.
	StorageAt(ctx context.Context, addr common.Address, slot common.Hash, block uint64) (common.Hash, uint64, error)
	// Code returns the bytecode whose hash is codeHash, or ErrNotFound when the archive holds none.
	Code(ctx context.Context, codeHash common.Hash) ([]byte, error)
	// BlockStart returns a partial snapshot before block number for keys the block touches.
	// Missing entries require point lookups. The caller owns the returned maps.
	// It returns ErrNotFound for a block outside the committed range.
	BlockStart(ctx context.Context, number uint64) (*State, error)
	// FirstBlock returns the archive's recorded start.
	FirstBlock() uint64
	// LatestBlock returns the newest block the archive has committed. FilterLogs reads no block above it.
	LatestBlock() uint64
	// FilterLogs calls yield with each log the archive holds in blocks fromBlock through toBlock, inclusive, in
	// block and log order, that crit matches under go-ethereum's filter rules, including its strict topic count: a
	// log with fewer topics than crit has positions never matches. It stops and returns the error yield returns.
	FilterLogs(ctx context.Context, fromBlock, toBlock uint64, crit filters.FilterCriteria, yield func(*ethtypes.Log) error) error
	// Close releases the reader.
	Close() error
}

// Slot names a slot of an account's storage.
type Slot struct {
	Address common.Address
	Key     common.Hash
}

// State is part of the EVM state after a block.
type State struct {
	Accounts map[common.Address]gigatypes.Account
	// Slots holds the zero hash for a cleared slot.
	Slots map[Slot]common.Hash
	// Code holds the bytecode of the accounts in Accounts that have code, by code hash.
	Code map[common.Hash][]byte
}

// Transaction is a transaction an archive has committed, with its position in the chain.
type Transaction struct {
	Tx     *ethtypes.Transaction
	Sender common.Address
	// Index is the transaction's position in its block.
	Index       uint32
	BlockNumber uint64
	BlockHash   common.Hash
	// BlockUnixNano is the block's unix time in nanoseconds.
	BlockUnixNano uint64
	BaseFee       *big.Int
}

// Block is a block an archive has committed.
type Block struct {
	Number     uint64
	Hash       common.Hash
	ParentHash common.Hash
	// UnixNano is the block's unix time in nanoseconds.
	UnixNano uint64
	GasUsed  uint64
	GasLimit uint64
	BaseFee  *big.Int
	// ScheduledBaseFees holds the base fees set for the blocks after this one, in height order, starting with the
	// next block. It is empty for a block whose state records none.
	ScheduledBaseFees []*big.Int
	// Txs holds the canonical encoding of each of the block's transactions, in the block's order.
	Txs [][]byte
}

// ExecutedBlock is a block and the result of executing it, as an archive stores it.
type ExecutedBlock struct {
	Number     uint64
	Hash       common.Hash
	ParentHash common.Hash
	UnixNano   uint64
	GasLimit   uint64
	GasUsed    uint64
	BaseFee    *big.Int
	Txs        []Tx
	Changes    gigatypes.StateChangeSet
}

// Tx is a transaction of an ExecutedBlock with its receipt, which holds its hash and any contract
// it created.
type Tx struct {
	Tx      *ethtypes.Transaction
	Sender  common.Address
	Receipt *ethtypes.Receipt
}
