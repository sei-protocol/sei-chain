package bootstrap

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var _ BlockView = (*blockView)(nil)

// blockView reads the blocks in a read view's range, from the block store or the archive.
type blockView struct {
	firstBlockHeight uint64
	lastBlockHeight  uint64
	blocks           *blockstore.Store
	// receipts supplies the transactions each stored block executed.
	receipts receiptdb.GigaReceiptStore
	// archive is nil when no archive is configured.
	archive archive.ArchivalReader
}

func (v *blockView) BlockByNumber(ctx context.Context, height uint64) (*abevm.EvmBlock, error) {
	if height == 0 {
		return nil, errors.New("read block 0: block 0 does not exist")
	}
	if err := checkViewRange(v.firstBlockHeight, v.lastBlockHeight, height); err != nil {
		return nil, fmt.Errorf("read block %d: %w", height, err)
	}
	stored, err := v.storedBlock(height)
	if err != nil {
		return nil, fmt.Errorf("read block %d: %w", height, err)
	}
	if block, ok := stored.Get(); ok {
		return block, nil
	}
	if v.archive == nil {
		return nil, fmt.Errorf("block %d is held neither by the local stores nor by the archive", height)
	}
	archived, err := v.archive.BlockByNumber(ctx, height)
	if err != nil {
		return nil, archiveError(ctx, err, fmt.Sprintf("read block %d from the archive", height))
	}
	block := evmBlockOf(archived)
	block.Execution = utils.None[abevm.BlockExecution]()
	return block, nil
}

func (v *blockView) BlockByHash(ctx context.Context, hash common.Hash) (utils.Option[*abevm.EvmBlock], error) {
	found, err := v.blocks.ReadBlockByHash(types.RoadBlockHeaderHash(hash))
	if err != nil {
		return utils.None[*abevm.EvmBlock](), fmt.Errorf("read block %s: %w", hash, err)
	}
	if stored, ok := found.Get(); ok {
		height := uint64(stored.Header().Height())
		if checkViewRange(v.firstBlockHeight, v.lastBlockHeight, height) != nil {
			return utils.None[*abevm.EvmBlock](), nil
		}
		// The receipt store may no longer hold the block's transactions, which BlockByNumber() then reads from
		// the archive.
		block, err := v.BlockByNumber(ctx, height)
		if err != nil {
			return utils.None[*abevm.EvmBlock](), fmt.Errorf("read block %s: %w", hash, err)
		}
		return utils.Some(block), nil
	}
	if v.archive == nil {
		return utils.None[*abevm.EvmBlock](), nil
	}
	archived, err := v.archive.BlockByHash(ctx, hash)
	switch {
	case errors.Is(err, archive.ErrNotFound):
		return utils.None[*abevm.EvmBlock](), nil
	case err != nil:
		return utils.None[*abevm.EvmBlock](), archiveError(ctx, err,
			fmt.Sprintf("read block %s from the archive", hash))
	case checkViewRange(v.firstBlockHeight, v.lastBlockHeight, archived.Number) != nil:
		return utils.None[*abevm.EvmBlock](), nil
	}
	block := evmBlockOf(archived)
	block.Execution = utils.None[abevm.BlockExecution]()
	return utils.Some(block), nil
}

// storedBlock returns the block at height with the transactions it executed, in execution order, or None when the
// block store or the receipt store does not hold it.
func (v *blockView) storedBlock(height uint64) (utils.Option[*abevm.EvmBlock], error) {
	found, err := v.blocks.ReadBlock(types.RoadHeight(height))
	switch {
	case errors.Is(err, types.ErrPruned):
		return utils.None[*abevm.EvmBlock](), nil
	case err != nil:
		return utils.None[*abevm.EvmBlock](), fmt.Errorf("read the block store: %w", err)
	}
	block, ok := found.Get()
	if !ok {
		return utils.None[*abevm.EvmBlock](), nil
	}
	foundHashes, err := v.receipts.GetBlockTxHashes(height)
	if err != nil {
		return utils.None[*abevm.EvmBlock](), fmt.Errorf("read the transaction hashes: %w", err)
	}
	hashes, ok := foundHashes.Get()
	if !ok {
		return utils.None[*abevm.EvmBlock](), nil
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
			return utils.None[*abevm.EvmBlock](), fmt.Errorf(
				"receipt transaction %s is missing from road block number %d", hash, height)
		}
		txs[i] = raw
	}
	return utils.Some(&abevm.EvmBlock{
		Hash:       common.Hash(block.Header().Hash()),
		ParentHash: common.Hash(block.Header().ParentHash().Or(types.RoadBlockHeaderHash{})),
		Height:     block.Header().Height(),
		Time:       block.Header().Timestamp(),
		Txs:        txs,
	}), nil
}
