package rpc

import (
	"container/list"
	"context"
	"encoding/json"
	"sync"

	"github.com/ethereum/go-ethereum/common"
)

// blockReceiptsCacheBytes bounds the encoded results a blockReceiptsCache retains.
const blockReceiptsCacheBytes = 64 << 20

// blockReceiptsCache holds the encoded eth_getBlockReceipts results of the most recently
// requested blocks, by block hash. Its zero value is an empty cache.
type blockReceiptsCache struct {
	// mu guards entries, recent, bytes, and each entry's retained element.
	mu      sync.Mutex
	entries map[common.Hash]*blockReceiptsEntry
	// recent orders the retained entries from most to least recently requested.
	recent list.List
	bytes  int
}

// blockReceiptsEntry is one block's encoded result, or the load that is producing it.
type blockReceiptsEntry struct {
	hash common.Hash
	// loaded is closed once encoded and err are set.
	loaded  chan struct{}
	encoded json.RawMessage
	err     error
	// retained is the entry's place in recent, or nil while loading. Guarded by the cache's mu.
	retained *list.Element
}

// get returns the encoded result for the block with hash, calling load to produce it unless
// it is retained or another caller is already loading it. Callers must not modify the result.
func (c *blockReceiptsCache) get(ctx context.Context, hash common.Hash, load func() (json.RawMessage, error)) (json.RawMessage, error) {
	for {
		entry, loader := c.entry(hash)
		if loader {
			c.load(entry, load)
			return entry.encoded, entry.err
		}
		select {
		case <-entry.loaded:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		// A failed load may be the loader's alone, such as its request being cancelled, so retry.
		if entry.err == nil {
			return entry.encoded, nil
		}
	}
}

// entry returns the entry for hash, and whether the caller must load it.
func (c *blockReceiptsCache) entry(hash common.Hash) (*blockReceiptsEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[hash]; ok {
		if entry.retained != nil {
			c.recent.MoveToFront(entry.retained)
		}
		return entry, false
	}
	if c.entries == nil {
		c.entries = make(map[common.Hash]*blockReceiptsEntry)
	}
	entry := &blockReceiptsEntry{hash: hash, loaded: make(chan struct{})}
	c.entries[hash] = entry
	return entry, true
}

// load fills entry from load and retains it when it succeeded and fits.
func (c *blockReceiptsCache) load(entry *blockReceiptsEntry, load func() (json.RawMessage, error)) {
	entry.err = errBlockReceiptsLoadAborted
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		defer close(entry.loaded)
		if entry.err != nil || len(entry.encoded) > blockReceiptsCacheBytes {
			delete(c.entries, entry.hash)
			return
		}
		entry.retained = c.recent.PushFront(entry)
		c.bytes += len(entry.encoded)
		for c.bytes > blockReceiptsCacheBytes {
			oldest := c.recent.Remove(c.recent.Back()).(*blockReceiptsEntry) //nolint:errcheck // recent holds only entries
			delete(c.entries, oldest.hash)
			c.bytes -= len(oldest.encoded)
		}
	}()
	entry.encoded, entry.err = load()
}
