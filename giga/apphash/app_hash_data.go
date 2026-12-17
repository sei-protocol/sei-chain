package apphash

import (
	"crypto/sha256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// appHashVersion is the version of the app hash schema produced by this package.
const appHashVersion uint8 = 1

// appHashDomain is the domain separation tag that prefixes the canonical byte format in the app hash preimage.
const appHashDomain = "sei-apphash"

// Contains the data used to produce an app hash.
type AppHashData struct {

	// The version of the app hash schema.
	version uint8

	// The EVM chain ID of the chain the block belongs to.
	chainID abevm.ChainID

	// The block height corresponding to this
	// app hash.
	blockHeight abevm.EvmHeight

	// The hash of the block.
	blockHash [32]byte

	// The hash of the state lattice hash.
	stateHash [32]byte

	// The BUD hash (Block Update Digest hash): a commitment to the key-value pairs that changed as a result of
	// executing this block.
	budHash BUDHash

	// The hash of the transaction receipts
	// produced by executing this block.
	receiptHash ReceiptHash

	// The app hash of block (blockHeight-1).
	// All 0s if this is the first block.
	previousAppHash [32]byte

	// The app hash: SHA-256 of appHashDomain followed by the canonical byte format.
	// It is not itself serialized.
	appHash [32]byte

	// Whether this is the record of the block before the giga activation height, whose hashes are all zeros by
	// definition. Such a record cannot be serialized.
	zeroHash bool

	// Whether this is a restore anchor: a record that holds only the app hash of its block, not the inputs it was
	// computed from. Such a record cannot be serialized.
	restoreAnchor bool
}

// BUDHash is the hash committing to the key-value changes produced by executing a block.
type BUDHash [32]byte

// ReceiptHash is the hash committing to the transaction receipts produced by executing a block.
type ReceiptHash [32]byte

// Construct a new AppHashData object at the current schema version.
func NewAppHashData(
	// The EVM chain ID of the chain the block belongs to.
	chainID abevm.ChainID,
	// The block height corresponding to this app hash.
	blockHeight abevm.EvmHeight,
	// The hash of the block.
	blockHash [32]byte,
	// The hash of the state lattice hash.
	stateHash [32]byte,
	// The BUD hash (Block Update Digest hash): a commitment to the key-value pairs that changed as a result of
	// executing this block.
	budHash BUDHash,
	// The hash of the transaction receipts produced by executing this block.
	receiptHash ReceiptHash,
	// The app hash of block (blockHeight-1), or all 0s if this is the first block.
	previousAppHash [32]byte,
) *AppHashData {
	ahd := &AppHashData{
		version:         appHashVersion,
		chainID:         chainID,
		blockHeight:     blockHeight,
		blockHash:       blockHash,
		stateHash:       stateHash,
		budHash:         budHash,
		receiptHash:     receiptHash,
		previousAppHash: previousAppHash,
	}
	ahd.appHash = sha256.Sum256(append([]byte(appHashDomain), ahd.canonicalBytes()...))
	return ahd
}

// Construct the record of the block before gigaActivationHeight. Every hash it holds, its app hash included, is all
// zeros. It cannot be serialized.
func NewZeroAppHashData(
	// The EVM chain ID of the chain the block belongs to.
	chainID abevm.ChainID,
	// The first block whose app hash is computed. Must be at least 1.
	gigaActivationHeight abevm.EvmHeight,
) *AppHashData {
	return &AppHashData{
		version:     appHashVersion,
		chainID:     chainID,
		blockHeight: gigaActivationHeight - 1,
		zeroHash:    true,
	}
}

// Construct a restore anchor: the record of a block whose app hash is known but whose inputs are not, as on a node
// restored from a state snapshot. Its other hashes are all zeros. It cannot be serialized. Its Version() is the
// current app hash schema version, not the one the app hash was computed under.
func NewRestoreAnchorAppHashData(
	// The EVM chain ID of the chain the block belongs to.
	chainID abevm.ChainID,
	// The block height corresponding to this app hash.
	blockHeight abevm.EvmHeight,
	// The app hash of the block.
	appHash [32]byte,
) *AppHashData {
	return &AppHashData{
		version:       appHashVersion,
		chainID:       chainID,
		blockHeight:   blockHeight,
		appHash:       appHash,
		restoreAnchor: true,
	}
}

// IsRestoreAnchor reports whether the record was built by NewRestoreAnchorAppHashData().
func (ahd *AppHashData) IsRestoreAnchor() bool {
	return ahd.restoreAnchor
}

// Version returns the version of the app hash schema.
func (ahd *AppHashData) Version() uint8 {
	return ahd.version
}

// ChainID returns the EVM chain ID of the chain the block belongs to.
func (ahd *AppHashData) ChainID() abevm.ChainID {
	return ahd.chainID
}

// BlockHeight returns the block height corresponding to this app hash.
func (ahd *AppHashData) BlockHeight() abevm.EvmHeight {
	return ahd.blockHeight
}

// BlockHash returns the hash of the block.
func (ahd *AppHashData) BlockHash() [32]byte {
	return ahd.blockHash
}

// StateHash returns the hash of the state lattice hash.
func (ahd *AppHashData) StateHash() [32]byte {
	return ahd.stateHash
}

// BUDHash returns the BUD hash (Block Update Digest hash): a commitment to the key-value pairs that changed as a
// result of executing this block.
func (ahd *AppHashData) BUDHash() BUDHash {
	return ahd.budHash
}

// ReceiptHash returns the hash of the transaction receipts produced by executing this block.
func (ahd *AppHashData) ReceiptHash() ReceiptHash {
	return ahd.receiptHash
}

// PreviousAppHash returns the app hash of block (blockHeight-1), or all 0s if this is the first block.
func (ahd *AppHashData) PreviousAppHash() [32]byte {
	return ahd.previousAppHash
}

// AppHash returns the app hash: the SHA-256 of appHashDomain followed by the canonical byte format, all zeros for a
// record built by NewZeroAppHashData(), or the given app hash for a record built by NewRestoreAnchorAppHashData().
func (ahd *AppHashData) AppHash() [32]byte {
	return ahd.appHash
}
