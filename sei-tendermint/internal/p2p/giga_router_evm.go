package p2p

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// HighestFinalizedBlock returns the highest block this node holds a CommitQC for, or 0 when it holds
// none. The node holds CommitQCs only a bounded number of blocks past the ones it has executed.
func (r *GigaRouterCommon) HighestFinalizedBlock() abevm.EvmHeight {
	next := r.data.NextQC()
	if next == 0 {
		return 0
	}
	return abevm.EvmHeight(next - 1)
}

// WaitForEvmHeight waits for the receipt index to reach height.
func (r *GigaRouterCommon) WaitForEvmHeight(ctx context.Context, height abevm.EvmHeight) error {
	if height == 0 {
		return abevm.ErrPruned
	}
	_, err := r.cfg.App.EvmBlockNumber().Wait(ctx, func(head abevm.EvmHeight) bool {
		return head >= height
	})
	return err
}

// EvmTransactions returns indexed transactions from the RoadBlock in hash order.
func (r *GigaRouterCommon) EvmTransactions(ctx context.Context, height abevm.EvmHeight, hashes []common.Hash) ([]abevm.RawTx, error) {
	if len(hashes) == 0 {
		return nil, nil
	}
	block, err := r.data.RoadBlock(ctx, atypes.RoadHeight(height))
	if err != nil {
		return nil, fmt.Errorf("read RoadBlock %d: %w", height, err)
	}
	return orderedEvmTransactions(block, hashes)
}

func orderedEvmTransactions(block *atypes.RoadBlock, hashes []common.Hash) ([]abevm.RawTx, error) {
	byHash := make(map[common.Hash]abevm.RawTx, len(hashes))
	for _, lane := range block.LaneBlocks() {
		for _, raw := range lane.Payload().Txs() {
			byHash[abevm.RawTx(raw).Hash()] = raw
		}
	}
	txs := make([]abevm.RawTx, len(hashes))
	for i, hash := range hashes {
		raw, ok := byHash[hash]
		if !ok {
			return nil, fmt.Errorf("receipt transaction %s is missing from RoadBlock %d", hash, block.Header().Height())
		}
		txs[i] = raw
	}
	return txs, nil
}

// laneClient is the EVM RPC client of a lane, with the validator that owns the lane.
type laneClient struct {
	validator atypes.PublicKey
	client    *ethrpc.Client
}

// evmProxy returns the EVM RPC client of the lane that this node picks for
// sender, skipping lanes it has no EVM RPC client for. It returns None on a
// validator, and on a full node that has a client for no lane of the committee.
func (r *GigaRouterCommon) evmProxy(sender common.Address) utils.Option[laneClient] {
	rings, ok := r.laneRings.Get()
	if !ok {
		return utils.None[laneClient]()
	}
	ring := rings.ForEpoch(r.data.Anchor().Load().NextHeightEpoch())
	for proxies := range r.proxies.RLock() {
		// A sender whose lane has no client goes to the next lane that has one, and goes
		// back as soon as its lane has a client again. Neither lane knows the txs that
		// the sender sent to the other, so a pending nonce read right after a move can
		// return a stale nonce.
		return ring.Pick(sender, proxies).Map(func(v atypes.PublicKey) laneClient {
			return laneClient{validator: v, client: proxies[v]}
		})
	}
	panic("unreachable")
}

// InsertTx admits input into this validator's mempool, or on a full node forwards
// it to the lane that the node picks for its sender, and returns the transaction hash.
func (r *GigaRouterCommon) InsertTx(ctx context.Context, input abevm.RawTx) (common.Hash, error) {
	tx, err := r.signer.ParseTx(input)
	if err != nil {
		return common.Hash{}, err
	}
	hash := tx.Hash()
	if lane, ok := r.evmProxy(tx.Sender()).Get(); ok {
		err := callLane(ctx, lane, &hash, "eth_sendRawTransaction", hexutil.Bytes(input))
		return hash, err
	}
	mempool, ok := r.mempool.Get()
	if !ok {
		return hash, abevm.ErrLaneUnavailable
	}
	if err := mempool.InsertTx(ctx, tx); err != nil {
		return hash, err
	}
	r.signer.Remember(tx.EvmTx())
	return hash, nil
}

// EvmPendingNonce returns the next nonce of address from this validator's mempool,
// or on a full node from the lane that the node picks for address.
func (r *GigaRouterCommon) EvmPendingNonce(ctx context.Context, address common.Address) (uint64, error) {
	if lane, ok := r.evmProxy(address).Get(); ok {
		var nonce hexutil.Uint64
		if err := callLane(ctx, lane, &nonce, "eth_getTransactionCount", address, ethrpc.BlockNumberOrHashWithNumber(ethrpc.PendingBlockNumber)); err != nil {
			return 0, err
		}
		return uint64(nonce), nil
	}
	mp, ok := r.mempool.Get()
	if !ok {
		return 0, abevm.ErrPendingNonceUnavailable
	}
	return mp.EvmNextPendingNonce(address), nil
}

// callLane calls method on the EVM RPC client of a lane and returns an error
// that does not identify the lane.
func callLane(ctx context.Context, lane laneClient, result any, method string, args ...any) error {
	err := lane.client.CallContext(ctx, result, method, args...)
	if err == nil {
		return nil
	}
	// The caller's own cancellation or deadline wins over the transport error it caused.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// A JSON-RPC error is the lane's answer to the call, such as a nonce rejection.
	if _, ok := errors.AsType[ethrpc.Error](err); ok {
		return err
	}
	// Any other error, from the transport or from decoding the answer, may name the lane's address.
	// The log line names the validator but never the sender, so it does not show
	// which lane a sender uses.
	logger.Debug("EVM RPC call to lane failed", "validator", lane.validator, "method", method, "err", err)
	return abevm.ErrLaneUnavailable
}
