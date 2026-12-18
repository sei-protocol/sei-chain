package app

import (
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
)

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
	Txs  []abevm.EvmTx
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
