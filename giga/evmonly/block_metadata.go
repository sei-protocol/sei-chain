package evmonly

import (
	"context"

	"github.com/ethereum/go-ethereum/common"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// GetBlockMetadata returns an independently owned copy of a retained block's metadata.
func (s *MemoryReceiptStore) GetBlockMetadata(ctx context.Context, height abevm.EvmHeight) (utils.Option[receiptdb.BlockMetadata], error) {
	if err := ctx.Err(); err != nil {
		return utils.None[receiptdb.BlockMetadata](), err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.blockMetadata(height), nil
}

// GetBlockMetadataByHash returns a retained block's metadata by its served EVM block hash.
func (s *MemoryReceiptStore) GetBlockMetadataByHash(ctx context.Context, hash common.Hash) (utils.Option[receiptdb.BlockMetadata], error) {
	if err := ctx.Err(); err != nil {
		return utils.None[receiptdb.BlockMetadata](), err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	height, ok := s.blockHeights[hash]
	if !ok {
		return utils.None[receiptdb.BlockMetadata](), nil
	}
	return s.blockMetadata(height), nil
}

func (s *MemoryReceiptStore) blockMetadata(height abevm.EvmHeight) utils.Option[receiptdb.BlockMetadata] {
	if height < s.earliestVersion || height > s.LatestVersion() {
		return utils.None[receiptdb.BlockMetadata]()
	}
	block, ok := s.blocks[height]
	if !ok {
		return utils.None[receiptdb.BlockMetadata]()
	}
	return utils.Some(block.metadata)
}
