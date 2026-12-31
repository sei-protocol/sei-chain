package rpc

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strconv"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/eth/filters"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"golang.org/x/sync/singleflight"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

type subscribeAPI struct {
	backend Backend
	logs    *filterAPI
	limits  *subscriptionLimiter
	// heads holds the head renders in flight, so subscribers at one height share a single render.
	heads singleflight.Group
}

// logsErrorNotification is what a logs subscription pushes for a poll that failed. BlockNumber is
// the block whose logs were skipped when the subscription continues past it.
type logsErrorNotification struct {
	Error       string          `json:"error"`
	BlockNumber *hexutil.Uint64 `json:"blockNumber,omitempty"`
}

// Logs serves eth_subscribe("logs"), pushing each log crit matches as receipts are indexed, polled
// through the same cursor as eth_getFilterChanges. A failed poll pushes a logsErrorNotification;
// the stream continues only past a block whose logs alone exceed the log caps.
func (api *subscribeAPI) Logs(ctx context.Context, crit *filters.FilterCriteria) (*ethrpc.Subscription, error) {
	notifier, ok := ethrpc.NotifierFromContext(ctx)
	if !ok {
		return nil, ethrpc.ErrNotificationsUnsupported
	}
	criteria, cursor, err := api.logs.pollStart(ctx, subscriptionLogCriteria(crit))
	if err != nil {
		return nil, err
	}
	connection := ethrpc.PeerInfoFromContext(ctx).RemoteAddr
	if err := api.limits.acquireLogs(connection); err != nil {
		return nil, err
	}
	rpcSub := notifier.CreateSubscription()
	go func() {
		// The stream ends on eth_unsubscribe, when the connection drops, or once a bounded query
		// is delivered, and its slot frees with it.
		defer api.limits.releaseLogs(connection)
		api.streamLogs(streamContext(ctx), notifier, rpcSub, criteria, cursor)
	}()
	return rpcSub, nil
}

// subscriptionLogCriteria returns the criteria a logs subscription polls with. An earliest
// fromBlock with a head tag toBlock, which ethclient sends for an open-ended query, is treated as
// an omitted fromBlock.
func subscriptionLogCriteria(crit *filters.FilterCriteria) filters.FilterCriteria {
	if crit == nil {
		return filters.FilterCriteria{}
	}
	if crit.FromBlock != nil && crit.ToBlock != nil && isOpenEndedRange(crit.FromBlock, crit.ToBlock) {
		return filters.FilterCriteria{Addresses: crit.Addresses, Topics: crit.Topics}
	}
	return *crit
}

// isOpenEndedRange reports whether fromBlock is earliest and toBlock is a head tag.
func isOpenEndedRange(fromBlock, toBlock *big.Int) bool {
	fromKind, fromErr := classifyFilterBound(fromBlock)
	toKind, toErr := classifyFilterBound(toBlock)
	return fromErr == nil && toErr == nil && fromKind == earliestBlock && toKind == headBlock
}

func (api *subscribeAPI) streamLogs(
	ctx context.Context,
	notifier *ethrpc.Notifier,
	rpcSub *ethrpc.Subscription,
	crit filters.FilterCriteria,
	cursor uint64,
) {
	// This goroutine is outside go-ethereum's per-call recovery, so a panic ends the subscription
	// rather than the node.
	defer func() {
		if r := recover(); r != nil {
			logger.Error("logs: stream panicked", "subscription", rpcSub.ID, "panic", r)
		}
	}()
	ctx, cancel := subscriptionContext(ctx, rpcSub.Err())
	defer cancel()
	head := api.backend.ReceiptHead()
	for {
		if _, err := head.Wait(ctx, func(latest uint64) bool { return latest >= cursor }); err != nil {
			return
		}
		logs, next, err := api.logs.pollLogs(ctx, crit, cursor)
		if err != nil {
			if ctx.Err() != nil || notifier.Notify(rpcSub.ID, newLogsErrorNotification(err)) != nil {
				return
			}
			var oversized *oversizedBlockError
			if !errors.As(err, &oversized) {
				return
			}
		}
		for _, lg := range logs {
			if err := notifier.Notify(rpcSub.ID, lg); err != nil {
				return
			}
		}
		if logsExhausted(crit, next) {
			return
		}
		cursor = next
	}
}

