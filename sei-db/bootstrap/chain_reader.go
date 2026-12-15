package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// archiveFirstBlockTimeout bounds the read of the archive's first block.
const archiveFirstBlockTimeout = 2 * time.Second

// ChainReader serves the blocks, transactions, receipts and logs of the blocks this node has executed: from its
// block and receipt stores, and from the archive what those no longer hold.
type ChainReader struct {
	blocks   *blockstore.Store
	receipts receiptdb.GigaReceiptStore
	// archive is nil when no archive is configured.
	archive archive.ArchivalReader
}

// NewChainReader returns a reader of blocks, from blocks, and of their receipts and logs, from receipts, that reads
// from archiveReader what those no longer hold. archiveReader is nil when no archive is configured.
func NewChainReader(blocks *blockstore.Store, receipts receiptdb.GigaReceiptStore, archiveReader archive.ArchivalReader) *ChainReader {
	return &ChainReader{blocks: blocks, receipts: receipts, archive: archiveReader}
}

// GetBlockReceipts returns the receipts of an executed block in execution order. A block that executed no
// transactions returns Some(empty); one neither this node nor the archive holds returns None.
func (r *ChainReader) GetBlockReceipts(ctx context.Context, blockNumber uint64) (tmutils.Option[[]receipttypes.ReceiptRecord], error) {
	found, err := r.receipts.GetBlockReceipts(blockNumber)
	if err != nil || found.IsPresent() || r.archive == nil || !r.executed(blockNumber) {
		return found, err
	}
	txs, err := r.archive.BlockReceipts(ctx, blockNumber)
	switch {
	case errors.Is(err, archive.ErrNotFound):
		return tmutils.None[[]receipttypes.ReceiptRecord](), nil
	case err != nil:
		return tmutils.None[[]receipttypes.ReceiptRecord](), archiveError(ctx, err, fmt.Sprintf("read the receipts of block %d from the archive", blockNumber))
	}
	records := make([]receipttypes.ReceiptRecord, len(txs))
	for i, tx := range txs {
		records[i] = receipttypes.ReceiptRecord{TxHash: tx.Receipt.TxHash, Receipt: storeReceipt(tx)}
	}
	return tmutils.Some(records), nil
}

// GetBlockStats returns the aggregate stats recorded when the block's receipts were written, or, for a block the
// receipt store no longer holds, the same stats computed from the archive over the default reward percentiles. It
// returns receiptdb.ErrNotFound when neither holds the block.
func (r *ChainReader) GetBlockStats(ctx context.Context, blockNumber uint64) (receipttypes.BlockStats, error) {
	stats, err := r.receipts.GetBlockStats(receiptContext(ctx), blockNumber)
	if r.archive == nil || !errors.Is(err, receiptdb.ErrNotFound) {
		return stats, err
	}
	return r.archivedBlockStats(ctx, blockNumber)
}

// archivedBlockStats returns the stats of block blockNumber computed from the archive as the receipt store records
// them, or receiptdb.ErrNotFound when the archive does not hold the block.
func (r *ChainReader) archivedBlockStats(ctx context.Context, blockNumber uint64) (receipttypes.BlockStats, error) {
	header, err := r.archive.BlockHeader(ctx, blockNumber)
	var txs []*archive.Tx
	if err == nil {
		txs, err = r.archive.BlockReceipts(ctx, blockNumber)
	}
	switch {
	case errors.Is(err, archive.ErrNotFound):
		return receipttypes.BlockStats{}, receiptdb.ErrNotFound
	case err != nil:
		return receipttypes.BlockStats{}, archiveError(ctx, err, fmt.Sprintf("read block %d from the archive", blockNumber))
	}
	records := make([]receipttypes.ReceiptRecord, len(txs))
	for i, tx := range txs {
		records[i] = receipttypes.ReceiptRecord{TxHash: tx.Receipt.TxHash, Receipt: storeReceipt(tx)}
		if price := tx.Receipt.EffectiveGasPrice; price != nil {
			records[i].Reward = receiptmetrics.PriorityFee(price, header.BaseFee)
		}
	}
	stats := receiptmetrics.ComputeBlockStats(records, receiptmetrics.DefaultRewardPercentiles)
	stats.BaseFee = header.BaseFee
	return stats, nil
}

