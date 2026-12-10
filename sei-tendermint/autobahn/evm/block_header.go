package evm

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
)

// EVMBlockHeader returns the Ethereum header for a block's context, gas limit and receipt totals.
// State, transaction and receipt roots are zero, and extraData is empty. An absent BaseFee omits the fee field.
func EVMBlockHeader(block BlockRef, gasLimit, gasUsed uint64, logsBloom ethtypes.Bloom) *ethtypes.Header {
	var baseFee *big.Int
	if fee, ok := block.BaseFee.Get(); ok {
		baseFee = new(big.Int).Set(fee)
	}
	return &ethtypes.Header{
		ParentHash: block.ParentHash,
		UncleHash:  ethtypes.EmptyUncleHash,
		Number:     new(big.Int).SetUint64(uint64(block.Height)),
		GasLimit:   gasLimit,
		GasUsed:    gasUsed,
		Bloom:      logsBloom,
		Time:       uint64(block.Timestamp.Unix()), //nolint:gosec // G115: application and RPC boundaries validate timestamps are non-negative.
		Difficulty: new(big.Int),
		BaseFee:    baseFee,
		MixDigest:  block.PrevRandao,
	}
}

// EVMBlockHash returns the Keccak-256 hash of the block's RLP-encoded Ethereum header.
// It does not commit to transaction or receipt bodies, whose roots are zero.
func EVMBlockHash(block BlockRef, gasLimit, gasUsed uint64, logsBloom ethtypes.Bloom) common.Hash {
	// TODO: Populate transaction and receipt roots so the block hash commits to their bodies.
	return EVMBlockHeader(block, gasLimit, gasUsed, logsBloom).Hash()
}
