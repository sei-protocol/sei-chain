package littidx

import (
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	errorutils "github.com/sei-protocol/sei-chain/sei-db/common/errors"
	dbtypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const (
	blockMetadataKeyPrefix = 'b'
	blockHashKeyPrefix     = 'h'
)

func blockMetadataKey(height abevm.EvmHeight) []byte {
	return append([]byte{blockMetadataKeyPrefix}, encodeBlockNumber(uint64(height))...)
}

func blockHashKey(hash common.Hash) []byte {
	return append([]byte{blockHashKeyPrefix}, hash[:]...)
}

// GetBlockMetadata returns a retained block's metadata, or None when absent or pruned.
func (s *littReceiptStore) GetBlockMetadata(ctx context.Context, height abevm.EvmHeight) (utils.Option[abevm.EvmBlockHeader], error) {
	none := utils.None[abevm.EvmBlockHeader]()
	if err := ctx.Err(); err != nil {
		return none, err
	}
	if !s.retainsBlock(uint64(height)) {
		return none, nil
	}
	raw, err := s.index.Get(blockMetadataKey(height))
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
		return none, fmt.Errorf("EVM block metadata height %d does not match key %d", block.Height, height)
	}
	if err := ctx.Err(); err != nil {
		return none, err
	}
	return utils.Some(block), nil
}

// GetBlockMetadataByHash returns a retained block's metadata by its served EVM block hash.
func (s *littReceiptStore) GetBlockMetadataByHash(ctx context.Context, hash common.Hash) (utils.Option[abevm.EvmBlockHeader], error) {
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
	found, err := s.GetBlockMetadata(ctx, height)
	if err != nil {
		return none, err
	}
	if block, ok := found.Get(); ok && block.Hash() != hash {
		return none, fmt.Errorf("EVM block hash index %s does not match metadata at %d", hash, height)
	}
	return found, nil
}

func decodeBlockHashHeight(raw []byte) (abevm.EvmHeight, error) {
	if len(raw) != blockNumLen {
		return 0, fmt.Errorf("EVM block hash index has %d bytes, want %d", len(raw), blockNumLen)
	}
	return abevm.EvmHeight(decodeBlockNumber(raw)), nil
}

func stageBlockMetadata(batch dbtypes.Batch, block abevm.EvmBlockHeader) error {
	raw, err := receiptdb.EncodeBlockHeader(block)
	if err != nil {
		return err
	}
	if err := batch.Set(blockMetadataKey(block.Height), raw); err != nil {
		return err
	}
	return batch.Set(blockHashKey(block.Hash()), encodeBlockNumber(uint64(block.Height)))
}

// deleteBlockMetadata removes metadata and its hash aliases within the supplied height-key range.
func deleteBlockMetadata(index dbtypes.KeyValueDB, lower, upper []byte) error {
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