// LatestReceiptVersion is the highest block whose receipts are queryable.
func (r *ChainReader) LatestReceiptVersion() int64 { return r.receipts.LatestVersion() }

// ReceiptHead observes the highest block whose receipts are queryable.
func (r *ChainReader) ReceiptHead() tmutils.AtomicRecv[int64] { return r.receipts.Head() }

// TransactionByHash returns the transaction with hash and its place in the chain. It returns None when no executed
// block holds it.
func (r *ChainReader) TransactionByHash(ctx context.Context, hash common.Hash) (tmutils.Option[*receipttypes.Transaction], error) {
	stored, err := r.storedReceipt(ctx, hash)
	if err != nil {
		return tmutils.None[*receipttypes.Transaction](), err
	}
	if receipt, ok := stored.Get(); ok {
		return r.storedTransaction(ctx, receipt)
	}
	return r.archivedTransaction(ctx, hash)
}

// TransactionReceipt returns the receipt of the transaction with hash. It returns None when TransactionByHash does.
func (r *ChainReader) TransactionReceipt(ctx context.Context, hash common.Hash) (tmutils.Option[*receipttypes.Receipt], error) {
	stored, err := r.storedReceipt(ctx, hash)
	if err != nil {
		return tmutils.None[*receipttypes.Receipt](), err
	}
	if receipt, ok := stored.Get(); ok {
		return r.finalizedReceipt(ctx, receipt)
	}
	return r.archivedReceipt(ctx, hash)
}

// storedReceipt returns the receipt store's receipt for hash, or None when it holds none.
func (r *ChainReader) storedReceipt(ctx context.Context, hash common.Hash) (tmutils.Option[*evmtypes.Receipt], error) {
	receipt, err := r.receipts.GetReceipt(receiptContext(ctx), hash)
	switch {
	case errors.Is(err, receiptdb.ErrNotFound):
		return tmutils.None[*evmtypes.Receipt](), nil
	case err != nil:
		return tmutils.None[*evmtypes.Receipt](), fmt.Errorf("read transaction receipt: %w", err)
	case receipt == nil:
		return tmutils.None[*evmtypes.Receipt](), errors.New("receipt store returned a nil receipt")
	}
	return tmutils.Some(receipt), nil
}

// finalizedReceipt returns receipt with the hash of its block, or None when no executed block holds it.
func (r *ChainReader) finalizedReceipt(ctx context.Context, receipt *evmtypes.Receipt) (tmutils.Option[*receipttypes.Receipt], error) {
	found, err := r.receiptBlock(ctx, receipt)
	block, ok := found.Get()
	if err != nil || !ok {
		return tmutils.None[*receipttypes.Receipt](), err
	}
	return tmutils.Some(&receipttypes.Receipt{Receipt: receipt, BlockHash: block.Hash}), nil
}

// storedTransaction returns receipt's transaction as its block holds it, or None when that block is not executed.
func (r *ChainReader) storedTransaction(ctx context.Context, receipt *evmtypes.Receipt) (tmutils.Option[*receipttypes.Transaction], error) {
	found, err := r.receiptBlock(ctx, receipt)
	block, ok := found.Get()
	if err != nil || !ok {
		return tmutils.None[*receipttypes.Transaction](), err
	}
	tx, err := blockTransaction(block, receipt)
	if err != nil {
		return tmutils.None[*receipttypes.Transaction](), err
	}
	return tmutils.Some(&receipttypes.Transaction{
		Tx:          tx,
		Sender:      common.HexToAddress(receipt.From),
		Index:       receipt.TransactionIndex,
		BlockNumber: receipt.BlockNumber,
		BlockHash:   block.Hash,
		BlockTime:   block.Time,
	}), nil
}

// receiptBlock returns the block holding receipt's transaction, or None when that block is not executed.
func (r *ChainReader) receiptBlock(ctx context.Context, receipt *evmtypes.Receipt) (tmutils.Option[*abevm.EvmBlock], error) {
	height, ok := tmutils.SafeCast[int64](receipt.BlockNumber)
	if !ok {
		return tmutils.None[*abevm.EvmBlock](), fmt.Errorf("receipt block number %d exceeds int64", receipt.BlockNumber)
	}
	block, err := r.BlockByNumber(ctx, tmutils.Some(height))
	if err != nil {
		return tmutils.None[*abevm.EvmBlock](), fmt.Errorf("read receipt block %d: %w", height, err)
	}
	return block, nil
}

