package core

import (
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

func (env *GigaEnvironment) BlockByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[*abevm.EvmBlock], error) {
	if h, ok := height.Get(); ok && !readableBlockHeight(h) {
		return utils.None[*abevm.EvmBlock](), nil
	}
	return rpcBlock(env.ChainReader.BlockByNumber(ctx, height.Map(utils.Clamp[int64])))
}

func (env *GigaEnvironment) BlockByHash(ctx context.Context, hash common.Hash) (utils.Option[*abevm.EvmBlock], error) {
	return rpcBlock(env.ChainReader.BlockByHash(ctx, hash))
}

func rpcBlock(found utils.Option[*bootstrap.Block], err error) (utils.Option[*abevm.EvmBlock], error) {
	block, ok := found.Get()
	if err != nil || !ok {
		return utils.None[*abevm.EvmBlock](), err
	}
	header, err := block.FinalizedHeader()
	if err != nil {
		return utils.None[*abevm.EvmBlock](), err
	}
	return utils.Some(&abevm.EvmBlock{EvmBlockHeader: rpcHeader(header), Txs: block.Txs}), nil
}

func (env *GigaEnvironment) HeaderByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[abevm.EvmBlockHeader], error) {
	found, err := env.blockMetadataByNumber(ctx, height, false)
	return found.Map(headerFromMetadata), err
}

func (env *GigaEnvironment) HeaderByHash(ctx context.Context, hash common.Hash) (utils.Option[abevm.EvmBlockHeader], error) {
	found, err := env.BlockMetadataByHash(ctx, hash, false)
	return found.Map(headerFromMetadata), err
}

func (env *GigaEnvironment) BlockTxCountByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[uint], error) {
	found, err := env.blockMetadataByNumber(ctx, height, false)
	return found.Map(txCountFromMetadata), err
}

func (env *GigaEnvironment) BlockTxCountByHash(ctx context.Context, hash common.Hash) (utils.Option[uint], error) {
	found, err := env.BlockMetadataByHash(ctx, hash, false)
	return found.Map(txCountFromMetadata), err
}

func (env *GigaEnvironment) BlockHeaderWithTxHashesByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[abevm.EvmBlockHeaderWithTxHashes], error) {
	found, err := env.blockMetadataByNumber(ctx, height, true)
	return found.Map(headerWithHashesFromMetadata), err
}

func (env *GigaEnvironment) BlockHeaderWithTxHashesByHash(ctx context.Context, hash common.Hash) (utils.Option[abevm.EvmBlockHeaderWithTxHashes], error) {
	found, err := env.BlockMetadataByHash(ctx, hash, true)
	return found.Map(headerWithHashesFromMetadata), err
}

func (env *GigaEnvironment) EvmWaitForHeader(ctx context.Context, height abevm.EvmHeight) (abevm.EvmBlockHeader, error) {
	if height == 0 {
		return abevm.EvmBlockHeader{}, abevm.ErrPruned
	}
	if _, err := env.ReceiptHead().Wait(ctx, func(head abevm.EvmHeight) bool { return head >= height }); err != nil {
		return abevm.EvmBlockHeader{}, err
	}
	found, err := env.HeaderByNumber(ctx, utils.Some(height))
	if err != nil {
		return abevm.EvmBlockHeader{}, err
	}
	header, ok := found.Get()
	if !ok {
		return abevm.EvmBlockHeader{}, fmt.Errorf("block %d unavailable after waiting for receipt indexing", height)
	}
	return header, nil
}

func (env *GigaEnvironment) blockMetadataByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight], hashes bool) (utils.Option[bootstrap.BlockMetadata], error) {
	if h, ok := height.Get(); ok && !readableBlockHeight(h) {
		return utils.None[bootstrap.BlockMetadata](), nil
	}
	return env.BlockMetadataByNumber(ctx, height.Map(utils.Clamp[int64]), hashes)
}

func readableBlockHeight(height abevm.EvmHeight) bool {
	_, ok := utils.SafeCast[int64](height)
	return ok
}

func rpcHeader(header receiptdb.BlockHeader) abevm.EvmBlockHeader {
	return abevm.EvmBlockHeader{
		Height: abevm.EvmHeight(header.Number), Timestamp: abevm.EvmTimestamp(header.UnixNano),
		FinalizedHash: utils.Some(header.Hash), ParentHash: header.ParentHash, BaseFee: header.BaseFee,
		GasLimit: header.GasLimit, GasUsed: header.GasUsed, LogsBloom: header.LogsBloom, TxRoot: header.TxRoot,
	}
}

func headerFromMetadata(block bootstrap.BlockMetadata) abevm.EvmBlockHeader {
	return rpcHeader(block.BlockHeader)
}

func headerWithHashesFromMetadata(block bootstrap.BlockMetadata) abevm.EvmBlockHeaderWithTxHashes {
	return abevm.EvmBlockHeaderWithTxHashes{
		EvmBlockHeader: headerFromMetadata(block), TxHashes: block.TxHashes, TxBytes: block.TxBytes,
	}
}

func txCountFromMetadata(block bootstrap.BlockMetadata) uint { return uint(block.TxCount) }
