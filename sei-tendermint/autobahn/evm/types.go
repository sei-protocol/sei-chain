package evm

import (
	"errors"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// RawTx is an encoded Ethereum transaction.
type RawTx []byte

// Hash returns the transaction hash of the encoded transaction.
func (tx RawTx) Hash() common.Hash {
	return crypto.Keccak256Hash(tx)
}

// ErrPendingNonceUnavailable indicates that this node has no local mempool and
// no reachable lane.
var ErrPendingNonceUnavailable = errors.New("pending nonce unavailable: no local mempool and no reachable lane")

// ErrLaneUnavailable indicates that the full node reached no lane for the sender,
// or that the call to the lane returned no answer that the full node could use.
// In the second case the lane may still have received the call.
var ErrLaneUnavailable = errors.New("the sender's lane is unavailable")

// ErrPruned indicates that requested data is outside retained history.
var ErrPruned = types.ErrPruned

// PrunedError identifies a pruned block height and its retention floor when known.
type PrunedError struct {
	Height int64
	Base   utils.Option[int64]
}

// Error returns the pruning sentinel's message.
func (e *PrunedError) Error() string { return ErrPruned.Error() }

// Unwrap returns ErrPruned.
func (e *PrunedError) Unwrap() error { return ErrPruned }

// ResponseInfo describes the application's committed state.
type ResponseInfo struct {
	LastBlockHeight  int64
	LastBlockAppHash []byte
}

// CommitteeWeights maps Autobahn validator keys to voting weights.
type CommitteeWeights = map[types.PublicKey]uint64

// InitConfig contains the initial block height and fixed block gas limit.
type InitConfig struct {
	InitialHeight types.RoadHeight
	GasLimit      uint64
}

// FinalizeBlockReq contains a block to execute.
type FinalizeBlockReq struct {
	Height types.RoadHeight
	// Road block timestamp.
	Time time.Time
	Hash common.Hash
	Txs  []EvmTx
	// true if transactions have been already ordered,
	// false if canonical ordering needs to be applied.
	TxsOrdered bool
}

// FinalizeBlockResp contains the gas consumed by a finalized block.
type FinalizeBlockResp struct{ GasUsed uint64 }

// CheckTxResp contains app-computed metadata for an accepted EVM transaction.
type CheckTxResp struct {
	GasEstimated uint64
	// CommittedNonce is the sender's nonce in the admission snapshot.
	CommittedNonce uint64
	// SenderBalance is the sender's balance in the admission snapshot.
	SenderBalance uint256.Int
}

// BlockRef contains the execution context of a historical EVM block.
type BlockRef struct {
	Height types.RoadHeight
	// UnixNano is the block time in Unix nanoseconds.
	UnixNano   uint64
	ParentHash common.Hash
	// BaseFee is the base fee the block ran at.
	BaseFee *big.Int
	// PrevRandao is the PREVRANDAO the block executed with.
	PrevRandao common.Hash
}

// Private alias for private embedding.
type tx = ethtypes.Transaction

// EvmTx is a decoded replay-protected Ethereum transaction with a verified sender.
type EvmTx struct {
	*tx
	sender common.Address
}

func (tx EvmTx) Sender() common.Address { return tx.sender }

// GasTipCap returns the transaction's gas tip cap.
func (tx EvmTx) GasTipCap() uint256.Int {
	// Signer decodes the transaction, ensuring non-negative fees, then checks the tip cap's bit length.
	// It is therefore in [0, 2^256), so MustFromBig succeeds without changing its value.
	return *uint256.MustFromBig(tx.tx.GasTipCap())
}

// GasFeeCap returns the transaction's gas fee cap.
func (tx EvmTx) GasFeeCap() uint256.Int {
	// Signer decodes non-negative fees and checks the fee cap's bit length.
	return *uint256.MustFromBig(tx.tx.GasFeeCap())
}

// Cost returns the transaction's gas limit at its fee cap plus its value.
func (tx EvmTx) Cost() uint256.Int {
	// Signer checks that the cost fits in 256 bits.
	return *uint256.MustFromBig(tx.tx.Cost())
}

// Transaction returns the underlying Ethereum transaction for read-only use.
func (tx EvmTx) Transaction() *ethtypes.Transaction { return tx.tx }

// Private alias for private embedding.
type evmTx = EvmTx

// EvmTx + cached RawTx. Useful to avoid reencoding
type EvmTxRaw struct {
	evmTx
	raw RawTx
}

func (tx EvmTxRaw) EvmTx() EvmTx { return tx.evmTx }
func (tx EvmTxRaw) Raw() RawTx   { return tx.raw }

// EvmBlock contains finalized block data used by EVM RPCs.
type EvmBlock struct {
	// ParentHash is zero for the first road block.
	ParentHash common.Hash
	Hash       common.Hash
	Height     types.RoadHeight
	Time       time.Time
	Txs        []RawTx
	Execution  utils.Option[BlockExecution]
}

// EvmBlockHeader identifies a finalized block without its transactions.
type EvmBlockHeader struct {
	// ParentHash is zero for the first road block.
	ParentHash common.Hash
	Hash       common.Hash
	Height     types.RoadHeight
	Time       time.Time
}

// Header returns the block without its transactions.
func (b *EvmBlock) Header() EvmBlockHeader {
	return EvmBlockHeader{ParentHash: b.ParentHash, Hash: b.Hash, Height: b.Height, Time: b.Time}
}

// BlockExecution holds the execution results available with a finalized block.
type BlockExecution struct {
	BaseFee *big.Int
	GasUsed uint64
}

// EffectiveGasTip returns the effective tip at baseFee and whether it is valid.
// A nil baseFee means zero; an invalid base fee or transaction fee returns false.
func (tx EvmTx) EffectiveGasTip(baseFee *big.Int) (uint256.Int, bool) {
	if baseFee != nil && baseFee.Sign() < 0 {
		return uint256.Int{}, false
	}
	tip, err := tx.tx.EffectiveGasTip(baseFee)
	if err != nil {
		return uint256.Int{}, false
	}
	var value uint256.Int
	overflow := value.SetFromBig(tip)
	return value, !overflow
}
