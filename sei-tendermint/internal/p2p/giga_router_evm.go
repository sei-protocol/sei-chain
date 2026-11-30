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
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
)

// BlockByNumber returns the finalized EVM block at road n.
func (r *GigaRouterCommon) BlockByNumber(ctx context.Context, n atypes.RoadHeight) (*abevm.EvmBlock, error) {
	block, err := r.data.SuperBlock(ctx, n)
	if err != nil {
		// Keep the RPC pruning sentinel for callers that distinguish pruned heights.
		// The active lower bound lives in the block store's prune watermark.
		if errors.Is(err, atypes.ErrPruned) {
			return nil, coretypes.WrapErrHeightNotAvailable(utils.Clamp[int64](n), utils.None[int64]())
		}
		return nil, fmt.Errorf("data.SuperBlock(%v): %w", n, err)
	}
	return r.evmBlock(block), nil
}

// BlockByHash returns the finalized EVM block with hash, or None when unknown.
func (r *GigaRouterCommon) BlockByHash(ctx context.Context, hash common.Hash) (utils.Option[*abevm.EvmBlock], error) {
	block, err := r.data.SuperBlockByHash(atypes.RoadBlockHeaderHash(hash))
	if err != nil {
		return utils.None[*abevm.EvmBlock](), fmt.Errorf("data.SuperBlockByHash: %w", err)
	}
	return block.Map(r.evmBlock), nil
}

func (r *GigaRouterCommon) evmBlock(block *atypes.SuperBlock) *abevm.EvmBlock {
	return &abevm.EvmBlock{
		Hash:       common.Hash(block.Hash),
		ParentHash: common.Hash(block.ParentHash.Or(atypes.RoadBlockHeaderHash{})),
		Height:     block.Height,
		Time:       block.Timestamp,
		Txs:        block.Txs,
		ChainID:    r.cfg.GenDoc.ChainID,
	}
}

// evmProxy returns the EVM RPC client of the lane that this node picks for
// sender, skipping lanes it has no EVM RPC client for. It returns None on a
// validator, and on a full node that has a client for no lane of the committee.
func (r *GigaRouterCommon) evmProxy(sender common.Address) utils.Option[*ethrpc.Client] {
	pickers, ok := r.lanePickers.Get()
	if !ok {
		return utils.None[*ethrpc.Client]()
	}
	picker := pickers.ForCommittee(r.data.Anchor().Load().NextHeightEpoch().Committee())
	for proxies := range r.proxies.RLock() {
		// A sender whose lane has no client goes to the next reachable lane, and goes
		// back as soon as its lane has a client again. Neither lane knows the txs that
		// the sender sent to the other, so a pending nonce read right after a move can
		// return a stale nonce.
		reachable := func(v atypes.PublicKey) bool { _, ok := proxies[v]; return ok }
		if v, ok := picker.Pick(sender, reachable).Get(); ok {
			return utils.Some(proxies[v])
		}
	}
	return utils.None[*ethrpc.Client]()
}

// InsertTx admits input into this validator's mempool, or on a full node forwards
// it to the lane that the node picks for its sender, and returns the transaction hash.
func (r *GigaRouterCommon) InsertTx(ctx context.Context, input abevm.RawTx) (common.Hash, error) {
	tx, err := r.signer.ParseTx(input)
	if err != nil {
		return common.Hash{}, err
	}
	hash := tx.Hash()
	if client, ok := r.evmProxy(tx.Sender()).Get(); ok {
		err := callLane(ctx, client, &hash, "eth_sendRawTransaction", hexutil.Bytes(input))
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
	if client, ok := r.evmProxy(address).Get(); ok {
		var nonce hexutil.Uint64
		if err := callLane(ctx, client, &nonce, "eth_getTransactionCount", address, ethrpc.BlockNumberOrHashWithNumber(ethrpc.PendingBlockNumber)); err != nil {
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
func callLane(ctx context.Context, client *ethrpc.Client, result any, method string, args ...any) error {
	err := client.CallContext(ctx, result, method, args...)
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
	return abevm.ErrLaneUnavailable
}
