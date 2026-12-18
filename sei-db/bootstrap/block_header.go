package bootstrap

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// BlockMetadata holds a finalized header and optionally its transaction hashes.
type BlockMetadata struct {
	receiptdb.BlockHeader
	TxHashes []common.Hash
}

// BlockMetadataByNumber reads the metadata at height, using the indexed head when omitted.
func (r *ChainReader) BlockMetadataByNumber(ctx context.Context, height utils.Option[int64], withHashes bool) (utils.Option[BlockMetadata], error) {
	head := r.head()
	number := height.Or(head)
	none := utils.None[BlockMetadata]()
	if number > head || (!height.IsPresent() && number <= 0) {
		return none, nil
	}
	if number <= 0 {
		return none, &abevm.PrunedError{Height: number}
	}
	found, err := r.receipts.GetBlockHeader(ctx, uint64(number)) //nolint:gosec // number is positive.
	if err != nil {
		return none, err
	}
	return r.readBlockMetadata(ctx, found, withHashes,
		func() (utils.Option[*Block], error) { return r.storedBlock(ctx, number) },
		func() (*archive.Block, error) { return r.archive.BlockHeader(ctx, uint64(number)) }) //nolint:gosec // number is positive.
}

// BlockMetadataByHash reads the metadata for the block identified by hash.
func (r *ChainReader) BlockMetadataByHash(ctx context.Context, hash common.Hash, withHashes bool) (utils.Option[BlockMetadata], error) {
	found, err := r.receipts.GetBlockHeaderByHash(ctx, hash)
	if err != nil {
		return utils.None[BlockMetadata](), err
	}
	return r.readBlockMetadata(ctx, found, withHashes,
		func() (utils.Option[*Block], error) { return r.storedBlockByHash(ctx, hash) },
		func() (*archive.Block, error) { return r.archive.BlockHeaderByHash(ctx, hash) })
}

func (r *ChainReader) readBlockMetadata(
	ctx context.Context,
	indexed utils.Option[receiptdb.BlockHeader],
	withHashes bool,
	readLegacy func() (utils.Option[*Block], error),
	readArchive func() (*archive.Block, error),
) (utils.Option[BlockMetadata], error) {
	none := utils.None[BlockMetadata]()
	if header, ok := indexed.Get(); ok {
		if !withHashes {
			return utils.Some(BlockMetadata{BlockHeader: header}), nil
		}
		hashes, err := r.receipts.GetBlockTxHashes(utils.Clamp[int64](header.Number))
		if err != nil {
			return none, err
		}
		if txs, ok := hashes.Get(); ok {
			return blockMetadataWithHashes(header, txs, header.TxBytes)
		}
	}
	legacy, err := readLegacy()
	if block, ok := legacy.Get(); ok {
		return legacyBlockMetadata(block, withHashes)
	}
	if r.archive == nil || (err != nil && !errors.Is(err, abevm.ErrPruned)) {
		return none, err
	}
	block, archiveErr := readArchive()
	switch {
	case errors.Is(archiveErr, archive.ErrNotFound):
		return none, err
	case archiveErr != nil:
		return none, archiveError(ctx, archiveErr, "read the block header from the archive")
	case !r.executed(block.Number):
		return none, err
	}
	return r.archivedBlockMetadata(ctx, block, withHashes)
}

func (r *ChainReader) archivedBlockMetadata(ctx context.Context, block *archive.Block, withHashes bool) (utils.Option[BlockMetadata], error) {
	header := headerFromArchive(block)
	// Older archive rows supply the bloom through the log index.
	if block.TxRoot == (common.Hash{}) && block.TxCount != 0 {
		bloom, err := r.archive.BlockBloom(ctx, block.Number)
		if err != nil {
			return utils.None[BlockMetadata](), archiveError(ctx, err, "read the block bloom from the archive")
		}
		header.LogsBloom = bloom
	}
	if !withHashes {
		return utils.Some(BlockMetadata{BlockHeader: header}), nil
	}
	hashes, size, err := r.archive.BlockTxHashes(ctx, block.Number)
	if err != nil {
		return utils.None[BlockMetadata](), archiveError(ctx, err, "read transaction hashes from the archive")
	}
	return blockMetadataWithHashes(header, hashes, size)
}

func blockMetadataWithHashes(header receiptdb.BlockHeader, hashes []common.Hash, size uint64) (utils.Option[BlockMetadata], error) {
	if uint64(len(hashes)) != header.TxCount { //nolint:gosec // Slice lengths are non-negative.
		return utils.None[BlockMetadata](), fmt.Errorf("block %d lists %d transactions but holds %d hashes", header.Number, header.TxCount, len(hashes))
	}
	header.TxBytes = size
	return utils.Some(BlockMetadata{BlockHeader: header, TxHashes: hashes}), nil
}

func headerFromArchive(block *archive.Block) receiptdb.BlockHeader {
	header := receiptdb.BlockHeader{
		Number: block.Number, Hash: block.Hash, ParentHash: block.ParentHash, UnixNano: block.UnixNano,
		GasLimit: block.GasLimit, GasUsed: block.GasUsed, LogsBloom: block.LogsBloom, TxRoot: block.TxRoot,
		TxCount: uint64(block.TxCount),
	}
	if block.BaseFee != nil {
		header.BaseFee = *uint256.MustFromBig(block.BaseFee)
	}
	return header
}

// FinalizedHeader returns the block's stored header, or its RoadBlock metadata when a header is absent.
func (block *Block) FinalizedHeader() (receiptdb.BlockHeader, error) {
	if header, ok := block.Header.Get(); ok {
		return header, nil
	}
	timestamp, ok := utils.SafeCast[uint64](block.Time.UnixNano())
	if !ok {
		return receiptdb.BlockHeader{}, fmt.Errorf("block %d time is negative: %s", block.Height, block.Time)
	}
	return receiptdb.BlockHeader{
		Number: uint64(block.Height), Hash: block.Hash, ParentHash: block.ParentHash, UnixNano: timestamp,
		TxCount: uint64(len(block.Txs)), //nolint:gosec // Slice lengths are non-negative.
	}, nil
}

func legacyBlockMetadata(block *Block, withHashes bool) (utils.Option[BlockMetadata], error) {
	header, err := block.FinalizedHeader()
	if err != nil {
		return utils.None[BlockMetadata](), err
	}
	metadata := BlockMetadata{BlockHeader: header}
	if withHashes {
		metadata.TxHashes = make([]common.Hash, len(block.Txs))
		for i, tx := range block.Txs {
			metadata.TxHashes[i] = tx.Hash()
			metadata.TxBytes += uint64(len(tx)) //nolint:gosec // Slice lengths are non-negative.
		}
	}
	return utils.Some(metadata), nil
}
