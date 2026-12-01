package commitment

import (
	"bytes"
	"context"
	stderrors "errors"
	"io"

	"cosmossdk.io/errors"
	ics23 "github.com/confio/ics23/go"
	"github.com/sei-protocol/sei-chain/sei-cosmos/store/cachekv"
	"github.com/sei-protocol/sei-chain/sei-cosmos/store/tracekv"
	"github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/storev2/query"
	sdkerrors "github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
	seidbproto "github.com/sei-protocol/sei-chain/sei-db/proto"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/migration"
	sctypes "github.com/sei-protocol/sei-chain/sei-db/state_db/sc/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/crypto"
)

var (
	_ types.CommitKVStore = (*Store)(nil)
	_ types.Queryable     = (*Store)(nil)
)

// Store Implements types.KVStore and CommitKVStore.
type Store struct {
	tree           sctypes.CommitKVStore
	changeSet      seidbproto.ChangeSet
	subspaceLimits query.Limits
}

func NewStore(tree sctypes.CommitKVStore, subspaceLimits query.Limits) *Store {
	return &Store{
		tree:           tree,
		subspaceLimits: subspaceLimits,
	}
}

func (st *Store) Commit(_ bool) types.CommitID {
	panic("memiavl store is not supposed to be committed alone")
}

func (st *Store) LastCommitID() types.CommitID {
	hash := st.tree.RootHash()
	return types.CommitID{
		Version: st.tree.Version(),
		Hash:    hash,
	}
}

// SetPruning panics as pruning options should be provided at initialization
// since IAVl accepts pruning options directly.
func (st *Store) SetPruning(_ types.PruningOptions) {
	panic("cannot set pruning options on an initialized IAVL store")
}

// SetPruning panics as pruning options should be provided at initialization
// since IAVl accepts pruning options directly.
func (st *Store) GetPruning() types.PruningOptions {
	panic("cannot get pruning options on an initialized IAVL store")
}

func (st *Store) GetWorkingHash() ([]byte, error) {
	panic("not implemented")
}

// Implements Store.
func (st *Store) GetStoreType() types.StoreType {
	return types.StoreTypeIAVL
}

func (st *Store) CacheWrap(k types.StoreKey) types.CacheWrap {
	return cachekv.NewStore(st, k, types.DefaultCacheSizeLimit)
}

// CacheWrapWithTrace implements the Store interface.
func (st *Store) CacheWrapWithTrace(k types.StoreKey, w io.Writer, tc types.TraceContext) types.CacheWrap {
	return cachekv.NewStore(tracekv.NewStore(st, w, tc), k, types.DefaultCacheSizeLimit)
}

// Implements types.KVStore.
//
// we assume Set is only called in `Commit`, so the written state is only visible after commit.
func (st *Store) Set(key, value []byte) {
	st.changeSet.Pairs = append(st.changeSet.Pairs, &seidbproto.KVPair{
		Key: key, Value: value,
	})
}

// Implements types.KVStore.
func (st *Store) Get(key []byte) []byte {
	return st.tree.Get(key)
}

// Implements types.KVStore.
func (st *Store) Has(key []byte) bool {
	return st.tree.Has(key)
}

// Implements types.KVStore.
//
// we assume Delete is only called in `Commit`, so the written state is only visible after commit.
func (st *Store) Delete(key []byte) {
	st.changeSet.Pairs = append(st.changeSet.Pairs, &seidbproto.KVPair{
		Key: key, Delete: true,
	})
}

func (st *Store) Iterator(start, end []byte) types.Iterator {
	return st.tree.Iterator(start, end, true)
}

func (st *Store) ReverseIterator(start, end []byte) types.Iterator {
	return st.tree.Iterator(start, end, false)
}

// SetInitialVersion sets the initial version of the IAVL tree. It is used when
// starting a new chain at an arbitrary height.
// implements interface StoreWithInitialVersion
func (st *Store) SetInitialVersion(_ int64) {
	panic("memiavl store's SetInitialVersion is not supposed to be called directly")
}

// PopChangeSet returns the change set and clear it
func (st *Store) PopChangeSet() seidbproto.ChangeSet {
	cs := st.changeSet
	st.changeSet = seidbproto.ChangeSet{}
	return cs
}

// HasPendingChanges reports whether writes have been buffered since the
// last PopChangeSet, without consuming them.
func (st *Store) HasPendingChanges() bool {
	return len(st.changeSet.Pairs) > 0
}

func (st *Store) Query(ctx context.Context, req abci.RequestQuery) (res abci.ResponseQuery) {
	if req.Height > 0 && req.Height != st.tree.Version() {
		return sdkerrors.QueryResult(errors.Wrap(sdkerrors.ErrInvalidHeight, "invalid height"))
	}
	res.Height = st.tree.Version()

	switch req.Path {
	case "/key": // get by key
		res.Key = req.Data // data holds the key bytes
		res.Value = st.tree.Get(res.Key)
		if !req.Prove {
			break
		}

		// get proof from tree and convert to merkle.Proof before adding to result
		commitmentProof, err := st.proofOf(res.Key)
		if err != nil {
			return sdkerrors.QueryResult(err)
		}
		op := types.NewIavlCommitmentOp(res.Key, commitmentProof)
		res.ProofOps = &crypto.ProofOps{Ops: []crypto.ProofOp{op.ProofOp()}}
	case "/subspace":
		res.Key = req.Data
		bz, err := query.ScanSubspace(ctx, st, req.Data, st.subspaceLimits)
		if err != nil {
			return sdkerrors.QueryResult(err)
		}
		res.Value = bz
	default:
		return sdkerrors.QueryResult(errors.Wrapf(sdkerrors.ErrUnknownRequest, "unexpected query path: %v", req.Path))
	}

	return res
}

// proofOf returns the tree's proof of key. A tree that can refuse to prove its keys reports the
// refusal as ErrNotSupported.
func (st *Store) proofOf(key []byte) (*ics23.CommitmentProof, error) {
	prover, ok := st.tree.(interface {
		ProofOf(key []byte) (*ics23.CommitmentProof, error)
	})
	if !ok {
		return st.tree.GetProof(key), nil
	}
	proof, err := prover.ProofOf(key)
	if stderrors.Is(err, migration.ErrProofNotSupported) {
		return nil, errors.Wrap(sdkerrors.ErrNotSupported, err.Error())
	}
	return proof, err
}

func (st *Store) VersionExists(version int64) bool {
	// one version per SC tree
	return version == st.tree.Version()
}

func (st *Store) DeleteAll(start, end []byte) error {
	iter := st.Iterator(start, end)
	var keys [][]byte
	for ; iter.Valid(); iter.Next() {
		keys = append(keys, iter.Key())
	}
	if err := iter.Close(); err != nil {
		return err
	}
	for _, key := range keys {
		st.Delete(key)
	}
	return nil
}

func (st *Store) GetAllKeyStrsInRange(start, end []byte) (res []string) {
	iter := st.Iterator(start, end)
	defer func() { _ = iter.Close() }()
	for ; iter.Valid(); iter.Next() {
		res = append(res, string(iter.Key()))
	}
	return
}

func (st *Store) GetChangedPairs(prefix []byte) (res []*seidbproto.KVPair) {
	// not sure if we can assume pairs are sorted or not, so be conservative
	// here and iterate through everything
	for _, p := range st.changeSet.Pairs {
		if bytes.HasPrefix(p.Key, prefix) {
			res = append(res, p)
		}
	}
	return
}
