package littidx

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	errorutils "github.com/sei-protocol/sei-chain/sei-db/common/errors"
	dbtypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const (
	blockHeaderKeyPrefix = 'b'
	blockHashKeyPrefix   = 'h'
)

func blockHeaderKey(height abevm.EvmHeight) []byte {
	return append([]byte{blockHeaderKeyPrefix}, encodeBlockNumber(uint64(height))...)
}

func blockHashKey(hash common.Hash) []byte {
	return append([]byte{blockHashKeyPrefix}, hash[:]...)
}

// GetBlockHeader returns the retained EVM header at height, or None when absent or pruned.
func (s *littReceiptStore) GetBlockHeader(ctx context.Context, height abevm.EvmHeight) (utils.Option[abevm.EvmBlockHeader], error) {
	none := utils.None[abevm.EvmBlockHeader]()
	if err := ctx.Err(); err != nil {
		return none, err
	}
	if !s.retainsBlock(height) {
		return none, nil
	}
	raw, err := s.index.Get(blockHeaderKey(height))
	if errorutils.IsNotFound(err) {
		return none, nil
	}
	if err != nil {
		return none, err
	}
	block, err := receiptdb.DecodeBlockHeader(raw)
	if err != nil {
		return none, err
	}
	if block.Height != height {
		return none, fmt.Errorf("EVM block header height %d does not match key %d", block.Height, height)
	}
	if err := ctx.Err(); err != nil {
		return none, err
	}
	return utils.Some(block), nil
}

// GetBlockHeaderByHash returns the retained EVM header with hash, or None when absent or pruned.
func (s *littReceiptStore) GetBlockHeaderByHash(ctx context.Context, hash common.Hash) (utils.Option[abevm.EvmBlockHeader], error) {
	none := utils.None[abevm.EvmBlockHeader]()
	if err := ctx.Err(); err != nil {
		return none, err
	}
	raw, err := s.index.Get(blockHashKey(hash))
	if errorutils.IsNotFound(err) {
		return none, nil
	}
	if err != nil {
		return none, err
	}
	height, err := decodeBlockHashHeight(raw)
	if err != nil {
		return none, err
	}
	found, err := s.GetBlockHeader(ctx, height)
	if err != nil {
		return none, err
	}
	if block, ok := found.Get(); ok && block.Hash() != hash {
		return none, fmt.Errorf("EVM block hash index %s does not match the header at %d", hash, height)
	}
	return found, nil
}

func (s *littReceiptStore) GetBlockHeaderWithTxHashes(ctx context.Context, height abevm.EvmHeight) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	found, err := s.GetBlockHeader(ctx, height)
	return s.withTxHashes(ctx, found, err)
}

func (s *littReceiptStore) GetBlockHeaderWithTxHashesByHash(ctx context.Context, hash common.Hash) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	found, err := s.GetBlockHeaderByHash(ctx, hash)
	return s.withTxHashes(ctx, found, err)
}

func (s *littReceiptStore) withTxHashes(ctx context.Context, found utils.Option[abevm.EvmBlockHeader], err error) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	none := utils.None[receiptdb.EvmBlockHeaderWithTxHashes]()
	header, ok := found.Get()
	if err != nil || !ok {
		return none, err
	}
	hashes, err := s.getBlockTxHashes(header.Height)
	if err != nil {
		return none, err
	}
	ordered, ok := hashes.Get()
	if !ok {
		return none, &receiptdb.PrunedError{Height: header.Height}
	}
	stats, err := s.GetBlockStats(ctx, header.Height)
	if errors.Is(err, receiptdb.ErrNotFound) {
		return none, &receiptdb.PrunedError{Height: header.Height}
	}
	if err != nil {
		return none, fmt.Errorf("read stats for EVM block %d: %w", header.Height, err)
	}
	if uint64(len(ordered)) != uint64(stats.TxCount) { //nolint:gosec // Slice length is non-negative.
		return none, fmt.Errorf("EVM block %d lists %d transactions but holds %d hashes", header.Height, stats.TxCount, len(ordered))
	}
	if err := receiptdb.ValidateBlockTxBytes(header.Height, len(ordered), stats.TxBytes); err != nil {
		return none, err
	}
	if err := ctx.Err(); err != nil {
		return none, err
	}
	return utils.Some(receiptdb.EvmBlockHeaderWithTxHashes{
		EvmBlockHeader: header, TxHashes: ordered, TxBytes: stats.TxBytes,
	}), nil
}

func decodeBlockHashHeight(raw []byte) (abevm.EvmHeight, error) {
	if len(raw) != blockNumLen {
		return 0, fmt.Errorf("EVM block hash index has %d bytes, want %d", len(raw), blockNumLen)
	}
	return abevm.EvmHeight(decodeBlockNumber(raw)), nil
}

func stageBlockHeader(batch dbtypes.Batch, block abevm.EvmBlockHeader) error {
	raw, err := receiptdb.EncodeBlockHeader(block)
	if err != nil {
		return err
	}
	if err := batch.Set(blockHeaderKey(block.Height), raw); err != nil {
		return err
	}
	return batch.Set(blockHashKey(block.Hash()), encodeBlockNumber(uint64(block.Height)))
}

// deleteBlockHeaders removes headers and their hash index entries within the supplied height-key range.
func deleteBlockHeaders(index dbtypes.KeyValueDB, lower, upper []byte) error {
	it, err := index.NewIter(&dbtypes.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		return err
	}
	defer func() { _ = it.Close() }()
	if !it.Valid() {
		return it.Error()
	}
	batch := index.NewBatch()
	defer func() { _ = batch.Close() }()
	for ; it.Valid(); it.Next() {
		block, err := receiptdb.DecodeBlockHeader(it.Value())
		if err != nil {
			return err
		}
		hashKey := blockHashKey(block.Hash())
		raw, err := index.Get(hashKey)
		if err != nil && !errorutils.IsNotFound(err) {
			return err
		}
		if err == nil {
			height, err := decodeBlockHashHeight(raw)
			if err != nil {
				return err
			}
			if height == block.Height {
				if err := batch.Delete(hashKey); err != nil {
					return err
				}
			}
		}
		if err := batch.Delete(it.Key()); err != nil {
			return err
		}
	}
	if err := it.Error(); err != nil {
		return err
	}
	return batch.Commit(dbtypes.WriteOptions{})
}
