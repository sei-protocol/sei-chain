package evmonly

import (
	"context"
	"sync"
	"sync/atomic"

	ethtypes "github.com/ethereum/go-ethereum/core/types"
)

type blockResultPool struct {
	free                chan *BlockResult
	overflowAllocations atomic.Uint64
}

type blockResultLease struct {
	pool   *blockResultPool
	result *BlockResult
	refs   atomic.Int32
}

func newBlockResultPool(size int) *blockResultPool {
	if size <= 0 {
		return nil
	}
	p := &blockResultPool{free: make(chan *BlockResult, size)}
	for range size {
		p.free <- &BlockResult{}
	}
	return p
}

func (p *blockResultPool) acquire(ctx context.Context, txCapacity int) (*BlockResult, error) {
	if p == nil {
		result := &BlockResult{}
		result.prepareForBlock(txCapacity)
		return result, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case result := <-p.free:
		result.prepareForBlock(txCapacity)
		lease := &blockResultLease{pool: p, result: result}
		lease.refs.Store(1)
		result.releaseMu.Lock()
		result.lease = lease
		result.releaseMu.Unlock()
		return result, nil
	default:
		p.overflowAllocations.Add(1)
		result := &BlockResult{}
		result.prepareForBlock(txCapacity)
		return result, nil
	}
}

func (p *blockResultPool) stats() BlockResultPoolStats {
	if p == nil {
		return BlockResultPoolStats{}
	}
	return BlockResultPoolStats{
		Capacity:            cap(p.free),
		Available:           len(p.free),
		OverflowAllocations: p.overflowAllocations.Load(),
	}
}

func (l *blockResultLease) retain() func() {
	if l == nil {
		return func() {}
	}
	l.refs.Add(1)
	var once sync.Once
	return func() {
		once.Do(l.release)
	}
}

func (l *blockResultLease) release() {
	if l == nil {
		return
	}
	if l.refs.Add(-1) != 0 {
		return
	}
	result := l.result
	result.resetForPool()
	l.pool.free <- result
}

func (r *BlockResult) retain() func() {
	if r == nil {
		return func() {}
	}
	r.releaseMu.Lock()
	lease := r.lease
	if lease == nil {
		r.releaseMu.Unlock()
		return func() {}
	}
	release := lease.retain()
	r.releaseMu.Unlock()
	return release
}

func (r *BlockResult) prepareForBlock(txCapacity int) {
	r.resetForPool()
	if cap(r.Txs) < txCapacity {
		r.Txs = make([]TxResult, 0, txCapacity)
	}
	if cap(r.Receipts) < txCapacity {
		r.Receipts = make(ethtypes.Receipts, 0, txCapacity)
	}
}

func (r *BlockResult) prepareIndexedResults(txCount int) {
	if cap(r.Txs) < txCount {
		r.Txs = make([]TxResult, txCount)
	} else {
		if len(r.Txs) > 0 {
			clear(r.Txs)
		}
		r.Txs = r.Txs[:txCount]
	}
	if cap(r.Receipts) < txCount {
		r.Receipts = make(ethtypes.Receipts, txCount)
	} else {
		if len(r.Receipts) > 0 {
			clear(r.Receipts)
		}
		r.Receipts = r.Receipts[:txCount]
	}
}

func (r *BlockResult) resetForPool() {
	r.releaseMu.Lock()
	defer r.releaseMu.Unlock()
	r.resetForPoolLocked()
}

func (r *BlockResult) resetForPoolLocked() {
	// Dropped rather than reset in place: the commit the set was handed to may still be reading it.
	r.ChangeSet = StateChangeSet{}
	clear(r.Txs)
	r.Txs = r.Txs[:0]
	clear(r.Receipts)
	r.Receipts = r.Receipts[:0]
	r.GasUsed = 0
	r.OCCStats = OCCStats{}
	r.lease = nil
}
