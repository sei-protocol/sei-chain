package evmonly

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	tutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

var _ receiptdb.GigaReceiptStore = (*MemoryReceiptStore)(nil)

type memoryReceiptEntry struct {
	blockNumber abevm.EvmHeight
	receipt     *evmtypes.Receipt
}

type memoryReceiptBlock struct {
	receipts map[common.Hash]*evmtypes.Receipt
	metadata receiptdb.BlockMetadata
}

// MemoryReceiptStore is a process-local receipt store for unit tests. Runtime
// and load-test code uses the configured receipt backend instead.
type MemoryReceiptStore struct {
	mu sync.RWMutex

	latestVersion   tutils.AtomicSend[abevm.EvmHeight]
	earliestVersion abevm.EvmHeight
	blocks          map[abevm.EvmHeight]*memoryReceiptBlock
	byTxHash        map[common.Hash]memoryReceiptEntry
	blockStats      map[abevm.EvmHeight]receipttypes.BlockStats
	blockHeights    map[common.Hash]abevm.EvmHeight
}

// NewMemoryReceiptStore returns an empty MemoryReceiptStore.
func NewMemoryReceiptStore() *MemoryReceiptStore {
	return &MemoryReceiptStore{
		latestVersion: tutils.NewAtomicSend[abevm.EvmHeight](0),
		blocks:        make(map[abevm.EvmHeight]*memoryReceiptBlock),
		byTxHash:      make(map[common.Hash]memoryReceiptEntry),
		blockStats:    make(map[abevm.EvmHeight]receipttypes.BlockStats),
		blockHeights:  make(map[common.Hash]abevm.EvmHeight),
	}
}

// Name returns the store name used by storage lifecycle logs.
func (*MemoryReceiptStore) Name() string {
	return "ReceiptDB"
}

// LatestVersion returns the greatest block height recorded by the store.
func (s *MemoryReceiptStore) LatestVersion() abevm.EvmHeight {
	return s.latestVersion.Load()
}

// Head observes the highest block whose receipts and stats are queryable.
func (s *MemoryReceiptStore) Head() tutils.AtomicRecv[abevm.EvmHeight] {
	return s.latestVersion.Subscribe()
}

// EarliestVersion returns the current receipt retention floor.
func (s *MemoryReceiptStore) EarliestVersion() abevm.EvmHeight {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.earliestVersion
}

// GetBlockTxHashes returns the retained block's transaction hashes in execution order, or None if absent.
func (s *MemoryReceiptStore) GetBlockTxHashes(evmHeight abevm.EvmHeight) (tutils.Option[[]common.Hash], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if evmHeight < s.earliestVersion || evmHeight > s.latestVersion.Load() {
		return tutils.None[[]common.Hash](), nil
	}
	blockNumber := evmHeight
	block, stored := s.blocks[blockNumber]
	if !stored {
		return tutils.None[[]common.Hash](), nil
	}
	return tutils.Some(executionOrder(block.receipts)), nil
}

// GetBlockReceipts returns copies of the retained block's receipts in execution order, or None if absent.
func (s *MemoryReceiptStore) GetBlockReceipts(height abevm.EvmHeight) (tutils.Option[[]receipttypes.ReceiptRecord], error) {
	blockNumber := height
	s.mu.RLock()
	defer s.mu.RUnlock()
	latest := s.LatestVersion()
	belowFloor := s.earliestVersion > 0 && blockNumber < s.earliestVersion
	aboveHead := blockNumber > latest
	if belowFloor || aboveHead {
		return tutils.None[[]receipttypes.ReceiptRecord](), nil
	}
	block, stored := s.blocks[blockNumber]
	if !stored {
		return tutils.None[[]receipttypes.ReceiptRecord](), nil
	}
	hashes := executionOrder(block.receipts)
	records := make([]receipttypes.ReceiptRecord, len(hashes))
	for i, hash := range hashes {
		records[i] = receipttypes.ReceiptRecord{TxHash: hash, Receipt: cloneStoredReceipt(block.receipts[hash])}
	}
	return tutils.Some(records), nil
}

