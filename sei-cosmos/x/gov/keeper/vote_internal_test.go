package keeper

import (
	"testing"

	"github.com/stretchr/testify/require"
	dbm "github.com/tendermint/tm-db"

	"github.com/sei-protocol/sei-chain/sei-cosmos/store/dbadapter"
	storetypes "github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
)

// closeTrackingStore records how many of its iterators are still open.
type closeTrackingStore struct {
	storetypes.KVStore
	open int
}

func (s *closeTrackingStore) Iterator(start, end []byte) storetypes.Iterator {
	s.open++
	return &closeTrackingIterator{Iterator: s.KVStore.Iterator(start, end), store: s}
}

func (s *closeTrackingStore) ReverseIterator(start, end []byte) storetypes.Iterator {
	s.open++
	return &closeTrackingIterator{Iterator: s.KVStore.ReverseIterator(start, end), store: s}
}

type closeTrackingIterator struct {
	storetypes.Iterator
	store *closeTrackingStore
}

func (it *closeTrackingIterator) Close() error {
	it.store.open--
	return it.Iterator.Close()
}

// panickingIteratorStore panics whenever an iterator is opened.
type panickingIteratorStore struct {
	storetypes.KVStore
}

func (panickingIteratorStore) Iterator(_, _ []byte) storetypes.Iterator {
	panic("iterator unavailable")
}

func (panickingIteratorStore) ReverseIterator(_, _ []byte) storetypes.Iterator {
	panic("iterator unavailable")
}

func newMemStore(t *testing.T, keys ...string) storetypes.KVStore {
	t.Helper()
	store := dbadapter.Store{DB: dbm.NewMemDB()}
	for _, key := range keys {
		store.Set([]byte(key), []byte(key))
	}
	return store
}

func TestVisibleVotesStoreIteratorClosesChildren(t *testing.T) {
	for _, ascending := range []bool{true, false} {
		archived := &closeTrackingStore{KVStore: newMemStore(t, "a", "c")}
		pending := &closeTrackingStore{KVStore: newMemStore(t, "b")}
		store := visibleVotesStore{KVStore: pending, archived: archived, storeKey: sdk.NewKVStoreKey("gov")}

		iter := openIterator(store, nil, nil, ascending)
		var keys []string
		for ; iter.Valid(); iter.Next() {
			keys = append(keys, string(iter.Key()))
		}
		require.NoError(t, iter.Close())

		if ascending {
			require.Equal(t, []string{"a", "b", "c"}, keys)
		} else {
			require.Equal(t, []string{"c", "b", "a"}, keys)
		}
		require.Zero(t, archived.open)
		require.Zero(t, pending.open)
	}
}

func TestVisibleVotesStoreIteratorClosesArchivedOnPanic(t *testing.T) {
	for _, ascending := range []bool{true, false} {
		archived := &closeTrackingStore{KVStore: newMemStore(t, "a")}
		store := visibleVotesStore{
			KVStore:  panickingIteratorStore{KVStore: newMemStore(t)},
			archived: archived,
			storeKey: sdk.NewKVStoreKey("gov"),
		}

		require.PanicsWithValue(t, "iterator unavailable", func() {
			openIterator(store, nil, nil, ascending)
		})
		require.Zero(t, archived.open)
	}
}
