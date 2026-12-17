package evmonly

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"math/big"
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

// MemoryReceiptStore is a process-local receipt store for unit tests. Runtime
// and load-test code uses the configured receipt backend instead.
type MemoryReceiptStore struct {
	mu sync.RWMutex

	latestVersion   tutils.AtomicSend[abevm.EvmHeight]
	earliestVersion abevm.EvmHeight
	blocks          map[abevm.EvmHeight]map[common.Hash]*evmtypes.Receipt
	byTxHash        map[common.Hash]memoryReceiptEntry
	blockStats      map[abevm.EvmHeight]receipttypes.BlockStats
	headers         map[abevm.EvmHeight]abevm.EvmBlockHeader
	headerHeights   map[common.Hash]abevm.EvmHeight
}

// NewMemoryReceiptStore returns an empty MemoryReceiptStore.
func NewMemoryReceiptStore() *MemoryReceiptStore {
	return &MemoryReceiptStore{
		latestVersion: tutils.NewAtomicSend[abevm.EvmHeight](0),
		blocks:        make(map[abevm.EvmHeight]map[common.Hash]*evmtypes.Receipt),
		byTxHash:      make(map[common.Hash]memoryReceiptEntry),
		blockStats:    make(map[abevm.EvmHeight]receipttypes.BlockStats),
		headers:       make(map[abevm.EvmHeight]abevm.EvmBlockHeader),
		headerHeights: make(map[common.Hash]abevm.EvmHeight),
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
func (s *MemoryReceiptStore) GetBlockTxHashes(height abevm.EvmHeight) (tutils.Option[[]common.Hash], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if height < s.earliestVersion || height > s.latestVersion.Load() {
		return tutils.None[[]common.Hash](), nil
	}
	block, stored := s.blocks[height]
	if !stored {
		return tutils.None[[]common.Hash](), nil
	}
	return tutils.Some(executionOrder(block)), nil
}

// GetBlockReceipts returns copies of the retained block's receipts in execution order, or None if absent.
func (s *MemoryReceiptStore) GetBlockReceipts(blockNumber abevm.EvmHeight) (tutils.Option[[]receipttypes.ReceiptRecord], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if blockNumber < s.earliestVersion || blockNumber > s.latestVersion.Load() {
		return tutils.None[[]receipttypes.ReceiptRecord](), nil
	}
	block, stored := s.blocks[blockNumber]
	if !stored {
		return tutils.None[[]receipttypes.ReceiptRecord](), nil
	}
	hashes := executionOrder(block)
	records := make([]receipttypes.ReceiptRecord, len(hashes))
	for i, hash := range hashes {
		records[i] = receipttypes.ReceiptRecord{TxHash: hash, Receipt: cloneStoredReceipt(block[hash])}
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
	height := abevm.EvmHeight(version) //nolint:gosec // Non-negative above.
	if height > s.LatestVersion() {
		s.latestVersion.Store(height)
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
	height := abevm.EvmHeight(version) //nolint:gosec // Non-negative above.
	if height > s.earliestVersion {
		s.earliestVersion = height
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

// SetBlock stores a finalized EVM header and its receipts.
func (s *MemoryReceiptStore) SetBlock(ctx context.Context, header abevm.EvmBlockHeader, txBytes uint64, records []receipttypes.ReceiptRecord) error {
	if err := receiptdb.ValidateBlockReceipts(header, records); err != nil {
		return err
	}
	return s.writeReceipts(ctx, header.Height, header.BaseFee.ToBig(), txBytes, records, tutils.Some(header))
}

// SetReceiptsForTesting writes synthetic receipt fixtures.
func (s *MemoryReceiptStore) SetReceiptsForTesting(ctx context.Context, height int64, baseFee *big.Int, records []receipttypes.ReceiptRecord) error {
	if height < 0 {
		return fmt.Errorf("receipt block height must not be negative: %d", height)
	}
	return s.writeReceipts(ctx, abevm.EvmHeight(height), baseFee, 0, records, tutils.None[abevm.EvmBlockHeader]())
}

func (s *MemoryReceiptStore) writeReceipts(ctx context.Context, height abevm.EvmHeight, baseFee *big.Int, txBytes uint64, records []receipttypes.ReceiptRecord, header tutils.Option[abevm.EvmBlockHeader]) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stored := make([]receipttypes.ReceiptRecord, 0, len(records))
	latestVersion := height
	for _, record := range records {
		if record.Receipt == nil {
			continue
		}
		if record.Receipt.BlockNumber > math.MaxInt64 {
			return fmt.Errorf("receipt block number %d exceeds int64", record.Receipt.BlockNumber)
		}
		latestVersion = max(latestVersion, abevm.EvmHeight(record.Receipt.BlockNumber))
		stored = append(stored, receipttypes.ReceiptRecord{
			TxHash:  record.TxHash,
			Receipt: cloneStoredReceipt(record.Receipt),
			Reward:  record.Reward,
		})
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stats := receiptBlockStats(height, baseFee, txBytes, stored)
	if err := s.storeRecords(ctx, stored, stats, latestVersion, header); err != nil {
		return err
	}

	receiptmetrics.RecordReceiptsWritten(ctx, stored)
	return nil
}

// receiptBlockStats returns the per-block statistics for a receipt write.
func receiptBlockStats(height abevm.EvmHeight, baseFee *big.Int, txBytes uint64, stored []receipttypes.ReceiptRecord) map[abevm.EvmHeight]receipttypes.BlockStats {
	// Aggregate the stored receipts by block.
	byBlock := make(map[abevm.EvmHeight][]receipttypes.ReceiptRecord)
	for _, record := range stored {
		blockNumber := abevm.EvmHeight(record.Receipt.BlockNumber)
		byBlock[blockNumber] = append(byBlock[blockNumber], record)
	}
	if baseFee != nil {
		baseFee = new(big.Int).Set(baseFee)
	}
	statsByBlock := make(map[abevm.EvmHeight]receipttypes.BlockStats, len(byBlock))
	for blockNumber, blockRecords := range byBlock {
		stats := receiptmetrics.ComputeBlockStats(blockRecords, receiptmetrics.DefaultRewardPercentiles)
		if blockNumber == height {
			stats.BaseFee = baseFee
			stats.TxBytes = txBytes
		}
		statsByBlock[blockNumber] = stats
	}
	if len(byBlock) == 0 && height > 0 {
		// An empty block still executed; record it as a real, zero-stat block rather than leaving
		// it unrecorded, which GetBlockStats would otherwise report as ErrBlockStatsNotSupported.
		statsByBlock[height] = receipttypes.BlockStats{BaseFee: baseFee}
	}
	return statsByBlock
}

// GetBlockStats returns the aggregate stats recorded for blockNumber when its receipts were set.
func (s *MemoryReceiptStore) GetBlockStats(_ context.Context, blockNumber abevm.EvmHeight) (receipttypes.BlockStats, error) {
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

// storeRecords atomically installs receipts, block stats, and the store version.
func (s *MemoryReceiptStore) storeRecords(ctx context.Context, stored []receipttypes.ReceiptRecord, stats map[abevm.EvmHeight]receipttypes.BlockStats, latestVersion abevm.EvmHeight, header tutils.Option[abevm.EvmBlockHeader]) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	for blockNumber := range stats {
		if s.blocks[blockNumber] != nil {
			return fmt.Errorf("receipt block %d was already written; a block's receipts must arrive in one "+
				"SetBlock() call", blockNumber)
		}
	}
	for blockNumber := range stats {
		s.blocks[blockNumber] = make(map[common.Hash]*evmtypes.Receipt)
	}
	for _, record := range stored {
		if previous, ok := s.byTxHash[record.TxHash]; ok {
			delete(s.blocks[previous.blockNumber], record.TxHash)
			if len(s.blocks[previous.blockNumber]) == 0 {
				// A block a moved receipt vacates entirely gets a real, zero-stat entry.
				s.blockStats[previous.blockNumber] = receipttypes.BlockStats{}
			} else {
				// A block that still has other receipts after one moves away has its cached
				// stats invalidated, not recomputed.
				delete(s.blockStats, previous.blockNumber)
			}
		}
		blockNumber := abevm.EvmHeight(record.Receipt.BlockNumber)
		if s.blocks[blockNumber] == nil {
			s.blocks[blockNumber] = make(map[common.Hash]*evmtypes.Receipt)
		}
		s.blocks[blockNumber][record.TxHash] = record.Receipt
		s.byTxHash[record.TxHash] = memoryReceiptEntry{
			blockNumber: blockNumber,
			receipt:     record.Receipt,
		}
	}
	for blockNumber, blockStats := range stats {
		s.blockStats[blockNumber] = blockStats
	}

	if block, ok := header.Get(); ok {
		s.headers[block.Height] = block
		s.headerHeights[block.Hash()] = block.Height
	}
	if latestVersion > s.LatestVersion() {
		s.latestVersion.Store(latestVersion)
	}
	return nil
}

// FilterLogs returns the logs in [fromBlock, toBlock] matching crit, in block
// then transaction order, converted and matched by the same logfilter
// code as the disk-backed stores: BlockHash is zero and Index is the stored
// block-wide index.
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
	for _, entry := range s.retainedReceiptsFrom(fromBlock) {
		if entry.blockNumber > toBlock {
			break
		}
		stored := cloneStoredReceipt(entry.receipt)
		for _, lg := range logfilter.LogsForTx(stored) {
			if !logfilter.MatchLogForQuery(ctx, lg, crit) {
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
func (s *MemoryReceiptStore) retainedReceiptsFrom(startBlock abevm.EvmHeight) []memoryReceiptEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.earliestVersion > 0 && startBlock < s.earliestVersion {
		startBlock = s.earliestVersion
	}
	var entries []memoryReceiptEntry
	for blockNumber, blockReceipts := range s.blocks {
		if blockNumber < startBlock {
			continue
		}
		for _, stored := range blockReceipts {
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
	cutoff := abevm.EvmHeight(blockNumber)
	if s.LatestVersion() == 0 || cutoff > s.LatestVersion() {
		return nil
	}
	for height, blockReceipts := range s.blocks {
		if height >= cutoff {
			continue
		}
		for txHash := range blockReceipts {
			delete(s.byTxHash, txHash)
		}
		if header, ok := s.headers[height]; ok {
			delete(s.headerHeights, header.Hash())
			delete(s.headers, header.Height)
		}
		delete(s.blocks, height)
		delete(s.blockStats, height)
	}
	// A stats entry can outlive its s.blocks entry (an empty block, or a receipt moved away by
	// storeRecords), so it needs its own pass rather than piggybacking on the loop above.
	for height := range s.blockStats {
		if height < cutoff {
			delete(s.blockStats, height)
		}
	}
	s.earliestVersion = max(s.earliestVersion, cutoff)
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
	return uint64(s.LatestVersion()), nil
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
