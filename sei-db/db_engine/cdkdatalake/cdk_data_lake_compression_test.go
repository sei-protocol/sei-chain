package cdkdatalake

import (
	"bytes"
	"context"
	"io"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	datalaketypes "github.com/sei-protocol/sei-chain/sei-db/datalake/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var _ threading.Pool = (*countingPool)(nil)

// countingPool is a threading.Pool that counts the tasks submitted to it.
type countingPool struct {
	// Runs the tasks.
	pool threading.Pool

	// The number of tasks submitted.
	submitted atomic.Int64
}

// Submit counts task and submits it to the underlying pool.
func (p *countingPool) Submit(task func()) {
	p.submitted.Add(1)
	p.pool.Submit(task)
}

// Close closes the underlying pool.
func (p *countingPool) Close() {
	p.pool.Close()
}

// requireIteratedValues requires that an iterator from key 0 visits values in order, at keys 0, 1, 2 and so on.
func requireIteratedValues(t *testing.T, iterator datalaketypes.DataLakeIterator, values [][]byte) {
	ctx := context.Background()
	defer func() { require.NoError(t, iterator.Close()) }()
	for i, value := range values {
		ok, err := iterator.Next(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(i), iterator.Key())
		iterated, err := iterator.Value(ctx)
		require.NoError(t, err)
		require.True(t, bytes.Equal(value, iterated), "key %d", i)
	}
	ok, err := iterator.Next(ctx)
	require.NoError(t, err)
	require.False(t, ok)
}

// requireStreamedValue requires that GetStream() of key returns value.
func requireStreamedValue(t *testing.T, lake datalaketypes.DataLake, key uint64, value []byte) {
	stream, ok, err := lake.GetStream(context.Background(), key)
	require.NoError(t, err)
	require.True(t, ok)
	streamed, err := io.ReadAll(stream)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	require.True(t, bytes.Equal(value, streamed), "key %d", key)
}

func TestCDKDataLakeRoundTripsWithCompressionOnAndOff(t *testing.T) {
	ctx := context.Background()
	for _, compression := range testCompressions {
		config := DefaultTestDataLakeConfig(t.TempDir())
		config.Compression = compression
		lake := openTestDataLake(t, "store", false, config)

		values := testValues()
		for i, value := range values {
			if i%2 == 0 {
				require.NoError(t, lake.Put(ctx, uint64(i), value))
			} else {
				require.NoError(t, lake.PutStream(ctx, uint64(i), newTestStream(value)))
			}
		}
		require.NoError(t, lake.Flush(ctx))

		storeBucket := openTestStoreBucket(t, config, "store")
		for i, value := range values {
			key := uint64(i)
			got, ok, err := lake.Get(ctx, key)
			require.NoError(t, err)
			require.True(t, ok)
			require.True(t, bytes.Equal(value, got), "compression %d, key %d", compression, key)
			requireStreamedValue(t, lake, key, value)

			object, _, ok, err := storeBucket.Get(ctx, key, 0)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, testDataObjectHeader(CurrentDataSerializationSchema, compression),
				object[:DataObjectHeaderSize])
		}
		for _, prefetch := range []bool{false, true} {
			iterator, err := lake.Iterator(ctx, 0, prefetch, false)
			require.NoError(t, err)
			requireIteratedValues(t, iterator, values)
		}
	}
}

func TestCDKDataLakeReadsValuesWrittenWithEitherCompression(t *testing.T) {
	ctx := context.Background()
	values := [][]byte{testValue(0), bytes.Repeat([]byte("snapshot"), 1<<16)} // 512 KiB
	for _, writerCompression := range testCompressions {
		config := DefaultTestDataLakeConfig(t.TempDir())
		config.Compression = writerCompression
		writer, err := NewCDKDataLake(ctx, "store", false, config, noPool())
		require.NoError(t, err)
		for key, value := range values {
			require.NoError(t, writer.Put(ctx, uint64(key), value))
		}
		require.NoError(t, writer.Close())

		for _, readerCompression := range testCompressions {
			config.Compression = readerCompression
			reader, err := NewCDKDataLake(ctx, "store", false, config, noPool())
			require.NoError(t, err)
			for key, value := range values {
				got, ok, err := reader.Get(ctx, uint64(key))
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, value, got)
				requireStreamedValue(t, reader, uint64(key), value)
			}
			require.NoError(t, reader.Close())

			readOnly := openTestReadOnlyDataLake(t, "store", config)
			iterator, err := readOnly.Iterator(ctx, 0, true, false)
			require.NoError(t, err)
			requireIteratedValues(t, iterator, values)
		}
	}
}