// blockTransaction decodes receipt's transaction from block, the block that holds it.
func blockTransaction(block *abevm.EvmBlock, receipt *evmtypes.Receipt) (*ethtypes.Transaction, error) {
	index := receipt.TransactionIndex
	if int(index) >= len(block.Txs) {
		return nil, fmt.Errorf("receipt transaction index %d exceeds block %d transaction count %d",
			index, receipt.BlockNumber, len(block.Txs))
	}
	tx := new(ethtypes.Transaction)
	if err := tx.UnmarshalBinary(block.Txs[index]); err != nil {
		return nil, fmt.Errorf("decode transaction at block %d index %d: %w", block.Height, index, err)
	}
	return tx, nil
}

// archivedReceipt returns the archive's receipt for hash, or None when there is no archive, or the archive holds none
// at or below the head.
func (r *ChainReader) archivedReceipt(ctx context.Context, hash common.Hash) (tmutils.Option[*receipttypes.Receipt], error) {
	if r.archive == nil {
		return tmutils.None[*receipttypes.Receipt](), nil
	}
	tx, err := r.archive.ReceiptByHash(ctx, hash)
	switch {
	case errors.Is(err, archive.ErrNotFound):
		return tmutils.None[*receipttypes.Receipt](), nil
	case err != nil:
		return tmutils.None[*receipttypes.Receipt](), archiveError(ctx, err, "read transaction receipt from history")
	case !r.executed(tx.Receipt.BlockNumber.Uint64()):
		return tmutils.None[*receipttypes.Receipt](), nil
	}
	return tmutils.Some(&receipttypes.Receipt{Receipt: storeReceipt(tx), BlockHash: tx.Receipt.BlockHash}), nil
}

// archivedTransaction returns the archive's transaction for hash, or None when there is no archive, or the archive
// holds none at or below the head.
func (r *ChainReader) archivedTransaction(ctx context.Context, hash common.Hash) (tmutils.Option[*receipttypes.Transaction], error) {
	if r.archive == nil {
		return tmutils.None[*receipttypes.Transaction](), nil
	}
	tx, err := r.archive.TransactionByHash(ctx, hash)
	switch {
	case errors.Is(err, archive.ErrNotFound):
		return tmutils.None[*receipttypes.Transaction](), nil
	case err != nil:
		return tmutils.None[*receipttypes.Transaction](), archiveError(ctx, err, "read transaction from history")
	case !r.executed(tx.BlockNumber):
		return tmutils.None[*receipttypes.Transaction](), nil
	}
	return tmutils.Some(&receipttypes.Transaction{
		Tx:          tx.Tx,
		Sender:      tx.Sender,
		Index:       tx.Index,
		BlockNumber: tx.BlockNumber,
		BlockHash:   tx.BlockHash,
		BlockTime:   time.Unix(0, tmutils.Clamp[int64](tx.BlockUnixNano)),
	}), nil
}

// storeReceipt returns the receipt of tx, as read from the archive, in the form the receipt store keeps it.
func storeReceipt(tx *archive.Tx) *evmtypes.Receipt {
	r := tx.Receipt
	stored := &evmtypes.Receipt{
		TxType:            uint32(r.Type),
		CumulativeGasUsed: r.CumulativeGasUsed,
		TxHashHex:         r.TxHash.Hex(),
		GasUsed:           r.GasUsed,
		BlockNumber:       r.BlockNumber.Uint64(),
		TransactionIndex:  tmutils.Clamp[uint32](r.TransactionIndex),
		Status:            tmutils.Clamp[uint32](r.Status),
		From:              tx.Sender.Hex(),
		LogsBloom:         append([]byte(nil), r.Bloom[:]...),
		// VmError stays empty: the archive does not record the error a failed transaction ran into.
	}
	if len(r.Logs) > 0 {
		// A stored receipt without logs reads back with nil logs.
		stored.Logs = evmtypes.NewLogsFromEth(r.Logs)
	}
	if r.EffectiveGasPrice != nil {
		stored.EffectiveGasPrice = r.EffectiveGasPrice.Uint64()
	}
	if to := tx.Tx.To(); to != nil {
		stored.To = to.Hex()
	}
	if r.ContractAddress != (common.Address{}) {
		stored.ContractAddress = r.ContractAddress.Hex()
	}
	return stored
}

