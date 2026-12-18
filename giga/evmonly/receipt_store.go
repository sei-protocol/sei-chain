package evmonly

import (
	"cmp"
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
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

var _ receiptdb.GigaReceiptStore = (*MemoryReceiptStore)(nil)

// MemoryReceiptStore is a process-local receipt store for unit tests. Runtime
// and load-test code uses the configured receipt backend instead.
type MemoryReceiptStore struct {
	mu sync.RWMutex

	latestVersion   tutils.AtomicSend[int64]
	earliestVersion int64
	blocks          map[uint64]map[common.Hash]receipthash.IndexedReceipt
	byTxHash        map[common.Hash]receipthash.IndexedReceipt
	blockStats      map[uint64]receipttypes.BlockStats
}

// NewMemoryReceiptStore returns an empty MemoryReceiptStore.
func NewMemoryReceiptStore() *MemoryReceiptStore {
	return &MemoryReceiptStore{
		latestVersion: tutils.NewAtomicSend[int64](0),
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
func (s *MemoryReceiptStore) LatestVersion() int64 {
	return s.latestVersion.Load()
}

// Head observes the highest block whose receipts and stats are queryable.
func (s *MemoryReceiptStore) Head() tutils.AtomicRecv[int64] {
	return s.latestVersion.Subscribe()
}

// EarliestVersion returns the current receipt retention floor.
func (s *MemoryReceiptStore) EarliestVersion() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.earliestVersion
}

// GetBlockTxHashes returns the retained block's transaction hashes in execution order, or None if absent.
func (s *MemoryReceiptStore) GetBlockTxHashes(height int64) (tutils.Option[[]common.Hash], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if height < 0 || height < s.earliestVersion || height > s.latestVersion.Load() {
		return tutils.None[[]common.Hash](), nil
	}
	blockNumber := uint64(height) //nolint:gosec // height is non-negative.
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
	latest := s.latestVersion.Load()
	belowFloor := s.earliestVersion > 0 && blockNumber < uint64(s.earliestVersion) //nolint:gosec // positive
	aboveHead := latest < 0 || blockNumber > uint64(latest)                        //nolint:gosec // non-negative
	if belowFloor || aboveHead {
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
func (s *MemoryReceiptStore) SetLatestVersion(version int64) error {
	if version < 0 {
		return fmt.Errorf("receipt version must not be negative: %d", version)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if version > s.latestVersion.Load() {
		s.latestVersion.Store(version)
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
	//nolint:gosec // earliestVersion is positive.
	if s.earliestVersion > 0 && receipt.BlockNumber < uint64(s.earliestVersion) {
		return tutils.None[receipthash.IndexedReceipt](), nil
	}
	return tutils.Some(receipt), nil
}

// Flush returns immediately, since every write lands before SetReceipts() returns.
func (s *MemoryReceiptStore) Flush() error {
	return nil
}

// SetReceipts stores the receipts of records, each at the place in its block that its receipt proto gives it. It
// refuses a write for a block the store already holds, and one holding a receipt that does not convert to a
// receipthash.HashableReceipt or belongs to a transaction other than its record's, leaving the store unchanged.
func (s *MemoryReceiptStore) SetReceipts(ctx sdk.Context, records []receipttypes.ReceiptRecord) error {
	if err := receiptContextError(ctx); err != nil {
		return err
	}
	if ctx.BlockHeight() < 0 {
		return fmt.Errorf("receipt block height must not be negative: %d", ctx.BlockHeight())
	}

	stored := make([]receipttypes.ReceiptRecord, 0, len(records))
	receipts := make([]receipthash.IndexedReceipt, 0, len(records))
	latestVersion := ctx.BlockHeight()
	for _, record := range records {
		if record.Receipt == nil {
			continue
		}
		blockVersion, ok := tutils.SafeCast[int64](record.Receipt.BlockNumber)
		if !ok {
			return fmt.Errorf("receipt block number %d exceeds int64", record.Receipt.BlockNumber)
		}
		latestVersion = max(latestVersion, blockVersion)
		receipt, err := convertToIndexedReceipt(record)
		if err != nil {
			return err
		}
		stored = append(stored, record)
		receipts = append(receipts, receipt)
	}
	if err := receiptContextError(ctx); err != nil {
		return err
	}
	stats := receiptBlockStats(ctx, stored)
	if err := s.storeReceipts(ctx, receipts, stats, latestVersion); err != nil {
		return err
	}

	receiptmetrics.RecordReceiptsWritten(ctx.Context(), stored)
	return nil
}

// convertToIndexedReceipt returns the receipt of record, at the place in its block that its receipt proto gives it.
// It returns an error if the proto does not convert to a receipthash.HashableReceipt, or is the receipt of a
// transaction other than the record's.
func convertToIndexedReceipt(record receipttypes.ReceiptRecord) (receipthash.IndexedReceipt, error) {
	// The conversion shares the proto's log data, which the caller keeps.
	stored := cloneStoredReceipt(record.Receipt)
	hashable, err := receipthash.ConvertToHashableReceipt(stored)
	if err != nil {
		return receipthash.IndexedReceipt{}, fmt.Errorf("convert the receipt of tx %s: %w", record.TxHash, err)
	}
	if hashable.TxHash() != record.TxHash {
		return receipthash.IndexedReceipt{}, fmt.Errorf("record of tx %s holds the receipt of tx %s",
			record.TxHash, hashable.TxHash())
	}
	var firstLogIndex uint32
	if len(stored.Logs) > 0 {
		firstLogIndex = stored.Logs[0].Index
	}
	return receipthash.NewIndexedReceipt(hashable, stored.BlockNumber, stored.TransactionIndex,
		stored.CumulativeGasUsed, firstLogIndex), nil
}

// receiptBlockStats returns the per-block statistics for a receipt write.
func receiptBlockStats(ctx sdk.Context, stored []receipttypes.ReceiptRecord) map[uint64]receipttypes.BlockStats {
	// Aggregate the stored receipts by block.
	byBlock := make(map[uint64][]receipttypes.ReceiptRecord)
	for _, record := range stored {
		byBlock[record.Receipt.BlockNumber] = append(byBlock[record.Receipt.BlockNumber], record)
	}
	baseFee := receiptdb.BlockBaseFee(ctx)
	if baseFee != nil {
		baseFee = new(big.Int).Set(baseFee)
	}
	height := uint64(ctx.BlockHeight()) //nolint:gosec // guarded non-negative above
	statsByBlock := make(map[uint64]receipttypes.BlockStats, len(byBlock))
	for blockNumber, blockRecords := range byBlock {
		stats := receiptmetrics.ComputeBlockStats(blockRecords, receiptmetrics.DefaultRewardPercentiles)
		if blockNumber == height {
			stats.BaseFee = baseFee
		}
		statsByBlock[blockNumber] = stats
	}
	if len(byBlock) == 0 && ctx.BlockHeight() > 0 {
		// An empty block still executed; record it as a real, zero-stat block rather than leaving
		// it unrecorded, which GetBlockStats would otherwise report as ErrBlockStatsNotSupported.
		statsByBlock[height] = receipttypes.BlockStats{BaseFee: baseFee}
	}
	return statsByBlock
}

// GetBlockStats returns the aggregate stats recorded for blockNumber when its receipts were set.
func (s *MemoryReceiptStore) GetBlockStats(_ sdk.Context, blockNumber uint64) (receipttypes.BlockStats, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.earliestVersion > 0 && blockNumber < uint64(s.earliestVersion) { //nolint:gosec // earliestVersion is positive.
		return receipttypes.BlockStats{}, receiptdb.ErrNotFound
	}
	stats, ok := s.blockStats[blockNumber]
	if !ok {
		return receipttypes.BlockStats{}, receiptdb.ErrBlockStatsNotSupported
	}
	return stats, nil
}

// storeReceipts atomically installs receipts, block stats, and the store version.
func (s *MemoryReceiptStore) storeReceipts(
	ctx sdk.Context,
	receipts []receipthash.IndexedReceipt,
	stats map[uint64]receipttypes.BlockStats,
	latestVersion int64,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := receiptContextError(ctx); err != nil {
		return err
	}
	for blockNumber := range stats {
		if s.blocks[blockNumber] != nil {
			return fmt.Errorf("receipt block %d was already written; a block's receipts must arrive in one "+
				"SetReceipts() call", blockNumber)
		}
	}
	for blockNumber := range stats {
		s.blocks[blockNumber] = make(map[common.Hash]receipthash.IndexedReceipt)
	}
	for _, receipt := range receipts {
		txHash := receipt.Receipt.TxHash()
		if previous, ok := s.byTxHash[txHash]; ok {
			delete(s.blocks[previous.BlockNumber], txHash)
			if len(s.blocks[previous.BlockNumber]) == 0 {
				// A block a moved receipt vacates entirely gets a real, zero-stat entry.
				s.blockStats[previous.BlockNumber] = receipttypes.BlockStats{}
			} else {
				// A block that still has other receipts after one moves away has its cached
				// stats invalidated, not recomputed.
				delete(s.blockStats, previous.BlockNumber)
			}
		}
		if s.blocks[receipt.BlockNumber] == nil {
			s.blocks[receipt.BlockNumber] = make(map[common.Hash]receipthash.IndexedReceipt)
		}
		s.blocks[receipt.BlockNumber][txHash] = receipt
		s.byTxHash[txHash] = receipt
	}
	for blockNumber, blockStats := range stats {
		s.blockStats[blockNumber] = blockStats
	}

	if latestVersion > s.latestVersion.Load() {
		s.latestVersion.Store(latestVersion)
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
	if s.earliestVersion > 0 && startBlock < uint64(s.earliestVersion) { //nolint:gosec // earliestVersion is positive.
		startBlock = uint64(s.earliestVersion) //nolint:gosec // earliestVersion is positive.
	}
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
	if s.latestVersion.Load() <= 0 || blockNumber > uint64(s.latestVersion.Load()) { //nolint:gosec // latestVersion is positive.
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
	// A stats entry can outlive its s.blocks entry (an empty block, or a receipt moved away by
	// storeRecords), so it needs its own pass rather than piggybacking on the loop above.
	for height := range s.blockStats {
		if height < blockNumber {
			delete(s.blockStats, height)
		}
	}
	if n, ok := tutils.SafeCast[int64](blockNumber); ok {
		s.earliestVersion = max(s.earliestVersion, n)
	}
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
	return uint64(latest), nil //nolint:gosec // latest is positive.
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

func receiptContextError(ctx sdk.Context) error {
	if ctx.Context() == nil {
		return nil
	}
	return ctx.Context().Err()
}
