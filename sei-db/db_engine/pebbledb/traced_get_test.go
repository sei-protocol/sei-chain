package pebbledb

import (
	"testing"

	"github.com/stretchr/testify/require"

	errorutils "github.com/sei-protocol/sei-chain/sei-db/common/errors"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
)

// TracedGet answers exactly as Get does — same value, same not-found error, no neighbour key — and
// reports one seek per read with the block statistics of the lookup.
func TestTracedGetMatchesGet(t *testing.T) {
	withTestConfig(t, func(t *testing.T, cfg PebbleDBConfig) {
		db := openDB(t, &cfg)
		pdb := db.(*pebbleDB)
		require.NoError(t, db.Set([]byte("key1"), []byte("one"), types.WriteOptions{}))
		require.NoError(t, db.Set([]byte("key10"), []byte("ten"), types.WriteOptions{}))
		require.NoError(t, db.Flush()) // on disk, so the seek loads sstable blocks

		v, st, err := pdb.TracedGet([]byte("key1"))
		require.NoError(t, err)
		require.Equal(t, []byte("one"), v)
		require.Equal(t, 1, st.Seeks)
		require.Positive(t, st.Duration)

		_, _, err = pdb.TracedGet([]byte("key"))
		require.ErrorIs(t, err, errorutils.ErrNotFound, "a prefix of a stored key is not that key")
		_, _, err = pdb.TracedGet([]byte("key2"))
		require.ErrorIs(t, err, errorutils.ErrNotFound)

		got, err := db.Get([]byte("key10"))
		require.NoError(t, err)
		tv, _, err := pdb.TracedGet([]byte("key10"))
		require.NoError(t, err)
		require.Equal(t, got, tv)
	})
}
