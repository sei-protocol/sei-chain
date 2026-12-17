package evmonly

import (
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// GetBlockHeader returns the stored header at height, if present.
func (s *MemoryReceiptStore) GetBlockHeader(ctx context.Context, height abevm.EvmHeight) (utils.Option[abevm.EvmBlockHeader], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return utils.None[abevm.EvmBlockHeader](), err
	}
	return s.blockHeader(height), nil
}

// GetBlockHeaderByHash returns the stored header with hash, if present.
func (s *MemoryReceiptStore) GetBlockHeaderByHash(ctx context.Context, hash common.Hash) (utils.Option[abevm.EvmBlockHeader], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return utils.None[abevm.EvmBlockHeader](), err
	}
	return s.blockHeader(s.headerHeights[hash]), nil
}

func (s *MemoryReceiptStore) blockHeader(height abevm.EvmHeight) utils.Option[abevm.EvmBlockHeader] {
	if height < s.earliestVersion || height > s.latestVersion.Load() {
		return utils.None[abevm.EvmBlockHeader]()
	}
	return utils.MapAt(s.headers, height)
}

func (s *MemoryReceiptStore) GetBlockHeaderWithTxHashes(ctx context.Context, height abevm.EvmHeight) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.blockHeaderWithTxHashes(ctx, height)
}

func (s *MemoryReceiptStore) GetBlockHeaderWithTxHashesByHash(ctx context.Context, hash common.Hash) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.blockHeaderWithTxHashes(ctx, s.headerHeights[hash])
}

func (s *MemoryReceiptStore) blockHeaderWithTxHashes(ctx context.Context, height abevm.EvmHeight) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	if err := ctx.Err(); err != nil {
		return utils.None[receiptdb.EvmBlockHeaderWithTxHashes](), err
	}
	header, ok := s.blockHeader(height).Get()
	if !ok {
		return utils.None[receiptdb.EvmBlockHeaderWithTxHashes](), nil
	}
	stats, ok := s.blockStats[height]
	if !ok {
		return utils.None[receiptdb.EvmBlockHeaderWithTxHashes](), fmt.Errorf("read stats for EVM block %d: %w", height, receiptdb.ErrBlockStatsNotSupported)
	}
	hashes := executionOrder(s.blocks[height])
	if err := receiptdb.ValidateBlockTxBytes(height, len(hashes), stats.TxBytes); err != nil {
		return utils.None[receiptdb.EvmBlockHeaderWithTxHashes](), err
	}
	return utils.Some(receiptdb.EvmBlockHeaderWithTxHashes{
		EvmBlockHeader: header,
		TxHashes:       hashes,
		TxBytes:        stats.TxBytes,
	}), nil
}
