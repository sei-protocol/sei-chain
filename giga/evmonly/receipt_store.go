package evmonly

import (
	"cmp"
	"context"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"sync"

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

type memoryReceiptEntry struct {
	blockNumber uint64
	receipt     *evmtypes.Receipt
}

// MemoryReceiptStore is a process-local receipt store for unit tests. Runtime
// and load-test code uses the configured receipt backend instead.
type MemoryReceiptStore struct {
	mu sync.RWMutex

	latestVersion   tutils.AtomicSend[int64]
	earliestVersion int64
	blocks          map[uint64]map[common.Hash]*evmtypes.Receipt
	byTxHash        map[common.Hash]memoryReceiptEntry
	blockStats      map[uint64]receipttypes.BlockStats
	headers         map[uint64]receiptdb.BlockHeader
	headerNumbers   map[common.Hash]uint64
}

// NewMemoryReceiptStore returns an empty MemoryReceiptStore.
func NewMemoryReceiptStore() *MemoryReceiptStore {
	return &MemoryReceiptStore{
		latestVersion: tutils.NewAtomicSend[int64](0),
		blocks:        make(map[uint64]map[common.Hash]*evmtypes.Receipt),
		byTxHash:      make(map[common.Hash]memoryReceiptEntry),
		blockStats:    make(map[uint64]receipttypes.BlockStats),
		headers:       make(map[uint64]receiptdb.BlockHeader),
		headerNumbers: make(map[common.Hash]uint64),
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

func (s *MemoryReceiptStore) GetBlockHeader(ctx context.Context, number uint64) (tutils.Option[receiptdb.BlockHeader], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.blockHeader(ctx, number)
}

func (s *MemoryReceiptStore) GetBlockHeaderByHash(ctx context.Context, hash common.Hash) (tutils.Option[receiptdb.BlockHeader], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.blockHeader(ctx, s.headerNumbers[hash])
}

func (s *MemoryReceiptStore) blockHeader(ctx context.Context, number uint64) (tutils.Option[receiptdb.BlockHeader], error) {
	if err := ctx.Err(); err != nil {
		return tutils.None[receiptdb.BlockHeader](), err
	}
	header, ok := s.headers[number]
	if !ok || number < tutils.Clamp[uint64](s.earliestVersion) {
		return tutils.None[receiptdb.BlockHeader](), nil
	}
	return tutils.Some(header), nil
}

// GetBlockReceipts returns copies of the retained block's receipts in execution order, or None if absent.
func (s *MemoryReceiptStore) GetBlockReceipts(blockNumber uint64) (tutils.Option[[]receipttypes.ReceiptRecord], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	latest := s.latestVersion.Load()
	belowFloor := s.earliestVersion > 0 && blockNumber < uint64(s.earliestVersion) //nolint:gosec // positive
	aboveHead := latest < 0 || blockNumber > uint64(latest)                        //nolint:gosec // non-negative
	if belowFloor || aboveHead {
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

// GetReceipt returns a caller-owned copy of the receipt for txHash.
func (s *MemoryReceiptStore) GetReceipt(ctx sdk.Context, txHash common.Hash) (*evmtypes.Receipt, error) {
	if err := receiptContextError(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.byTxHash[txHash]
	if !ok {
		return nil, receiptdb.ErrNotFound
	}
	if s.earliestVersion > 0 && entry.blockNumber < uint64(s.earliestVersion) { //nolint:gosec // earliestVersion is positive.
		return nil, receiptdb.ErrNotFound
	}
	return cloneStoredReceipt(entry.receipt), nil
}

// Flush returns immediately, since every write lands before SetReceipts() returns.
func (s *MemoryReceiptStore) Flush() error {
	return nil
}

// SetReceipts stores caller-owned copies of receipt records. It refuses a write for a block the store already holds,
// leaving the store unchanged.
func (s *MemoryReceiptStore) SetReceipts(ctx sdk.Context, records []receipttypes.ReceiptRecord) error {
	if err := receiptContextError(ctx); err != nil {
		return err
	}
	if ctx.BlockHeight() < 0 {
		return fmt.Errorf("receipt block height must not be negative: %d", ctx.BlockHeight())
	}

	stored := make([]receipttypes.ReceiptRecord, 0, len(records))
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
		stored = append(stored, receipttypes.ReceiptRecord{
			TxHash:  record.TxHash,
			Receipt: cloneStoredReceipt(record.Receipt),
			Reward:  record.Reward,
		})
	}
	if err := receiptContextError(ctx); err != nil {
		return err
	}
	header, err := receiptdb.ReceiptBlockHeader(ctx)
	if err != nil {
		return err
	}
	stats := receiptBlockStats(ctx, stored)
	if err := s.storeRecords(ctx, stored, stats, latestVersion, header); err != nil {
		return err
	}

	receiptmetrics.RecordReceiptsWritten(ctx.Context(), stored)
	return nil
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

// storeRecords atomically installs receipts, block stats, and the store version.
func (s *MemoryReceiptStore) storeRecords(ctx sdk.Context, stored []receipttypes.ReceiptRecord, stats map[uint64]receipttypes.BlockStats, latestVersion int64, header tutils.Option[receiptdb.BlockHeader]) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := receiptContextError(ctx); err != nil {
		return err
	}
	if h, ok := header.Get(); ok {
		if _, found := stats[h.Number]; !found || len(stats) != 1 || uint64(len(stored)) != h.TxCount {
			return fmt.Errorf("receipt write does not match the header of block %d", h.Number)
		}
	}

	for blockNumber := range stats {
		if s.blocks[blockNumber] != nil {
			return fmt.Errorf("receipt block %d was already written; a block's receipts must arrive in one "+
				"SetReceipts() call", blockNumber)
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
		blockNumber := record.Receipt.BlockNumber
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

	if h, ok := header.Get(); ok {
		s.headers[h.Number] = h
		s.headerNumbers[h.Hash] = h.Number
	}

	if latestVersion > s.latestVersion.Load() {
		s.latestVersion.Store(latestVersion)
	}
	return nil
}

// FilterLogs returns the logs in [fromBlock, toBlock] matching crit, in block
// then transaction order, converted and matched by the same logfilter
// code as the disk-backed stores: BlockHash is zero and Index is the stored
// block-wide index.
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
	for _, entry := range s.retainedReceiptsFrom(fromBlock) {
		if entry.blockNumber > toBlock {
			break
		}
		stored := cloneStoredReceipt(entry.receipt)
		for _, lg := range logfilter.LogsForTx(stored) {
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
func (s *MemoryReceiptStore) retainedReceiptsFrom(startBlock uint64) []memoryReceiptEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.earliestVersion > 0 && startBlock < uint64(s.earliestVersion) { //nolint:gosec // earliestVersion is positive.
		startBlock = uint64(s.earliestVersion) //nolint:gosec // earliestVersion is positive.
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
	for number, header := range s.headers {
		if number < blockNumber {
			delete(s.headers, number)
			if s.headerNumbers[header.Hash] == number {
				delete(s.headerNumbers, header.Hash)
			}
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
