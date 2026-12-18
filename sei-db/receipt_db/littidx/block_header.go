package littidx

import (
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/rlp"

	"github.com/ethereum/go-ethereum/common"
	errorutils "github.com/sei-protocol/sei-chain/sei-db/common/errors"
	dbtypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const (
	blockHeaderKeyPrefix = 'b'
	blockHashKeyPrefix   = 'h'
)

func blockHeaderKey(height uint64) []byte {
	return append([]byte{blockHeaderKeyPrefix}, encodeBlockNumber(height)...)
}

func blockHashKey(hash common.Hash) []byte {
	return append([]byte{blockHashKeyPrefix}, hash[:]...)
}

// GetBlockHeader returns the retained EVM header at height, or None when absent or pruned.
func (s *littReceiptStore) GetBlockHeader(
	ctx context.Context,
	height uint64,
) (utils.Option[receiptdb.BlockHeader], error) {
	none := utils.None[receiptdb.BlockHeader]()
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
	block, err := decodeBlockHeader(raw)
	if err != nil {
		return none, err
	}
	if block.Number != height {
		return none, fmt.Errorf("EVM block header height %d does not match key %d", block.Number, height)
	}
	if err := ctx.Err(); err != nil {
		return none, err
	}
	return utils.Some(block), nil
}

// GetBlockHeaderByHash returns the retained EVM header with hash, or None when absent or pruned.
func (s *littReceiptStore) GetBlockHeaderByHash(
	ctx context.Context,
	hash common.Hash,
) (utils.Option[receiptdb.BlockHeader], error) {
	none := utils.None[receiptdb.BlockHeader]()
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
	if block, ok := found.Get(); ok && block.Hash != hash {
		return none, fmt.Errorf("EVM block hash index %s does not match the header at %d", hash, height)
	}
	return found, nil
}

func decodeBlockHashHeight(raw []byte) (uint64, error) {
	if len(raw) != blockNumLen {
		return 0, fmt.Errorf("EVM block hash index has %d bytes, want %d", len(raw), blockNumLen)
	}
	return decodeBlockNumber(raw), nil
}

func stageBlockHeader(batch dbtypes.Batch, block receiptdb.BlockHeader) error {
	raw, err := rlp.EncodeToBytes(block)
	if err != nil {
		return err
	}
	if err := batch.Set(blockHeaderKey(block.Number), raw); err != nil {
		return err
	}
	return batch.Set(blockHashKey(block.Hash), encodeBlockNumber(block.Number))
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
		block, err := decodeBlockHeader(it.Value())
		if err != nil {
			return err
		}
		hashKey := blockHashKey(block.Hash)
		raw, err := index.Get(hashKey)
		if err != nil && !errorutils.IsNotFound(err) {
			return err
		}
		if err == nil {
			height, err := decodeBlockHashHeight(raw)
			if err != nil {
				return err
			}
			if height == block.Number {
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

func decodeBlockHeader(raw []byte) (receiptdb.BlockHeader, error) {
	var header receiptdb.BlockHeader
	err := rlp.DecodeBytes(raw, &header)
	return header, err
}
