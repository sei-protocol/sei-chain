package evmonly

import (
	"cmp"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"sync"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	tutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var _ receiptdb.GigaReceiptStore = (*MemoryReceiptStore)(nil)

// MemoryReceiptStore is a process-local receipt store for unit tests. Runtime
// and load-test code uses the configured receipt backend instead.
type MemoryReceiptStore struct {
	mu sync.RWMutex

	latestVersion   tutils.AtomicSend[uint64]
	earliestVersion uint64
	blocks          map[uint64]map[common.Hash]receipthash.IndexedReceipt
	byTxHash        map[common.Hash]receipthash.IndexedReceipt
	blockStats      map[uint64]receipttypes.BlockStats
}

// NewMemoryReceiptStore returns an empty MemoryReceiptStore.
func NewMemoryReceiptStore() *MemoryReceiptStore {
	return &MemoryReceiptStore{
		latestVersion: tutils.NewAtomicSend[uint64](0),
		blocks:        make(map[uint64]map[common.Hash]receipthash.IndexedReceipt),
		byTxHash:      make(map[common.Hash]receipthash.IndexedReceipt),
		blockStats:    make(map[uint64]receipttypes.BlockStats),
	}
}

// Name returns the store name used by storage lifecycle logs.
func (*MemoryReceiptStore) Name() string {
	return "ReceiptDB"
}

// LatestVersion returns the greatest block height recorded by the store.
func (s *MemoryReceiptStore) LatestVersion() uint64 {
	return s.latestVersion.Load()
}

// Head observes the highest block whose receipts and stats are queryable.
func (s *MemoryReceiptStore) Head() tutils.AtomicRecv[uint64] {
	return s.latestVersion.Subscribe()
}

// EarliestVersion returns the current receipt retention floor.
func (s *MemoryReceiptStore) EarliestVersion() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.earliestVersion
}

// GetBlockTxHashes returns the retained block's transaction hashes in execution order, or None if absent.
func (s *MemoryReceiptStore) GetBlockTxHashes(blockNumber uint64) (tutils.Option[[]common.Hash], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if blockNumber < s.earliestVersion || blockNumber > s.latestVersion.Load() {
		return tutils.None[[]common.Hash](), nil
	}
	block, stored := s.blocks[blockNumber]
	if !stored {
		return tutils.None[[]common.Hash](), nil
	}
	return tutils.Some(executionOrder(block)), nil
}

// GetBlockReceipts returns the retained block's receipts in execution order, or None if absent.
func (s *MemoryReceiptStore) GetBlockReceipts(blockNumber uint64) (tutils.Option[[]receipthash.IndexedReceipt], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if blockNumber < s.earliestVersion || blockNumber > s.latestVersion.Load() {
		return tutils.None[[]receipthash.IndexedReceipt](), nil
	}
	block, stored := s.blocks[blockNumber]
	if !stored {
		return tutils.None[[]receipthash.IndexedReceipt](), nil
	}
	hashes := executionOrder(block)
	receipts := make([]receipthash.IndexedReceipt, len(hashes))
	for i, hash := range hashes {
		receipts[i] = block[hash]
	}
	return tutils.Some(receipts), nil
}

// executionOrder returns block's transaction hashes ordered by transaction index.
func executionOrder(block map[common.Hash]receipthash.IndexedReceipt) []common.Hash {
	hashes := make([]common.Hash, 0, len(block))
	for hash := range block {
		hashes = append(hashes, hash)
	}
	slices.SortFunc(hashes, func(a, b common.Hash) int {
		if order := cmp.Compare(block[a].TransactionIndex, block[b].TransactionIndex); order != 0 {
			return order
		}
		return a.Cmp(b)
	})
	return hashes
}

// SetLatestVersion advances the greatest block height recorded by the store.
func (s *MemoryReceiptStore) SetLatestVersion(version uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if version > s.latestVersion.Load() {
		s.latestVersion.Store(version)
	}
	return nil
}

