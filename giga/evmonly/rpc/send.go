package rpc

import (
	"context"
	"errors"

	"golang.org/x/sync/semaphore"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

type sendAPI struct {
	backend        Backend
	requestLimiter *semaphore.Weighted
}

func newSendAPI(backend Backend, maxConcurrentSendCalls int) *sendAPI {
	return &sendAPI{
		backend:        backend,
		requestLimiter: semaphore.NewWeighted(int64(maxConcurrentSendCalls)),
	}
}

var (
	// errInvalidChainID rejects a transaction signed for another chain.
	errInvalidChainID = errors.New("invalid chain-id")
	// errSendBusy refuses a transaction while every send slot is taken.
	errSendBusy = errors.New(rpcerr.MsgServerBusy)
)

// SendRawTransaction submits a signed raw Ethereum transaction to Autobahn and
// returns its Ethereum transaction hash.
func (api *sendAPI) SendRawTransaction(ctx context.Context, input hexutil.Bytes) (common.Hash, error) {
	if !api.requestLimiter.TryAcquire(1) {
		return common.Hash{}, rpcerr.LimitExceeded(errSendBusy)
	}
	defer api.requestLimiter.Release(1)
	hash, err := api.backend.InsertTx(ctx, abevm.RawTx(input))
	if err != nil {
		return hash, sendError(err)
	}
	return hash, nil
}

// sendError returns the JSON-RPC error a client receives for err, InsertTx's refusal of a
// transaction: a transaction rejected error when the node refused the transaction itself, and a
// resource unavailable error while no lane or produce session can accept it. A proxied lane's
// JSON-RPC error and any other failure, a deadline included, are returned as they are.
func sendError(err error) error {
	switch {
	case errors.Is(err, ethtypes.ErrInvalidChainId):
		return rpcerr.TransactionRejected(errInvalidChainID)
	case errors.Is(err, abevm.ErrTxRejected),
		errors.Is(err, txpool.ErrAlreadyKnown),
		errors.Is(err, core.ErrNonceTooLow),
		errors.Is(err, core.ErrNonceTooHigh),
		errors.Is(err, txpool.ErrGasLimit),
		errors.Is(err, txpool.ErrOversizedData),
		errors.Is(err, txpool.ErrReplaceUnderpriced):
		return rpcerr.TransactionRejected(err)
	case errors.Is(err, abevm.ErrNotProducing),
		errors.Is(err, abevm.ErrLaneUnavailable):
		return rpcerr.ResourceUnavailable(err)
	}
	return err
}