// executionOrder returns block's transaction hashes ordered by transaction index.
func executionOrder(block map[common.Hash]*evmtypes.Receipt) []common.Hash {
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
func (s *MemoryReceiptStore) SetLatestVersion(version int64) error {
	if version < 0 {
		return fmt.Errorf("receipt version must not be negative: %d", version)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if abevm.EvmHeight(version) > s.LatestVersion() {
		s.latestVersion.Store(abevm.EvmHeight(version))
	}
	return nil
}

// SetEarliestVersion advances the receipt retention floor.
func (s *MemoryReceiptStore) SetEarliestVersion(version int64) error {
	if version < 0 {
		return fmt.Errorf("receipt version must not be negative: %d", version)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if abevm.EvmHeight(version) > s.earliestVersion {
		s.earliestVersion = abevm.EvmHeight(version)
	}
	return nil
}

// GetReceipt returns a caller-owned copy of the receipt for txHash.
func (s *MemoryReceiptStore) GetReceipt(ctx context.Context, txHash common.Hash) (*evmtypes.Receipt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.byTxHash[txHash]
	if !ok {
		return nil, receiptdb.ErrNotFound
	}
	if s.earliestVersion > 0 && entry.blockNumber < s.earliestVersion {
		return nil, receiptdb.ErrNotFound
	}
	return cloneStoredReceipt(entry.receipt), nil
}

// Flush returns immediately, since every write lands before SetBlock() returns.
func (s *MemoryReceiptStore) Flush() error {
	return nil
}

// SetBlock stores metadata and caller-owned copies of one block's receipt records.
func (s *MemoryReceiptStore) SetBlock(ctx context.Context, block receiptdb.BlockMetadata, records []receipttypes.ReceiptRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := receiptdb.ValidateBlockReceipts(block, records); err != nil {
		return err
	}
	stored := make([]receipttypes.ReceiptRecord, len(records))
	receipts := make(map[common.Hash]*evmtypes.Receipt, len(records))
	for i, record := range records {
		record.Receipt = cloneStoredReceipt(record.Receipt)
		stored[i] = record
		receipts[record.TxHash] = record.Receipt
	}
	stats := receiptmetrics.ComputeBlockStats(stored, receiptmetrics.DefaultRewardPercentiles)
	stats.BaseFee = block.BaseFee.ToBig()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, exists := s.blocks[block.Height]; exists {
		return fmt.Errorf("receipt block %d was already written; a block's receipts must arrive in one SetBlock() call", block.Height)
	}
	s.blocks[block.Height] = &memoryReceiptBlock{receipts: receipts, metadata: block}
	s.blockStats[block.Height] = stats
	s.blockHeights[block.Hash] = block.Height
	for _, record := range stored {
		s.byTxHash[record.TxHash] = memoryReceiptEntry{blockNumber: block.Height, receipt: record.Receipt}
	}
	if block.Height > s.LatestVersion() {
		s.latestVersion.Store(block.Height)
	}
	receiptmetrics.RecordReceiptsWritten(ctx, stored)
	return nil
}

// GetBlockStats returns the aggregate stats recorded for blockNumber when its receipts were set.
func (s *MemoryReceiptStore) GetBlockStats(_ context.Context, height abevm.EvmHeight) (receipttypes.BlockStats, error) {
	blockNumber := height
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.earliestVersion > 0 && blockNumber < s.earliestVersion {
		return receipttypes.BlockStats{}, receiptdb.ErrNotFound
	}
	stats, ok := s.blockStats[blockNumber]
	if !ok {
		return receipttypes.BlockStats{}, receiptdb.ErrBlockStatsNotSupported
	}
	return stats, nil
}

// FilterLogs returns the logs in [fromBlock, toBlock] matching crit, in block
// then transaction order, converted and matched by the same logfilter
// code as the disk-backed stores: BlockHash is zero and Index carries the
// block-wide first-log offset of its transaction on top of the stored index.
func (s *MemoryReceiptStore) FilterLogs(
	ctx context.Context,
	fromBlock, toBlock abevm.EvmHeight,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fromBlock > toBlock {
		return nil, fmt.Errorf("fromBlock (%d) > toBlock (%d)", fromBlock, toBlock)
	}
	var logs []*ethtypes.Log
	var currentBlock abevm.EvmHeight
	firstLogIndex := uint(0)
	for _, entry := range s.retainedReceiptsFrom(fromBlock) {
		if entry.blockNumber > toBlock {
			break
		}
		if entry.blockNumber != currentBlock {
			currentBlock = entry.blockNumber
			firstLogIndex = 0
		}
		stored := cloneStoredReceipt(entry.receipt)
		for _, lg := range logfilter.LogsForTx(stored, firstLogIndex) {
			if !logfilter.MatchLogForQuery(ctx, lg, crit) {
				continue
			}
			if err := budget.Reserve(lg); err != nil {
				return nil, err
			}
			logs = append(logs, lg)
		}
		firstLogIndex += uint(len(stored.Logs))
	}
	return logs, nil
}

// retainedReceiptsFrom returns a snapshot of the retained receipts at or above startBlock, in block then
// transaction order.
func (s *MemoryReceiptStore) retainedReceiptsFrom(startBlock abevm.EvmHeight) []memoryReceiptEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.earliestVersion > 0 && startBlock < s.earliestVersion {
		startBlock = s.earliestVersion
	}
	var entries []memoryReceiptEntry
	for blockNumber, block := range s.blocks {
		if blockNumber < startBlock {
			continue
		}
		for _, stored := range block.receipts {
			entries = append(entries, memoryReceiptEntry{blockNumber: blockNumber, receipt: stored})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].blockNumber != entries[j].blockNumber {
			return entries[i].blockNumber < entries[j].blockNumber
		}
		return entries[i].receipt.TransactionIndex < entries[j].receipt.TransactionIndex
	})
	return entries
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
	if s.LatestVersion() <= 0 || blockNumber > uint64(s.LatestVersion()) {
		return nil
	}
	for height, block := range s.blocks {
		if height >= abevm.EvmHeight(blockNumber) {
			continue
		}
		for txHash := range block.receipts {
			if s.byTxHash[txHash].blockNumber == height {
				delete(s.byTxHash, txHash)
			}
		}
		if s.blockHeights[block.metadata.Hash] == height {
			delete(s.blockHeights, block.metadata.Hash)
		}
		delete(s.blocks, height)
		delete(s.blockStats, height)
	}
	// Remove any stats below the retention floor.
	for height := range s.blockStats {
		if height < abevm.EvmHeight(blockNumber) {
			delete(s.blockStats, height)
		}
	}
	s.earliestVersion = max(s.earliestVersion, abevm.EvmHeight(blockNumber))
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
	latest := s.LatestVersion()
	if latest <= 0 {
		return 0, nil
	}
	return uint64(latest), nil
}

func cloneStoredReceipt(stored *evmtypes.Receipt) *evmtypes.Receipt {
	if stored == nil {
		return nil
	}
	cloned := *stored
	cloned.LogsBloom = append([]byte(nil), stored.LogsBloom...)
	cloned.Logs = make([]*evmtypes.Log, len(stored.Logs))
	for i, log := range stored.Logs {
		if log == nil {
			continue
		}
		clonedLog := *log
		clonedLog.Topics = append([]string(nil), log.Topics...)
		clonedLog.Data = append([]byte(nil), log.Data...)
		cloned.Logs[i] = &clonedLog
	}
	return &cloned
}