// BlockByNumber returns the executed block at height, or the head block when height is None. A block above the head
// returns None; a non-positive height, and one neither this node nor the archive holds, fail with abevm.ErrPruned.
func (r *ChainReader) BlockByNumber(ctx context.Context, height tmutils.Option[int64]) (tmutils.Option[*abevm.EvmBlock], error) {
	head := r.head()
	number := height.Or(head)
	if number > head || (!height.IsPresent() && number <= 0) {
		return tmutils.None[*abevm.EvmBlock](), nil
	}
	found, err := r.storedBlock(number)
	if r.archive == nil || number <= 0 || !errors.Is(err, abevm.ErrPruned) {
		return found, err
	}
	archived, archiveErr := r.archive.BlockByNumber(ctx, tmutils.Clamp[uint64](number))
	return r.orArchived(ctx, found, err, archived, archiveErr)
}

// BlockByHash returns the executed block with hash, or None when neither this node nor the archive holds it.
func (r *ChainReader) BlockByHash(ctx context.Context, hash common.Hash) (tmutils.Option[*abevm.EvmBlock], error) {
	found, err := r.storedBlockByHash(hash)
	// This node answers an unknown or pruned block with None, and a block whose receipts it pruned with ErrPruned.
	if r.archive == nil || found.IsPresent() || (err != nil && !errors.Is(err, abevm.ErrPruned)) {
		return found, err
	}
	archived, archiveErr := r.archive.BlockByHash(ctx, hash)
	return r.orArchived(ctx, found, err, archived, archiveErr)
}

// EvmWaitForBlock waits until the block at height is executed and returns it. A negative height fails with
// abevm.ErrPruned.
func (r *ChainReader) EvmWaitForBlock(ctx context.Context, height int64) (*abevm.EvmBlock, error) {
	if height < 0 {
		return nil, abevm.ErrPruned
	}
	if _, err := r.receipts.Head().Wait(ctx, func(head int64) bool { return head >= height }); err != nil {
		return nil, err
	}
	found, err := r.BlockByNumber(ctx, tmutils.Some(height))
	if err != nil {
		return nil, err
	}
	block, ok := found.Get()
	if !ok {
		return nil, fmt.Errorf("block %d unavailable after waiting for receipt indexing", height)
	}
	return block, nil
}

// storedBlock returns the block at height, at or below the head, from the block store. It fails with abevm.ErrPruned
// when the block store or the receipt store no longer holds it.
func (r *ChainReader) storedBlock(height int64) (tmutils.Option[*abevm.EvmBlock], error) {
	pruned := &abevm.PrunedError{Height: height}
	n, ok := tmutils.SafeCast[types.RoadHeight](height)
	if !ok {
		return tmutils.None[*abevm.EvmBlock](), pruned
	}
	found, err := r.blocks.ReadBlock(n)
	switch {
	case errors.Is(err, types.ErrPruned):
		return tmutils.None[*abevm.EvmBlock](), pruned
	case err != nil:
		return tmutils.None[*abevm.EvmBlock](), fmt.Errorf("read block %d: %w", n, err)
	}
	block, ok := found.Get()
	if !ok {
		return tmutils.None[*abevm.EvmBlock](), pruned
	}
	return r.evmBlock(block)
}

// storedBlockByHash returns the block with hash from the block store, or None when it holds none.
func (r *ChainReader) storedBlockByHash(hash common.Hash) (tmutils.Option[*abevm.EvmBlock], error) {
	found, err := r.blocks.ReadBlockByHash(types.RoadBlockHeaderHash(hash))
	if err != nil {
		return tmutils.None[*abevm.EvmBlock](), fmt.Errorf("read block %s: %w", hash, err)
	}
	block, ok := found.Get()
	if !ok {
		return tmutils.None[*abevm.EvmBlock](), nil
	}
	return r.evmBlock(block)
}

