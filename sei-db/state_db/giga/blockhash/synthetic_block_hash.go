// Package blockhash defines the EVM block hash giga reports for a block.
//
// Giga decouples consensus from execution, but EVM APIs assume the two are coupled and expect every block to have a
// hash. This package defines that hash. Because it cannot commit to execution results, it carries little meaning: the
// hash that commits to a block's execution results is the app hash. Giga also has a consensus block hash, but that
// concept is separate from EVM APIs.
//
// The EVM block hash needs only two properties: it is unique to one block on one chain, and it identifies that block. A
// synthetic block hash meets both by encoding the chain ID and the block height, and ParseBlockHeight() recovers the
// height from it (to simplify node storage; otherwise we'd need a DB table to track the mapping).
package blockhash

import (
	"encoding/binary"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// The domain separator hashed in front of the chain ID and height.
const syntheticBlockHashDomain = "sei-block-hash"

// The number of leading bytes of the hash output a synthetic block hash keeps. The height fills the rest.
const syntheticBlockHashPrefixLength = common.HashLength - 8

// SyntheticBlockHash returns the block hash of the block at height on the chain with the given ID: 24 bytes of
// hash output, then the height as 8 big-endian bytes. Height 0 is reserved: no block exists there, and the parent
// of block 1 is the zero hash.
func SyntheticBlockHash(chainID uint64, height uint64) common.Hash {
	data := make([]byte, 0, len(syntheticBlockHashDomain)+16)
	data = append(data, syntheticBlockHashDomain...)
	data = binary.BigEndian.AppendUint64(data, chainID)
	data = binary.BigEndian.AppendUint64(data, height)
	digest := crypto.Keccak256Hash(data)

	var hash common.Hash
	copy(hash[:syntheticBlockHashPrefixLength], digest[:syntheticBlockHashPrefixLength])
	binary.BigEndian.PutUint64(hash[syntheticBlockHashPrefixLength:], height)
	return hash
}

// SyntheticParentHash returns the parent hash of the block at height: the synthetic hash of the block before it,
// or the zero hash for block 1.
func SyntheticParentHash(chainID uint64, height uint64) common.Hash {
	if height <= 1 {
		return common.Hash{}
	}
	return SyntheticBlockHash(chainID, height-1)
}

// ParseBlockHeight returns the height of the block whose synthetic hash on the chain with the given ID is hash. The
// hash may be untrusted: it returns an error unless hash is exactly the synthetic hash of a block on that chain.
func ParseBlockHeight(chainID uint64, hash common.Hash) (uint64, error) {
	// Every hash layout keeps the height in the last 8 bytes, so the height is read before anything else.
	height := binary.BigEndian.Uint64(hash[syntheticBlockHashPrefixLength:])
	if height == 0 {
		return 0, fmt.Errorf("block hash %s encodes height 0, which no block has", hash)
	}
	// Recomputing the whole hash rejects any hash not produced by SyntheticBlockHash() for this chain and height.
	if SyntheticBlockHash(chainID, height) != hash {
		return 0, fmt.Errorf("%s is not the block hash of height %d on chain %d", hash, height, chainID)
	}
	return height, nil
}
