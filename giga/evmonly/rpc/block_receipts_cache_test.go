package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBlockReceiptsCacheLoadsEachBlockOnce(t *testing.T) {
	var cache blockReceiptsCache
	var loads atomic.Int32
	release := make(chan struct{})
	load := func() (json.RawMessage, error) {
		loads.Add(1)
		<-release
		return json.RawMessage(`[1]`), nil
	}

	const readers = 16
	var wg sync.WaitGroup
	results := make([]json.RawMessage, readers)
	for i := range readers {
		wg.Go(func() {
			got, err := cache.get(t.Context(), common.HexToHash("0x1"), load)
			assert.NoError(t, err)
			results[i] = got
		})
	}
	close(release)
	wg.Wait()
	for _, got := range results {
		require.JSONEq(t, `[1]`, string(got))
	}
	require.Equal(t, int32(1), loads.Load())

	other, err := cache.get(t.Context(), common.HexToHash("0x2"), func() (json.RawMessage, error) {
		return json.RawMessage(`[2]`), nil
	})
	require.NoError(t, err)
	require.JSONEq(t, `[2]`, string(other))
}

func TestBlockReceiptsCacheDoesNotRetainFailures(t *testing.T) {
	var cache blockReceiptsCache
	hash := common.HexToHash("0x1")
	loadErr := errors.New("read failed")

	_, err := cache.get(t.Context(), hash, func() (json.RawMessage, error) { return nil, loadErr })
	require.ErrorIs(t, err, loadErr)
	require.Panics(t, func() {
		_, _ = cache.get(t.Context(), hash, func() (json.RawMessage, error) { panic("load panicked") })
	})

	got, err := cache.get(t.Context(), hash, func() (json.RawMessage, error) { return json.RawMessage(`[]`), nil })
	require.NoError(t, err)
	require.Equal(t, `[]`, string(got))
}

// TestBlockReceiptsCacheWaiters checks that a reader waiting on another's load stops when its own
// request is cancelled, and loads for itself when that load fails.
func TestBlockReceiptsCacheWaiters(t *testing.T) {
	var cache blockReceiptsCache
	hash := common.HexToHash("0x1")
	loading, release := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		_, err := cache.get(t.Context(), hash, func() (json.RawMessage, error) {
			close(loading)
			<-release
			return nil, context.Canceled
		})
		assert.ErrorIs(t, err, context.Canceled)
	})
	<-loading

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := cache.get(cancelled, hash, func() (json.RawMessage, error) { return json.RawMessage(`[]`), nil })
	require.ErrorIs(t, err, context.Canceled)

	wg.Go(func() {
		got, err := cache.get(t.Context(), hash, func() (json.RawMessage, error) { return json.RawMessage(`[3]`), nil })
		assert.NoError(t, err)
		assert.Equal(t, `[3]`, string(got))
	})
	close(release)
	wg.Wait()
}

func TestBlockReceiptsCacheBoundsRetainedBytes(t *testing.T) {
	var cache blockReceiptsCache
	var loads int
	get := func(hash common.Hash, size int) {
		_, err := cache.get(t.Context(), hash, func() (json.RawMessage, error) {
			loads++
			return make(json.RawMessage, size), nil
		})
		require.NoError(t, err)
	}
	first, second, third := common.HexToHash("0x1"), common.HexToHash("0x2"), common.HexToHash("0x3")
	half := blockReceiptsCacheBytes / 2

	get(first, half)
	get(second, half)
	get(first, half)
	require.Equal(t, 2, loads)

	// A third half evicts the least recently requested entry, which is second.
	get(third, half)
	get(first, half)
	require.Equal(t, 3, loads)
	get(second, half)
	require.Equal(t, 4, loads)
	require.LessOrEqual(t, cache.bytes, blockReceiptsCacheBytes)

	// A result larger than the bound is returned but never retained, and evicts nothing.
	oversized := common.HexToHash("0x4")
	get(oversized, blockReceiptsCacheBytes+1)
	get(oversized, blockReceiptsCacheBytes+1)
	require.Equal(t, 6, loads)
	get(second, half)
	require.Equal(t, 6, loads)
	require.Len(t, cache.entries, 2)
}