// evmBlock returns block with the transactions it executed, in execution order, or None when it is above the head.
// It fails with abevm.ErrPruned when the receipt store no longer holds the block.
func (r *ChainReader) evmBlock(block *types.RoadBlock) (tmutils.Option[*abevm.EvmBlock], error) {
	header := block.Header()
	height, ok := tmutils.SafeCast[int64](header.Height())
	if !ok {
		return tmutils.None[*abevm.EvmBlock](), fmt.Errorf("invalid block height %d", header.Height())
	}
	if height > r.head() {
		return tmutils.None[*abevm.EvmBlock](), nil
	}
	found, err := r.receipts.GetBlockTxHashes(height)
	if err != nil {
		return tmutils.None[*abevm.EvmBlock](), err
	}
	hashes, ok := found.Get()
	if !ok {
		return tmutils.None[*abevm.EvmBlock](), &abevm.PrunedError{Height: height}
	}
	// The block holds every transaction its lanes carried, including the ones it did not execute.
	byHash := make(map[common.Hash]abevm.RawTx, len(hashes))
	for _, lane := range block.LaneBlocks() {
		for _, raw := range lane.Payload().Txs() {
			byHash[abevm.RawTx(raw).Hash()] = raw
		}
	}
	txs := make([]abevm.RawTx, len(hashes))
	for i, hash := range hashes {
		raw, ok := byHash[hash]
		if !ok {
			return tmutils.None[*abevm.EvmBlock](), fmt.Errorf("receipt transaction %s is missing from road block %d", hash, header.Height())
		}
		txs[i] = raw
	}
	return tmutils.Some(&abevm.EvmBlock{
		Hash:       common.Hash(header.Hash()),
		ParentHash: common.Hash(header.ParentHash().Or(types.RoadBlockHeaderHash{})),
		Height:     header.Height(),
		Time:       header.Timestamp(),
		Txs:        txs,
	}), nil
}

// orArchived returns the block the archive read returned with archiveErr, or found and err, this node's own answer,
// when the archive holds no such block at or below the head.
func (r *ChainReader) orArchived(
	ctx context.Context,
	found tmutils.Option[*abevm.EvmBlock],
	err error,
	archived *archive.Block,
	archiveErr error,
) (tmutils.Option[*abevm.EvmBlock], error) {
	switch {
	case errors.Is(archiveErr, archive.ErrNotFound):
		return found, err
	case archiveErr != nil:
		return tmutils.None[*abevm.EvmBlock](), archiveError(ctx, archiveErr, "read the block from the archive")
	case !r.executed(archived.Number):
		return found, err
	}
	return tmutils.Some(evmBlockOf(archived)), nil
}

// evmBlockOf returns block, as read from the archive, in the form this node serves it.
func evmBlockOf(block *archive.Block) *abevm.EvmBlock {
	txs := make([]abevm.RawTx, len(block.Txs))
	for i, tx := range block.Txs {
		txs[i] = tx
	}
	return &abevm.EvmBlock{
		ParentHash: block.ParentHash,
		Hash:       block.Hash,
		Height:     types.RoadHeight(block.Number),
		Time:       time.Unix(0, tmutils.Clamp[int64](block.UnixNano)),
		Txs:        txs,
	}
}

// FilterLogs returns the logs in [fromBlock, toBlock] that crit matches, charging budget per matched log; nil
// disables query caps. The blocks below the receipt store's retention floor are read from the archive. A block
// neither holds fails it with receiptdb.ErrLogRangePruned or receiptdb.ErrLogRangeNotIndexed.
func (r *ChainReader) FilterLogs(
	ctx context.Context,
	fromBlock uint64,
	toBlock uint64,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	if floor := r.retentionFloor(); r.archive != nil && floor > 0 && fromBlock < floor {
		return r.logsFromBelowFloor(ctx, fromBlock, toBlock, crit, budget)
	}
	return r.storedLogs(ctx, fromBlock, toBlock, crit, budget)
}

// EarliestBlock returns the lowest block whose receipts and logs this reader serves: the archive's first block when
// the archive starts below the receipt store's retention floor, and that floor otherwise. It returns 0 when the
// receipt store has pruned no block.
func (r *ChainReader) EarliestBlock(ctx context.Context) uint64 {
	floor := r.retentionFloor()
	if r.archive == nil || floor == 0 {
		return floor
	}
	if first, ok := r.archiveFirstBlock(ctx); ok && first < floor {
		return first
	}
	return floor
}

