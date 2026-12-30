package bootstrap

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var _ ReceiptView = (*receiptView)(nil)

// receiptView reads the receipts, logs and receipt stats of the blocks in a read view's range: from the receipt
// store the blocks at or above its earliest version, and from the archive the blocks below it.
type receiptView struct {
	firstBlockHeight uint64
	lastBlockHeight  uint64
	receipts         receiptdb.GigaReceiptStore
	// archive is nil when no archive is configured.
	archive archive.ArchivalReader
}

func (v *receiptView) BlockReceipts(ctx context.Context, height uint64) ([]receipthash.IndexedReceipt, error) {
	if err := checkViewRange(v.firstBlockHeight, v.lastBlockHeight, height); err != nil {
		return nil, fmt.Errorf("read the receipts of block %d: %w", height, err)
	}
	if height == 0 {
		return []receipthash.IndexedReceipt{}, nil
	}
	found, err := v.receipts.GetBlockReceipts(height)
	if err != nil {
		return nil, fmt.Errorf("read the receipts of block %d: %w", height, err)
	}
	if receipts, ok := found.Get(); ok {
		return receipts, nil
	}
	if v.archive == nil {
		return nil, fmt.Errorf(
			"the receipts of block %d are held neither by the local stores nor by the archive", height)
	}
	txs, err := v.archive.BlockReceipts(ctx, height)
	if err != nil {
		return nil, archiveError(ctx, err, fmt.Sprintf("read the receipts of block %d from the archive",
			height))
	}
	receipts := make([]receipthash.IndexedReceipt, len(txs))
	for i, tx := range txs {
		if receipts[i], err = convertArchivedReceipt(tx); err != nil {
			return nil, fmt.Errorf("convert an archived receipt of block %d: %w", height, err)
		}
	}
	return receipts, nil
}

func (v *receiptView) BlockBloom(ctx context.Context, height uint64) (ethtypes.Bloom, error) {
	if err := checkViewRange(v.firstBlockHeight, v.lastBlockHeight, height); err != nil {
		return ethtypes.Bloom{}, fmt.Errorf("read the bloom of block %d: %w", height, err)
	}
	if height == 0 {
		return ethtypes.Bloom{}, nil
	}
	if v.archive != nil && height < v.receipts.EarliestVersion() {
		bloom, err := v.archive.BlockBloom(ctx, height)
		if err != nil {
			message := fmt.Sprintf("read the bloom of block %d from the archive", height)
			return ethtypes.Bloom{}, archiveError(ctx, err, message)
		}
		return bloom, nil
	}
	receipts, err := v.BlockReceipts(ctx, height)
	if err != nil {
		return ethtypes.Bloom{}, fmt.Errorf("read the bloom of block %d: %w", height, err)
	}
	return receiptmetrics.LogsBloom(receipts), nil
}

func (v *receiptView) BlockStats(ctx context.Context, height uint64) (receipttypes.BlockStats, error) {
	if err := checkViewRange(v.firstBlockHeight, v.lastBlockHeight, height); err != nil {
		return receipttypes.BlockStats{}, fmt.Errorf("read the stats of block %d: %w", height, err)
	}
	if height == 0 {
		return receipttypes.BlockStats{}, nil
	}
	stats, err := v.receipts.GetBlockStats(receiptContext(ctx), height)
	if err == nil {
		return stats, nil
	}
	if v.archive == nil || !errors.Is(err, receiptdb.ErrNotFound) {
		return receipttypes.BlockStats{}, fmt.Errorf("read the stats of block %d: %w", height, err)
	}
	rows, err := v.archive.BlockStatsRange(ctx, height, height, receiptmetrics.DefaultRewardPercentiles)
	if err != nil {
		message := fmt.Sprintf("read the stats of block %d from the archive", height)
		return receipttypes.BlockStats{}, archiveError(ctx, err, message)
	}
	stats, ok := rows[height]
	if !ok {
		return receipttypes.BlockStats{}, fmt.Errorf(
			"the stats of block %d are held neither by the local stores nor by the archive", height)
	}
	return stats, nil
}

