package evm

import (
	"errors"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
)

// RawTx is an encoded Ethereum transaction.
type RawTx []byte

// ErrPendingNonceUnavailable indicates that this node has no local mempool and
// no reachable lane.
var ErrPendingNonceUnavailable = errors.New("pending nonce unavailable: no local mempool and no reachable lane")

// ErrLaneUnavailable indicates that the full node reached no lane for the sender,
// or that the call to the lane returned no answer that the full node could use.
// In the second case the lane may still have received the call.
var ErrLaneUnavailable = errors.New("the sender's lane is unavailable")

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
	Time   time.Time
	Hash   common.Hash
	Txs    []EvmTx
}

// FinalizeBlockResp contains the gas consumed by a finalized block.
type FinalizeBlockResp struct{ GasUsed uint64 }

// AdmittedTx contains app-computed metadata for an accepted EVM transaction.
type AdmittedTx struct {
	GasEstimated uint64
}

// BlockRef contains the execution context of a historical EVM block.
type BlockRef struct {
	Height     types.RoadHeight
	Time       uint64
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
	Txs        [][]byte
	ChainID    string
}