// streamContext returns the context a subscription stream started from the dispatch under ctx runs
// under: ctx's values, without its cancellation or its pinned head.
func streamContext(ctx context.Context) context.Context {
	return unpinned(context.WithoutCancel(ctx))
}

// subscriptionContext returns a context derived from ctx that is cancelled once subErr closes,
// which happens on eth_unsubscribe and when the connection drops, or once cancel is called.
func subscriptionContext(ctx context.Context, subErr <-chan error) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-subErr:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

func newLogsErrorNotification(err error) logsErrorNotification {
	notification := logsErrorNotification{Error: err.Error()}
	var oversized *oversizedBlockError
	if errors.As(err, &oversized) {
		height := hexutil.Uint64(oversized.height)
		notification.BlockNumber = &height
	}
	return notification
}

// NewHeads serves eth_subscribe("newHeads"), pushing one Ethereum header per
// block indexed after the subscription is created.
func (api *subscribeAPI) NewHeads(ctx context.Context) (*ethrpc.Subscription, error) {
	notifier, ok := ethrpc.NotifierFromContext(ctx)
	if !ok {
		return nil, ethrpc.ErrNotificationsUnsupported
	}
	client, ok := ethrpc.ClientFromContext(ctx)
	if !ok {
		return nil, ethrpc.ErrNotificationsUnsupported
	}
	// A WebSocket peer's address is unique among open connections.
	connection := ethrpc.PeerInfoFromContext(ctx).RemoteAddr
	if err := api.limits.acquireNewHeads(connection); err != nil {
		return nil, err
	}
	rpcSub := notifier.CreateSubscription()
	go func() {
		// Err closes on eth_unsubscribe and when the connection drops.
		<-rpcSub.Err()
		api.limits.releaseNewHeads(connection)
	}()
	// The cursor is taken before the stream goroutine starts so a block committed
	// in between is not skipped.
	last := max(utils.Clamp[int64](api.backend.ReceiptHead().Load()), firstBlockHeight(api.backend)-1)
	// The request ctx is canceled as soon as eth_subscribe returns; the stream
	// lives until rpcSub.Err() closes instead.
	go func() {
		if err := api.streamHeads(streamContext(ctx), notifier, rpcSub, last); err != nil {
			logger.Error("newHeads: stream failed; closing connection", "subscription", rpcSub.ID, "err", err)
			client.Close()
		}
	}()
	return rpcSub, nil
}

func (api *subscribeAPI) streamHeads(
	ctx context.Context,
	notifier *ethrpc.Notifier,
	rpcSub *ethrpc.Subscription,
	last int64,
) (err error) {
	ctx, cancel := subscriptionContext(ctx, rpcSub.Err())
	defer cancel()
	// This goroutine is outside go-ethereum's per-call recovery.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("stream panicked: %v", r)
		}
		if ctx.Err() != nil {
			err = nil
		}
	}()
	for next := last + 1; ; next++ {
		header, err := api.header(ctx, next)
		if err != nil {
			return fmt.Errorf("load header at height %d: %w", next, err)
		}
		if err := notifier.Notify(rpcSub.ID, header); err != nil {
			return fmt.Errorf("send header at height %d: %w", next, err)
		}
	}
}

// header renders the header of an indexed block. Subscribers that reach one height together render it once
// and are handed the same result, which none of them may modify.
func (api *subscribeAPI) header(ctx context.Context, height int64) (map[string]any, error) {
	block, err := api.backend.EvmWaitForBlock(ctx, height)
	if err != nil {
		return nil, err
	}
	// Rendering reads stored data for a block that already exists, so it ends on its own. It runs under a
	// context that outlives the subscriber who started it, so one client leaving does not fail the rest.
	rendered, err, _ := api.heads.Do(strconv.FormatInt(height, 10), func() (any, error) {
		return api.renderHeader(context.WithoutCancel(ctx), block)
	})
	if err != nil {
		return nil, err
	}
	return rendered.(map[string]any), nil
}

// renderHeader renders the header of block: its totals, read from the receipt store, and its Ethereum header
// fields, which commit to every transaction the block executed.
func (api *subscribeAPI) renderHeader(ctx context.Context, block *abevm.EvmBlock) (map[string]any, error) {
	gasUsed, logsBloom, err := blockTotals(ctx, api.backend, block)
	if err != nil {
		return nil, err
	}
	return encodeHeader(ctx, api.backend, block, gasUsed, logsBloom)
}