// logsFromBelowFloor returns the logs in [fromBlock, toBlock] for a range that starts below the retention floor:
// from the archive up to its head, and from the receipt store above it.
func (r *ChainReader) logsFromBelowFloor(
	ctx context.Context,
	fromBlock, toBlock uint64,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	// The archive's head trails the receipt store's, so the store must still hold every block above it.
	head := r.archive.LatestBlock()
	if toBlock <= head {
		return r.archivedLogs(ctx, fromBlock, toBlock, crit, budget)
	}
	// fromBlock is at or below head once the floor is at most head+1, as the floor is above fromBlock.
	if floor := r.retentionFloor(); floor > head+1 {
		return nil, fmt.Errorf("%w: blocks %d through %d are neither archived nor retained",
			receiptdb.ErrLogRangeNotIndexed, head+1, floor-1)
	}
	older, err := r.archivedLogs(ctx, fromBlock, head, crit, budget)
	if err != nil {
		return nil, err
	}
	newer, err := r.storedLogs(ctx, head+1, toBlock, crit, budget)
	if err != nil {
		return nil, err
	}
	return append(older, newer...), nil
}

// storedLogs returns the logs in [fromBlock, toBlock] the receipt store holds that crit matches.
func (r *ChainReader) storedLogs(
	ctx context.Context,
	fromBlock, toBlock uint64,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	logs, err := r.receipts.FilterLogs(receiptContext(ctx), fromBlock, toBlock, crit, budget)
	if err != nil {
		return nil, fmt.Errorf("filter logs: %w", err)
	}
	// The store clamps to the retention floor it sees at read time. A floor that rose since the caller resolved the
	// range means the answer covers less than asked.
	if floor := r.retentionFloor(); floor > 0 && fromBlock < floor {
		return nil, fmt.Errorf("%w: block %d; earliest available block is %d", receiptdb.ErrLogRangePruned, fromBlock, floor)
	}
	return logs, nil
}

// archivedLogs returns the logs in [fromBlock, toBlock] the archive holds that crit matches, charging each to budget.
func (r *ChainReader) archivedLogs(
	ctx context.Context,
	fromBlock, toBlock uint64,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	var logs []*ethtypes.Log
	// The budget's error is kept apart from the read's, so the caller sees the budget's message as the receipt store
	// reports it.
	var budgetErr error
	err := r.archive.FilterLogs(ctx, fromBlock, toBlock, crit, func(lg *ethtypes.Log) error {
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

// archiveFirstBlock returns the archive's first block and whether it is known.
func (r *ChainReader) archiveFirstBlock(ctx context.Context) (uint64, bool) {
	// Not bound to ctx: a request that ends during the read must not fail it for the requests after.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), archiveFirstBlockTimeout)
	defer cancel()
	first, err := r.archive.FirstBlock(readCtx)
	if err != nil || first == 0 {
		return 0, false
	}
	return first, true
}

// retentionFloor returns the lowest block the receipt store holds, or 0 when it has pruned none.
func (r *ChainReader) retentionFloor() uint64 {
	return tmutils.Clamp[uint64](r.receipts.EarliestVersion())
}

// head returns the highest block this node has executed and indexed the receipts of.
func (r *ChainReader) head() int64 { return r.receipts.Head().Load() }

// executed reports whether block number is at or below the head.
func (r *ChainReader) executed(number uint64) bool {
	// The archive can hold blocks above the head, which a restarted node has yet to execute again.
	return number <= tmutils.Clamp[uint64](r.head())
}

// receiptContext returns ctx as the receipt store reads it.
func receiptContext(ctx context.Context) sdk.Context {
	return sdk.Context{}.WithContext(ctx)
}

// archiveError returns err, the failure of the archive read named by what under ctx, as this node reports it: the
// request's own error once the request has ended.
func archiveError(ctx context.Context, err error, what string) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		// A read cut short by the request can fail with a connection error rather than the request's own.
		return ctxErr
	}
	return fmt.Errorf("%s: %w", what, err)
}
