package evmonly

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// ExecutePreparedRoadBlock executes a RoadBlock and schedules one state commit at its RoadHeight.
func (e *Executor) ExecutePreparedRoadBlock(ctx context.Context, req PreparedBlock) (uint64, error) {
	if req.Context.RoadHeight == 0 || req.Context.RoadHeight > math.MaxInt64 {
		return 0, fmt.Errorf("RoadBlock height %d must be positive and fit in int64", req.Context.RoadHeight)
	}
	if err := validateBlockContext(e.chainConfig(req.Context), req.Context); err != nil {
		return 0, err
	}
	result, err := e.executePreparedBlockWithStore(ctx, req, true)
	if err != nil {
		return 0, err
	}
	defer result.Release()
	return result.GasUsed, nil
}

func (e *Executor) executeSingleBlock(ctx context.Context, ordered OrderedBlock, source StateReader) ([]finalizedBlock, *BlockResult, error) {
	result, err := e.executeOrderedBlock(ctx, ordered, source)
	if err != nil {
		return nil, nil, err
	}
	block, err := finalizeBlock(ordered, result)
	if err != nil {
		result.Release()
		return nil, nil, fmt.Errorf("finalize EVM block %d: %w", ordered.Context.Number, err)
	}
	logRejectedTxs(ctx, ordered.Context, ordered.Txs, result)
	return []finalizedBlock{block}, result, nil
}

func (e *Executor) executeRoadChunks(ctx context.Context, req PreparedBlock, source StateReader) ([]finalizedBlock, *BlockResult, error) {
	var chunks [][]abevm.EvmTx
	if req.TxsOrdered {
		chunks = abevm.ChunkTxs(req.Txs, req.Context.GasLimit)
	} else {
		chunks = abevm.CanonicalOrder{
			BaseFee: req.Context.BaseFee, GasLimit: req.Context.GasLimit,
			GetNonce: source.GetNonce, Txs: req.Txs,
		}.Chunk()
	}
	first := req.Context.Number
	if abevm.EvmHeight(len(chunks)-1) > math.MaxInt64-first { //nolint:gosec // Chunk always returns at least one chunk.
		return nil, nil, fmt.Errorf("EVM chunk heights starting at %d exceed int64", first)
	}
	if len(chunks) == 1 {
		blocks, result, err := e.executeSingleBlock(ctx, OrderedBlock{Context: req.Context, Txs: chunks[0]}, source)
		if err == nil {
			recordOCCStats(ctx, len(req.Txs), result.OCCStats)
			recordTxExecutionStats(ctx, result.Txs)
		}
		return blocks, result, err
	}

	blocks := make([]finalizedBlock, 0, len(chunks))
	road := &BlockResult{}
	block := req.Context
	for i, txs := range chunks {
		block.Number = first + abevm.EvmHeight(i)
		block.BlockHash = roadChunkHash(req.Context.BlockHash, block.Number)
		chunkSource := newPendingOverlay(source, &road.ChangeSet)
		finalized, err := e.executeRoadChunk(ctx, OrderedBlock{Context: block, Txs: txs}, chunkSource, i == 0, i == len(chunks)-1)
		if err != nil {
			return nil, nil, fmt.Errorf("execute EVM chunk %d: %w", block.Number, err)
		}
		if finalized.gasUsed > math.MaxUint64-road.GasUsed {
			return nil, nil, fmt.Errorf("RoadBlock %d gas used exceeds uint64", block.RoadHeight)
		}
		road.GasUsed += finalized.gasUsed
		mergeChangeSet(&road.ChangeSet, finalized.changes)
		blocks = append(blocks, finalized)
		block.ParentHash = block.BlockHash
	}
	return blocks, road, nil
}

// roadChunkHash identifies an EVM chunk before execution. Replace it when AppProposal
// finalizes native EVM header hashes.
func roadChunkHash(roadHash common.Hash, height abevm.EvmHeight) common.Hash {
	return crypto.Keccak256Hash([]byte("autobahn/evm-chunk/v1"), roadHash[:], binary.BigEndian.AppendUint64(nil, uint64(height)))
}

func (e *Executor) executeRoadChunk(ctx context.Context, block OrderedBlock, source StateReader, first, last bool) (finalizedBlock, error) {
	var start StateChangeSet
	var err error
	if first {
		start, err = e.runBlockStart(block.Context, source, false)
	} else {
		start, err = e.parentHashChanges(block.Context, source)
	}
	if err != nil {
		return finalizedBlock{}, err
	}
	result, err := e.executeBlockTxs(ctx, block, newPendingOverlay(source, &start), &start)
	if err != nil {
		return finalizedBlock{}, err
	}
	defer result.Release()
	mergeEarlierChangeSet(&result.ChangeSet, start)
	if last {
		if err := e.runEndBlockers(block.Context, source, result); err != nil {
			return finalizedBlock{}, err
		}
	}
	recordOCCStats(ctx, len(block.Txs), result.OCCStats)
	recordTxExecutionStats(ctx, result.Txs)
	logRejectedTxs(ctx, block.Context, block.Txs, result)
	return finalizeBlock(block, result)
}

// roadReceipts assigns RoadBlock-wide indexes for the app hash without modifying EVM receipts.
func roadReceipts(blocks []finalizedBlock) ethtypes.Receipts {
	if len(blocks) == 1 {
		return blocks[0].receipts
	}
	var receipts ethtypes.Receipts
	for _, block := range blocks {
		for _, receipt := range block.receipts {
			indexed := *receipt
			indexed.TransactionIndex = uint(len(receipts)) //nolint:gosec // the slice length is non-negative.
			receipts = append(receipts, &indexed)
		}
	}
	return receipts
}
