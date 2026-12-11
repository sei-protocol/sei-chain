package lakeops

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

func TestCheckNoLiveWriterPassesWhenNothingWrites(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(1, 5)...)

	err := CheckNoLiveWriter(context.Background(), config, []string{"store", "missing"}, 10*time.Millisecond)
	require.NoError(t, err)
}

func TestCheckNoLiveWriterFailsWhenAStoreIsWritten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// fileblob names temp files after time.Now, which synctest freezes, so keep them per test.
		t.Setenv("TMPDIR", t.TempDir())
		ctx := context.Background()
		config := newTestBucket(t)
		writeStore(t, config, "store", false, keysFrom(1, 5)...)
		writer, err := cdkdatalake.NewCDKDataLake(ctx, "store", false, config, utils.None[threading.Pool]())
		require.NoError(t, err)
		written := make(chan error, 1)
		go putAfter(writer, 6, 50*time.Millisecond, written)

		err = CheckNoLiveWriter(ctx, config, []string{"store"}, 500*time.Millisecond)
		require.ErrorContains(t, err, "something is writing it")
		require.NoError(t, <-written)
		require.NoError(t, writer.Close())
	})
}

func TestCheckNoLiveWriterFailsWhenAStoreIsCreated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// fileblob names temp files after time.Now, which synctest freezes, so keep them per test.
		t.Setenv("TMPDIR", t.TempDir())
		ctx := context.Background()
		config := newTestBucket(t)
		writer, err := cdkdatalake.NewCDKDataLake(ctx, "store", false, config, utils.None[threading.Pool]())
		require.NoError(t, err)
		written := make(chan error, 1)
		go putAfter(writer, 1, 50*time.Millisecond, written)

		err = CheckNoLiveWriter(ctx, config, []string{"store"}, 500*time.Millisecond)
		require.ErrorContains(t, err, "something is writing it")
		require.NoError(t, <-written)
		require.NoError(t, writer.Close())
	})
}
