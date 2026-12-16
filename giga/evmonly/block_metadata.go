package evmonly

import (
	"context"

	"github.com/ethereum/go-ethereum/common"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// GetBlockMetadata returns the stored header at height, if present.
func (s *MemoryReceiptStore) GetBlockMetadata(ctx context.Context, height abevm.EvmHeight) (utils.Option[abevm.EvmBlockHeader], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return utils.None[abevm.EvmBlockHeader](), err
	}
	return s.blockMetadata(height), nil
}

// GetBlockMetadataByHash returns the stored header with hash, if present.
func (s *MemoryReceiptStore) GetBlockMetadataByHash(ctx context.Context, hash common.Hash) (utils.Option[abevm.EvmBlockHeader], error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return utils.None[abevm.EvmBlockHeader](), err
	}
	return s.blockMetadata(s.headerHeights[hash]), nil
}

func (s *MemoryReceiptStore) blockMetadata(height abevm.EvmHeight) utils.Option[abevm.EvmBlockHeader] {
	if height < utils.Clamp[abevm.EvmHeight](s.earliestVersion) || height > s.latestVersion.Load() {
		return utils.None[abevm.EvmBlockHeader]()
	}
	return utils.MapAt(s.headers, height)
}