func (v *receiptView) BlockStatsRange(
	ctx context.Context,
	from uint64,
	to uint64,
	percentiles []float64,
) (map[uint64]receipttypes.BlockStats, error) {
	if err := checkViewSpan(v.firstBlockHeight, v.lastBlockHeight, from, to); err != nil {
		return nil, fmt.Errorf("read block stats: %w", err)
	}
	rows := make(map[uint64]receipttypes.BlockStats, to-from+1)
	if from == 0 {
		rows[0] = receipttypes.BlockStats{}
		if to == 0 {
			return rows, nil
		}
		from = 1
	}
	floor := v.receipts.EarliestVersion()
	if to >= floor {
		storedFrom := max(floor, from)
		stored, err := receiptdb.BlockStatsRange(receiptContext(ctx), v.receipts, storedFrom, to, percentiles,
			nil)
		if err != nil {
			return nil, fmt.Errorf("read the stats of blocks [%d, %d]: %w", storedFrom, to, err)
		}
		for height, stats := range stored {
			rows[height] = stats
		}
	}
	if from < floor && v.archive != nil {
		archivedTo := min(to, floor-1)
		archived, err := v.archive.BlockStatsRange(ctx, from, archivedTo, percentiles)
		if err != nil {
			message := fmt.Sprintf("read the stats of blocks [%d, %d] from the archive", from, archivedTo)
			return nil, archiveError(ctx, err, message)
		}
		for height, stats := range archived {
			rows[height] = stats
		}
	}
	for height := from; height <= to; height++ {
		if _, ok := rows[height]; !ok {
			return nil, fmt.Errorf(
				"the stats of block %d are held neither by the local stores nor by the archive", height)
		}
	}
	return rows, nil
}

func (v *receiptView) FilterLogs(
	ctx context.Context,
	from uint64,
	to uint64,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	if err := checkViewSpan(v.firstBlockHeight, v.lastBlockHeight, from, to); err != nil {
		return nil, fmt.Errorf("filter logs: %w", err)
	}
	if to == 0 {
		return nil, nil
	}
	from = max(from, 1)
	floor := v.receipts.EarliestVersion()
	var logs []*ethtypes.Log
	if from < floor {
		archivedTo := min(to, floor-1)
		if v.archive == nil {
			return nil, fmt.Errorf(
				"filter logs: blocks [%d, %d] are held neither by the local stores nor by the archive",
				from, archivedTo)
		}
		archived, err := v.archivedLogs(ctx, from, archivedTo, crit, budget)
		if err != nil {
			return nil, err
		}
		logs = archived
		if archivedTo == to {
			return logs, nil
		}
		from = floor
	}
	stored, err := v.receipts.FilterLogs(receiptContext(ctx), from, to, crit, budget)
	if err != nil {
		return nil, fmt.Errorf("filter logs: %w", err)
	}
	return append(logs, stored...), nil
}

// archivedLogs returns the logs in blocks from through to, inclusive, that the archive holds and crit matches,
// charging each to budget.
func (v *receiptView) archivedLogs(
	ctx context.Context,
	from uint64,
	to uint64,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	var logs []*ethtypes.Log
	// The budget's error is kept apart from the read's, so the caller sees the budget's message as the receipt
	// store reports it.
	var budgetErr error
	err := v.archive.FilterLogs(ctx, from, to, crit, func(lg *ethtypes.Log) error {
		if !logfilter.MatchLogForQuery(ctx, lg, crit) {
			return nil
		}
		if err := budget.Reserve(lg); err != nil {
			budgetErr = err
			return err
		}
		logs = append(logs, lg)
		return nil
	})
	switch {
	case budgetErr != nil:
		return nil, fmt.Errorf("filter logs: %w", budgetErr)
	case err != nil:
		return nil, archiveError(ctx, err, "filter logs from the archive")
	}
	return logs, nil
}

func (v *receiptView) TransactionReceipt(
	ctx context.Context,
	hash common.Hash,
) (utils.Option[receipthash.IndexedReceipt], error) {
	stored, err := v.receipts.GetReceipt(receiptContext(ctx), hash)
	if err != nil {
		return utils.None[receipthash.IndexedReceipt](), fmt.Errorf("read the receipt of tx %s: %w", hash, err)
	}
	if receipt, ok := stored.Get(); ok {
		if checkViewRange(v.firstBlockHeight, v.lastBlockHeight, receipt.BlockNumber) != nil {
			return utils.None[receipthash.IndexedReceipt](), nil
		}
		return utils.Some(receipt), nil
	}
	if v.archive == nil {
		return utils.None[receipthash.IndexedReceipt](), nil
	}
	tx, err := v.archive.ReceiptByHash(ctx, hash)
	switch {
	case errors.Is(err, archive.ErrNotFound):
		return utils.None[receipthash.IndexedReceipt](), nil
	case err != nil:
		return utils.None[receipthash.IndexedReceipt](), archiveError(ctx, err,
			fmt.Sprintf("read the receipt of tx %s from the archive", hash))
	case checkViewRange(v.firstBlockHeight, v.lastBlockHeight, tx.Receipt.BlockNumber.Uint64()) != nil:
		return utils.None[receipthash.IndexedReceipt](), nil
	}
	receipt, err := convertArchivedReceipt(tx)
	if err != nil {
		return utils.None[receipthash.IndexedReceipt](), fmt.Errorf("convert the archived receipt of tx %s: %w",
			hash, err)
	}
	return utils.Some(receipt), nil
}