// SetEarliestVersion advances the receipt retention floor.
func (s *MemoryReceiptStore) SetEarliestVersion(version uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if version > s.earliestVersion {
		s.earliestVersion = version
	}
	return nil
}

// GetReceipt returns the receipt of the transaction with txHash, or None if the store holds none or has pruned it.
func (s *MemoryReceiptStore) GetReceipt(
	ctx sdk.Context,
	txHash common.Hash,
) (tutils.Option[receipthash.IndexedReceipt], error) {
	if err := receiptContextError(ctx); err != nil {
		return tutils.None[receipthash.IndexedReceipt](), err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	receipt, ok := s.byTxHash[txHash]
	if !ok {
		return tutils.None[receipthash.IndexedReceipt](), nil
	}
	if receipt.BlockNumber < s.earliestVersion {
		return tutils.None[receipthash.IndexedReceipt](), nil
	}
	return tutils.Some(receipt), nil
}

// Flush returns immediately, since every write lands before SetReceipts() returns.
func (s *MemoryReceiptStore) Flush() error {
	return nil
}

// SetReceipts stores a block's receipts. It refuses a write for a block the store already holds, or one holding a
// transaction the store already holds, leaving the store unchanged.
func (s *MemoryReceiptStore) SetReceipts(
	ctx sdk.Context,
	blockNumber uint64,
	baseFee *big.Int,
	receipts []receipthash.HashableReceipt,
) error {
	if err := receiptContextError(ctx); err != nil {
		return err
	}
	if blockNumber == 0 {
		return errors.New("receipt block number must be at least 1")
	}
	indexed, err := receipthash.NewIndexedReceipts(blockNumber, receipts)
	if err != nil {
		return fmt.Errorf("index the receipts of block %d: %w", blockNumber, err)
	}
	if baseFee != nil {
		baseFee = new(big.Int).Set(baseFee)
	}
	stats := receiptmetrics.ComputeIndexedBlockStats(indexed, baseFee, receiptmetrics.DefaultRewardPercentiles)
	stats.BaseFee = baseFee
	if err := s.storeBlock(ctx, blockNumber, indexed, stats); err != nil {
		return err
	}

	receiptmetrics.RecordHashableReceiptsWritten(ctx.Context(), receipts)
	return nil
}

// GetBlockStats returns the aggregate stats recorded for blockNumber when its receipts were set.
func (s *MemoryReceiptStore) GetBlockStats(_ sdk.Context, blockNumber uint64) (receipttypes.BlockStats, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if blockNumber < s.earliestVersion {
		return receipttypes.BlockStats{}, receiptdb.ErrNotFound
	}
	stats, ok := s.blockStats[blockNumber]
	if !ok {
		return receipttypes.BlockStats{}, receiptdb.ErrBlockStatsNotSupported
	}
	return stats, nil
}

// storeBlock atomically installs a block's receipts and stats, and advances the store version to the block.
func (s *MemoryReceiptStore) storeBlock(
	ctx sdk.Context,
	blockNumber uint64,
	receipts []receipthash.IndexedReceipt,
	stats receipttypes.BlockStats,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := receiptContextError(ctx); err != nil {
		return err
	}
	if _, ok := s.blocks[blockNumber]; ok {
		return fmt.Errorf("receipt block %d was already written; a block's receipts must arrive in one "+
			"SetReceipts() call", blockNumber)
	}
	block := make(map[common.Hash]receipthash.IndexedReceipt, len(receipts))
	for _, receipt := range receipts {
		txHash := receipt.Receipt.TxHash()
		if _, ok := s.byTxHash[txHash]; ok {
			return fmt.Errorf("receipt block %d holds tx %s, which the store already holds",
				blockNumber, txHash)
		}
		if _, ok := block[txHash]; ok {
			return fmt.Errorf("receipt block %d holds tx %s twice", blockNumber, txHash)
		}
		block[txHash] = receipt
	}
	s.blocks[blockNumber] = block
	for txHash, receipt := range block {
		s.byTxHash[txHash] = receipt
	}
	s.blockStats[blockNumber] = stats
	if blockNumber > s.latestVersion.Load() {
		s.latestVersion.Store(blockNumber)
	}
	return nil
}

// FilterLogs returns the logs in [fromBlock, toBlock] matching crit, in block then transaction order, converted and
// matched as the disk-backed stores convert and match them: BlockHash is zero and Index is the log's position in its
// block.
func (s *MemoryReceiptStore) FilterLogs(
	ctx sdk.Context,
	fromBlock, toBlock uint64,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	if err := receiptContextError(ctx); err != nil {
		return nil, err
	}
	if fromBlock > toBlock {
		return nil, fmt.Errorf("fromBlock (%d) > toBlock (%d)", fromBlock, toBlock)
	}
	var logs []*ethtypes.Log
	retained := s.retainedReceiptsFrom(fromBlock)
	for i := range retained {
		if retained[i].BlockNumber > toBlock {
			break
		}
		for _, lg := range receipthash.ConvertToEthLogs(&retained[i]) {
			if !logfilter.MatchLogForQuery(ctx.Context(), lg, crit) {
				continue
			}
			if err := budget.Reserve(lg); err != nil {
				return nil, err
			}
			logs = append(logs, lg)
		}
	}
	return logs, nil
}

// retainedReceiptsFrom returns a snapshot of the retained receipts at or above startBlock, in block then
// transaction order.
func (s *MemoryReceiptStore) retainedReceiptsFrom(startBlock uint64) []receipthash.IndexedReceipt {
	s.mu.RLock()
	defer s.mu.RUnlock()
	startBlock = max(startBlock, s.earliestVersion)
	var receipts []receipthash.IndexedReceipt
	for blockNumber, blockReceipts := range s.blocks {
		if blockNumber < startBlock {
			continue
		}
		for _, stored := range blockReceipts {
			receipts = append(receipts, stored)
		}
	}
	sort.Slice(receipts, func(i, j int) bool {
		if receipts[i].BlockNumber != receipts[j].BlockNumber {
			return receipts[i].BlockNumber < receipts[j].BlockNumber
		}
		return receipts[i].TransactionIndex < receipts[j].TransactionIndex
	})
	return receipts
}

// Close closes the receipt store.
func (*MemoryReceiptStore) Close() error {
	return nil
}

// ExternalPruning reports that retention is controlled by the shared collector.
func (*MemoryReceiptStore) ExternalPruning() bool {
	return true
}

// PruneHistory removes receipts strictly below blockNumber.
func (s *MemoryReceiptStore) PruneHistory(blockNumber uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if latest := s.latestVersion.Load(); latest == 0 || blockNumber > latest {
		return nil
	}
	for height, blockReceipts := range s.blocks {
		if height >= blockNumber {
			continue
		}
		for txHash := range blockReceipts {
			delete(s.byTxHash, txHash)
		}
		delete(s.blocks, height)
		delete(s.blockStats, height)
	}
	s.earliestVersion = max(s.earliestVersion, blockNumber)
	return nil
}

// PruneSnapshots is a no-op because receipts have no snapshots.
func (*MemoryReceiptStore) PruneSnapshots(uint64) error {
	return nil
}

// GetRollbackFloor returns the earliest block a rollback may target.
func (s *MemoryReceiptStore) GetRollbackFloor(rollbackWindow uint64) uint64 {
	head, err := s.GetLatestBlock()
	if err != nil || head <= rollbackWindow {
		return 0
	}
	return head - rollbackWindow
}

// GetLatestBlock returns the greatest block height recorded by the store.
func (s *MemoryReceiptStore) GetLatestBlock() (uint64, error) {
	return s.LatestVersion(), nil
}

func receiptContextError(ctx sdk.Context) error {
	if ctx.Context() == nil {
		return nil
	}
	return ctx.Context().Err()
}
