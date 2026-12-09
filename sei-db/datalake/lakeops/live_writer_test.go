package lakeops

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

func TestCheckNoLiveWriterPassesWhenNothingWrites(t *testing.T) {
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(1, 5)...)

	err := CheckNoLiveWriter(context.Background(), config, []string{"store", "missing"}, 10*time.Millisecond)
	require.NoError(t, err)
}

func TestCheckNoLiveWriterFailsWhenAStoreIsWritten(t *testing.T) {
	ctx := context.Background()
	config := newTestBucket(t)
	writeStore(t, config, "store", false, keysFrom(1, 5)...)
	writer, err := cdkdatalake.NewCDKDataLake(ctx, "store", false, config)
	require.NoError(t, err)

	err = checkNoLiveWriter(ctx, config, []string{"store"}, putAndFlush(writer, 6))
	require.ErrorContains(t, err, "something is writing it")
	require.NoError(t, writer.Close())
}

func TestCheckNoLiveWriterFailsWhenAStoreIsCreated(t *testing.T) {
	ctx := context.Background()
	config := newTestBucket(t)
	writer, err := cdkdatalake.NewCDKDataLake(ctx, "store", false, config)
	require.NoError(t, err)

	err = checkNoLiveWriter(ctx, config, []string{"store"}, putAndFlush(writer, 1))
	require.ErrorContains(t, err, "something is writing it")
	require.NoError(t, writer.Close())
}
