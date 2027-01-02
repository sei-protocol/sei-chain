package chstore

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sort"
	"sync"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
)

// pendingUndo indexes the blocks in the filling and writing batches in height order.
type pendingUndo struct {
	mu     sync.RWMutex
	blocks []pendingBlock
	added  chan struct{}
}

// pendingBlock identifies a block's rows in the exporter's existing columns.
type pendingBlock struct {
	batch                  *batch
	height                 uint64
	accounts, slots, codes rowRange
}

type rowRange struct{ start, end int }

func (p *pendingUndo) add(b *batch, block *archive.ExecutedBlock) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	accounts, slots, codes := len(b.accountRows.number), len(b.storageRows.number), len(b.codeRows.hash)
	if err := b.add(block); err != nil {
		return err
	}
	p.blocks = append(p.blocks, pendingBlock{
		batch:    b,
		height:   block.Number,
		accounts: rowRange{accounts, len(b.accountRows.number)},
		slots:    rowRange{slots, len(b.storageRows.number)},
		codes:    rowRange{codes, len(b.codeRows.hash)},
	})
	if p.added != nil {
		close(p.added)
	}
	p.added = make(chan struct{})
	return nil
}

// release removes the oldest batch before its buffers can be reused.
func (p *pendingUndo) release(b *batch) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blocks = slices.Delete(p.blocks, 0, b.blocks)
}

// readUndo returns the first change in (block, through], preferring earlier committed rows.
func readUndo[T any](
	ctx context.Context, r *Reader, block, through uint64,
	committed func(context.Context, uint64) (T, error),
	pending func(pendingBlock) (T, bool),
) (T, error) {
	var value T
	head := r.LatestBlock()
	if block < r.first || block > head || through < block {
		return value, archive.ErrNotFound
	}

	err := archive.ErrUnchanged
	if through > head {
		// Copy the pending answer and sample the boundary together. A batch
		// can finish writing while we wait for the local height.
		value, head, err = pendingValue(ctx, r.exporter, through, pending)
		if err != nil && !errors.Is(err, archive.ErrUnchanged) {
			return value, err
		}
	}
	if end := min(head, through); end > block {
		ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
		defer cancel()
		prior, readErr := committed(ctx, end)
		if !errors.Is(readErr, archive.ErrUnchanged) {
			return prior, readErr
		}
	}
	return value, err
}

// pendingValue returns the earliest pending match through the local height and the committed boundary.
func pendingValue[T any](ctx context.Context, e *Exporter, through uint64, find func(pendingBlock) (T, bool)) (T, uint64, error) {
	var zero T
	if e == nil {
		return zero, 0, archive.ErrNotFound
	}
	p := &e.pending
	p.mu.RLock()
	defer p.mu.RUnlock()
	if !e.covers(through) {
		ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
		defer cancel()
		for !e.covers(through) {
			added := p.added
			p.mu.RUnlock()
			err := e.waitForBlock(ctx, added)
			p.mu.RLock()
			if err != nil {
				return zero, 0, err
			}
		}
	}
	head := e.LatestBlock()
	if err := e.writeFailure(); err != nil && head < through {
		return zero, 0, err
	}
	for _, block := range p.blocks {
		if block.height <= head {
			continue
		}
		if block.height > through {
			break
		}
		if value, ok := find(block); ok {
			return value, head, nil
		}
	}
	return zero, head, archive.ErrUnchanged
}

// covers reports whether the exporter has received height. The caller holds pending.mu.
func (e *Exporter) covers(height uint64) bool {
	blocks := e.pending.blocks
	return e.LatestBlock() >= height || len(blocks) > 0 && blocks[len(blocks)-1].height >= height
}

// waitForBlock waits for ArchiveBlock to receive a block that has already reached live state.
func (e *Exporter) waitForBlock(ctx context.Context, added <-chan struct{}) error {
	if err := e.writeFailure(); err != nil {
		return err
	}
	select {
	case <-added:
		return nil
	case <-e.stop:
		return archive.ErrNotFound
	case <-ctx.Done():
		return ctx.Err()
	}
}

// find searches a single block's sorted state changes.
func (r rowRange) find(compare func(int) int) (int, bool) {
	i, ok := sort.Find(r.end-r.start, func(i int) int { return compare(r.start + i) })
	return r.start + i, ok
}

func (b pendingBlock) account(addr common.Address) (gigatypes.Account, bool) {
	c := &b.batch.accountRows
	i, ok := b.accounts.find(func(i int) int { return bytes.Compare(addr[:], c.address.Row(i)) })
	if !ok {
		return gigatypes.Account{}, false
	}
	return gigatypes.Account{Nonce: c.nonce[i], Balance: hashFromU256(c.balance[i]), CodeHash: c.codeHash[i]}, true
}

func (b pendingBlock) storage(addr common.Address, key common.Hash) (common.Hash, bool) {
	c := &b.batch.storageRows
	i, ok := b.slots.find(func(i int) int {
		if order := bytes.Compare(addr[:], c.address.Row(i)); order != 0 {
			return order
		}
		return bytes.Compare(key[:], c.slot[i][:])
	})
	if !ok {
		return common.Hash{}, false
	}
	return c.value[i], true
}

func (b pendingBlock) code(hash common.Hash) ([]byte, bool) {
	c := &b.batch.codeRows
	for i := b.codes.start; i < b.codes.end; i++ {
		if c.hash[i] == hash {
			return bytes.Clone(c.code.RowBytes(i)), true
		}
	}
	return nil, false
}
