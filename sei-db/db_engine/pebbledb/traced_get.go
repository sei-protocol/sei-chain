package pebbledb

import (
	"bytes"
	"fmt"
	"time"

	"github.com/cockroachdb/pebble/v2"

	errorutils "github.com/sei-protocol/sei-chain/sei-db/common/errors"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
)

var _ types.TracedReader = (*pebbleDB)(nil)

// TracedGet is Get with the engine's per-read statistics attached (types.TracedReader). It is an
// experiment-only surface for the gas-repricing SLOAD cache-miss pilot.
//
// pebble's Get exposes no per-call statistics, so the read is issued through an Iterator positioned
// with SeekPrefixGE on the key — the same operation Get performs internally (pebble.DB.Get builds a
// getIter and seeks it with SeekPrefixGE on key[:Split(key)], and this database's comparer is the
// default one, whose Split is the whole key), with the bloom filters consulted the same way — and the
// iterator's InternalStats say how many block bytes the seek loaded, how many of them the block cache
// already held, and how long the block fetches that missed it took. The route differs from Get in the
// objects it builds (a full Iterator rather than the lighter getIter), so its timing is instrumented
// timing, not Get's.
func (p *pebbleDB) TracedGet(key []byte) ([]byte, types.ReadStats, error) {
	var st types.ReadStats
	if p.db == nil {
		return nil, st, fmt.Errorf("pebbleDB: traced read on closed database")
	}
	p.operationMetrics.AddRead(1)
	// The upper bound is the smallest key above key, so the iterator cannot step past it.
	upper := make([]byte, len(key)+1)
	copy(upper, key)
	t0 := time.Now()
	iter, err := p.db.NewIter(&pebble.IterOptions{LowerBound: key, UpperBound: upper})
	if err != nil {
		return nil, st, fmt.Errorf("pebbleDB: traced read: new iterator: %w", err)
	}
	valid := iter.SeekPrefixGE(key)
	var value []byte
	found := false
	if valid && bytes.Equal(iter.Key(), key) {
		v, verr := iter.ValueAndErr()
		if verr != nil {
			_ = iter.Close()
			return nil, st, fmt.Errorf("pebbleDB: traced read: value: %w", verr)
		}
		value = bytes.Clone(v)
		found = true
	}
	stats := iter.Stats()
	st.Duration = time.Since(t0)
	st.BlockBytes = stats.InternalStats.BlockBytes
	st.BlockBytesInCache = stats.InternalStats.BlockBytesInCache
	st.BlockReadDuration = stats.InternalStats.BlockReadDuration
	st.PointCount = stats.InternalStats.PointCount
	st.Seeks = stats.ForwardSeekCount[pebble.InterfaceCall]
	if cerr := iter.Close(); cerr != nil {
		return nil, st, fmt.Errorf("pebbleDB: traced read: close iterator: %w", cerr)
	}
	if !found {
		return nil, st, errorutils.ErrNotFound
	}
	return value, st, nil
}
