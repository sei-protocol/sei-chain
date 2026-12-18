package p2p

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// HighestFinalizedBlock returns the highest block this node holds a CommitQC for, or 0 when it holds
// none. The node holds CommitQCs only a bounded number of blocks past the ones it has executed.
func (r *GigaRouterCommon) HighestFinalizedBlock() int64 {
	next := r.data.NextQC()
	if next == 0 {
		return 0
	}
	return utils.Clamp[int64](next - 1)
}

// laneClient is the EVM RPC client of a lane, with the validator that owns the lane.
type laneClient struct {
	validator atypes.PublicKey
	client    *ethrpc.Client
	// inFlight caps the calls waiting on the lane, so a lane that stops answering
	// holds a bounded number of callers.
	inFlight *utils.Semaphore
	dialedAt time.Time
	// answeredAt is when the lane last answered a call, as an offset from
	// dialedAt, or -1 if it has answered none.
	answeredAt atomic.Int64
	// dropped fires once callLane has given up on the client.
	dropped utils.Once
}

func newLaneClient(validator atypes.PublicKey, client *ethrpc.Client) *laneClient {
	lane := &laneClient{
		validator: validator,
		client:    client,
		inFlight:  utils.NewSemaphore(evmProxyMaxInFlight),
		dialedAt:  time.Now(),
		dropped:   utils.NewOnce(),
	}
	lane.answeredAt.Store(-1)
	return lane
}

// sinceDial returns the time since the client was dialed, in nanoseconds.
func (l *laneClient) sinceDial() int64 { return int64(time.Since(l.dialedAt)) }

// answered reports whether the lane has answered any call.
func (l *laneClient) answered() bool { return l.answeredAt.Load() >= 0 }

// evmProxy returns the EVM RPC client of the lane that this node picks for
// sender, skipping lanes it has no EVM RPC client for. It returns None on a
// validator, and on a full node that has a client for no lane of the committee.
func (r *GigaRouterCommon) evmProxy(sender common.Address) utils.Option[*laneClient] {
	rings, ok := r.laneRings.Get()
	if !ok {
		return utils.None[*laneClient]()
	}
	ring := rings.ForEpoch(r.data.Anchor().Load().NextHeightEpoch())
	for proxies := range r.proxies.RLock() {
		// A sender whose lane has no client goes to the next lane that has one, and goes
		// back as soon as its lane has a client again. Neither lane knows the txs that
		// the sender sent to the other, so a pending nonce read right after a move can
		// return a stale nonce.
		return ring.Pick(sender, proxies).Map(func(v atypes.PublicKey) *laneClient {
			return proxies[v]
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
		err := r.callLane(ctx, lane, &hash, "eth_sendRawTransaction", hexutil.Bytes(input))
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
		if err := r.callLane(ctx, lane, &nonce, "eth_getTransactionCount", address, ethrpc.BlockNumberOrHashWithNumber(ethrpc.PendingBlockNumber)); err != nil {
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

// callLane calls method on the EVM RPC client of lane and returns an error that
// does not identify the lane. It drops the client when the lane fails a call
// without answering it.
func (r *GigaRouterCommon) callLane(ctx context.Context, lane *laneClient, result any, method string, args ...any) error {
	release, ok := lane.inFlight.TryAcquire()
	if !ok {
		logger.Debug("EVM RPC lane has too many calls in flight", "validator", lane.validator, "method", method)
		return abevm.ErrLaneUnavailable
	}
	defer release()
	start := lane.sinceDial()
	err := utils.WithTimeout(ctx, r.cfg.EvmProxyCallTimeout.Or(defaultEvmProxyCallTimeout), func(ctx context.Context) error {
		return lane.client.CallContext(ctx, result, method, args...)
	})
	if err == nil {
		lane.answeredAt.Store(lane.sinceDial())
		return nil
	}
	// The caller's own cancellation or deadline wins over the transport error it caused.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// A JSON-RPC error is the lane's answer to the call, such as a nonce rejection.
	if _, ok := errors.AsType[ethrpc.Error](err); ok {
		lane.answeredAt.Store(lane.sinceDial())
		return err
	}
	// A call that timed out while the lane answered others is slow, not stuck.
	if !errors.Is(err, context.DeadlineExceeded) || lane.answeredAt.Load() < start {
		r.dropLane(lane)
	}
	// Any other error, from the transport or from decoding the answer, may name the lane's address.
	// The log line names the validator but never the sender, so it does not show
	// which lane a sender uses.
	logger.Debug("EVM RPC call to lane failed", "validator", lane.validator, "method", method, "err", err)
	return abevm.ErrLaneUnavailable
}

// dropLane removes the client of lane, so that evmProxy sends its senders to
// another lane until runEvmProxy redials it.
func (r *GigaRouterCommon) dropLane(lane *laneClient) {
	for proxies := range r.proxies.Lock() {
		if proxies[lane.validator] == lane {
			delete(proxies, lane.validator)
		}
	}
	lane.dropped.Send()
}