func TestCDKDataLakePutAboveTheLimitFailsWithoutFailingTheStore(t *testing.T) {
	ctx := context.Background()
	for _, compression := range testCompressions {
		config := DefaultTestDataLakeConfig(t.TempDir())
		config.Compression = compression
		config.MaxValueSize = 100
		lake := openTestDataLake(t, "store", false, config)

		require.ErrorContains(t, lake.Put(ctx, 1, make([]byte, 101)), "larger than the limit")
		require.NoError(t, lake.Put(ctx, 1, make([]byte, 100)))
		require.NoError(t, lake.Flush(ctx))
		value, ok, err := lake.Get(ctx, 1)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, make([]byte, 100), value)
	}
}

func TestCDKDataLakeStreamPutAboveTheLimitFailsTheStore(t *testing.T) {
	ctx := context.Background()
	for _, compression := range testCompressions {
		config := DefaultTestDataLakeConfig(t.TempDir())
		config.Compression = compression
		config.MaxValueSize = 100
		lake := openTestDataLake(t, "store", false, config)

		stream := newTestStream(make([]byte, 101))
		require.NoError(t, lake.PutStream(ctx, 1, stream))
		require.ErrorContains(t, lake.Flush(ctx), "larger than the limit")
		require.ErrorContains(t, lake.Put(ctx, 2, nil), "larger than the limit")
		require.Equal(t, 0, stream.resets, "a failure of the stream itself is not retried")
		require.True(t, stream.closed)
	}
}

func TestCDKDataLakeReadsAboveTheLimitFail(t *testing.T) {
	ctx := context.Background()
	small := bytes.Repeat([]byte("snapshot"), 125)
	large := make([]byte, 4<<10) // 4 KiB
	for _, compression := range testCompressions {
		config := DefaultTestDataLakeConfig(t.TempDir())
		config.Compression = compression
		config.MaxValueSize = 0
		writer, err := NewCDKDataLake(ctx, "store", false, config, noPool())
		require.NoError(t, err)
		require.NoError(t, writer.Put(ctx, 1, small))
		require.NoError(t, writer.Put(ctx, 2, large))
		require.NoError(t, writer.Close())

		config.MaxValueSize = uint64(len(small)) - 1
		lake := openTestDataLake(t, "store", false, config)
		for _, key := range []uint64{1, 2} {
			_, _, err = lake.Get(ctx, key)
			require.ErrorContains(t, err, "larger than the limit",
				"compression %d, key %d", compression, key)

			stream, ok, err := lake.GetStream(ctx, key)
			require.NoError(t, err)
			require.True(t, ok)
			_, err = io.ReadAll(stream)
			require.ErrorContains(t, err, "larger than the limit",
				"compression %d, key %d", compression, key)
			require.NoError(t, stream.Close())
		}
	}
}

func TestCDKDataLakeRefusesObjectsAboveTheLimitBeforeReadingThem(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestDataLakeConfig(t.TempDir())
	config.Compression = CompressionNone
	config.MaxValueSize = 0
	writer, err := NewCDKDataLake(ctx, "store", false, config, noPool())
	require.NoError(t, err)
	require.NoError(t, writer.Put(ctx, 1, make([]byte, 4<<10))) // 4 KiB
	require.NoError(t, writer.Close())

	config.MaxValueSize = 1 << 10 // 1 KiB
	lake := openTestDataLake(t, "store", false, config)
	_, _, err = lake.Get(ctx, 1)
	require.ErrorContains(t, err, "data object is 4104 bytes, larger than the limit")
}

func TestCDKDataLakeRunsOnAGivenPoolAndLeavesItOpen(t *testing.T) {
	ctx := context.Background()
	config := DefaultTestDataLakeConfig(t.TempDir())
	pool := &countingPool{pool: threading.NewFixedPool("test", 1, 1)}
	defer pool.Close()

	lake, err := NewCDKDataLake(ctx, "store", false, config, utils.Some[threading.Pool](pool))
	require.NoError(t, err)
	require.NoError(t, lake.Put(ctx, 1, testValue(1)))
	require.NoError(t, lake.Flush(ctx))
	value, ok, err := lake.Get(ctx, 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, testValue(1), value)
	require.NoError(t, lake.Close())
	require.Equal(t, int64(2), pool.submitted.Load(), "one task compresses the put, one decompresses the get")

	readOnly, found, err := OpenReadOnlyDataLake(ctx, "store", config, utils.Some[threading.Pool](pool))
	require.NoError(t, err)
	require.True(t, found)
	iterator, err := readOnly.Iterator(ctx, 1, false, false)
	require.NoError(t, err)
	ok, err = iterator.Next(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	value, err = iterator.Value(ctx)
	require.NoError(t, err)
	require.Equal(t, testValue(1), value)
	require.NoError(t, iterator.Close())
	require.NoError(t, readOnly.Close())
	require.Equal(t, int64(3), pool.submitted.Load())

	// Neither store closed the pool: a closed pool panics on Submit().
	done := make(chan struct{})
	pool.Submit(func() { close(done) })
	<-done
}
