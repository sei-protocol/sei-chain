package evmonly

import (
	"context"
	"errors"
	"math/big"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// senderGroups is a block's transactions by sender.
type senderGroups struct {
	index map[common.Address]int
	// txs holds, per sender, the indexes of its transactions in block order.
	txs [][]int
}

// groupBySender groups txs, numbering senders in order of first appearance.
func groupBySender(txs []abevm.EvmTx) senderGroups {
	g := senderGroups{index: make(map[common.Address]int, len(txs))}
	of := make([]int, len(txs))
	var counts []int
	for i, tx := range txs {
		n, ok := g.index[tx.Sender()]
		if !ok {
			n = len(counts)
			g.index[tx.Sender()] = n
			counts = append(counts, 0)
		}
		of[i] = n
		counts[n]++
	}
	// One backing array, so a block of single-transaction senders does not allocate per sender.
	backing := make([]int, len(txs))
	g.txs = make([][]int, len(counts))
	for n, count := range counts {
		g.txs[n], backing = backing[:0:count], backing[count:]
	}
	for i, n := range of {
		g.txs[n] = append(g.txs[n], i)
	}
	return g
}

// orderPlan is a block's canonical order under a base fee and the assumption that every transaction is
// authorized and each sender's next nonce is the lowest it has in the block. The canonical order depends on
// nothing else, so the plan is exact when they hold.
type orderPlan struct {
	senders senderGroups
	baseFee *big.Int
	// nonces is the assumed next nonce of each sender.
	nonces  []uint64
	ordered []abevm.EvmTx
}

// planOrder orders txs ahead of the block's turn.
func planOrder(baseFee *big.Int, txs []abevm.EvmTx) *orderPlan {
	p := &orderPlan{senders: groupBySender(txs), baseFee: baseFee}
	p.nonces = make([]uint64, len(p.senders.txs))
	for n, group := range p.senders.txs {
		p.nonces[n] = txs[group[0]].Nonce()
		for _, i := range group[1:] {
			p.nonces[n] = min(p.nonces[n], txs[i].Nonce())
		}
	}
	p.ordered = abevm.CanonicalOrder{
		BaseFee:  baseFee,
		GetNonce: func(addr common.Address) uint64 { return p.nonces[p.senders.index[addr]] },
		Txs:      txs,
	}.Run()
	return p
}

// holds reports whether what the plan assumed is what the block runs at.
func (p *orderPlan) holds(baseFee *big.Int, heads []senderHead) bool {
	if p.ordered == nil || (p.baseFee == nil) != (baseFee == nil) || (baseFee != nil && p.baseFee.Cmp(baseFee) != 0) {
		return false
	}
	for n := range heads {
		if heads[n].nonce != p.nonces[n] || heads[n].unauthorized != nil {
			return false
		}
	}
	return true
}

// senderHead is what a block needs of a sender's state before it orders the sender's transactions.
type senderHead struct {
	nonce uint64
	// unauthorized holds the sender's transactions that its key in state does not authorize.
	unauthorized []abevm.DroppedTx
}

// readSenders reads every sender's nonce from source, and checks its transactions against its PQ key there.
func (e *Executor) readSenders(ctx context.Context, txs []abevm.EvmTx, senders senderGroups, source StateReader) ([]senderHead, error) {
	heads := make([]senderHead, len(senders.txs))
	pqActive := len(source.GetCode(abevm.PQRegistry)) > 0
	read := func(n int) {
		group := senders.txs[n]
		sender := txs[group[0]].Sender()
		heads[n].nonce = source.GetNonce(sender)
		var key abevm.PQKeyID
		if pqActive {
			key = abevm.PQKeyOf(source, sender)
		}
		for _, i := range group {
			if err := abevm.CheckAuthorized(txs[i], key, source); err != nil {
				heads[n].unauthorized = append(heads[n].unauthorized, abevm.DroppedTx{Index: i, Err: err})
			}
		}
	}
	if e.occPool != nil && !e.closed.Load() && len(heads) >= occParallelNoncePrefetchThreshold {
		var claimed atomic.Int64
		const chunk = 16
		err := e.occPool.Run(ctx, len(heads), func(workerCtx context.Context, _ int, _ int) error {
			for {
				end := int(claimed.Add(chunk))
				start := end - chunk
				if start >= len(heads) {
					return nil
				}
				if err := workerCtx.Err(); err != nil {
					return err
				}
				for n := start; n < min(end, len(heads)); n++ {
					heads[n] = senderHead{}
					read(n)
				}
			}
		})
		if !errors.Is(err, errOCCWorkerPoolClosed) {
			return heads, err
		}
	}
	for n := range heads {
		heads[n] = senderHead{}
		read(n)
	}
	return heads, ctx.Err()
}

// authorizedTxs returns req's transactions without the unauthorized ones in heads, which it logs
// and counts.
func authorizedTxs(ctx context.Context, req PreparedBlock, senders senderGroups, heads []senderHead) []abevm.EvmTx {
	refused := make([]bool, len(req.Txs))
	count := 0
	for n := range senders.txs {
		for _, d := range heads[n].unauthorized {
			refused[d.Index] = true
			count++
			rejectedTxLogger.DebugContext(ctx, "Dropped an unauthorized transaction from a committed block",
				"height", req.Context.Number, "sender", req.Txs[d.Index].Sender(), "hash", req.Txs[d.Index].Hash(), "err", d.Err)
		}
	}
	executionMetrics.txsUnauthorized.Add(ctx, int64(count))
	kept := make([]abevm.EvmTx, 0, len(req.Txs)-count)
	for i, tx := range req.Txs {
		if !refused[i] {
			kept = append(kept, tx)
		}
	}
	return kept
}
