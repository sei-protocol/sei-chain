package evmrpc

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/eth/tracers"
	storetypes "github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/stretchr/testify/require"
)

// TestTraceTransactionTimeoutReleasesSemaphore sends debug_traceTransaction
// through a replay that blocks in an SS-shaped skip loop. The
// first call returns the deadline, a concurrent call is rejected as busy, and
// the semaphore slot is free afterwards.
func TestTraceTransactionTimeoutReleasesSemaphore(t *testing.T) {
	t.Parallel()

	store := newSlowSkipStore()
	hash := common.HexToHash("0x01")
	k := newTestKeeperWithReceiptStore()
	ctxProvider := func(int64) sdk.Context { return sdk.Context{} }
	api := &DebugAPI{
		tracersAPI:         slowIterTracer{store: store},
		keeper:             k,
		ctxProvider:        ctxProvider,
		backend:            &Backend{keeper: k, ctxProvider: ctxProvider},
		traceCallSemaphore: make(chan struct{}, 1),
		traceTimeout:       50 * time.Millisecond,
	}

	firstErr := make(chan error, 1)
	go func() {
		_, err := api.TraceTransaction(t.Context(), hash, nil)
		firstErr <- err
	}()

	select {
	case <-store.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the replay did not enter the skip loop")
	}

	_, busyErr := api.TraceTransaction(t.Context(), hash, nil)
	require.ErrorIs(t, busyErr, errTraceConcurrencyLimit)

	select {
	case err := <-firstErr:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(2 * time.Second):
		t.Fatal("timed-out trace did not return")
	}

	select {
	case api.traceCallSemaphore <- struct{}{}:
		<-api.traceCallSemaphore
	default:
		t.Fatal("expected the timed-out trace to release the semaphore")
	}

	_, err := api.TraceTransaction(t.Context(), hash, nil)
	require.NotErrorIs(t, err, errTraceConcurrencyLimit)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

type slowSkipStore struct {
	entered chan struct{}
	once    sync.Once
}

func newSlowSkipStore() *slowSkipStore {
	return &slowSkipStore{entered: make(chan struct{})}
}

var (
	_ sdk.KVStore                = (*slowSkipStore)(nil)
	_ storetypes.ContextIterator = (*slowSkipStore)(nil)
)

func (s *slowSkipStore) skipUntilCancelled(ctx context.Context) {
	s.once.Do(func() { close(s.entered) })
	for {
		if err := ctx.Err(); err != nil {
			panic(err)
		}
		time.Sleep(time.Millisecond)
	}
}

func (s *slowSkipStore) IteratorWithContext(ctx context.Context, _, _ []byte) storetypes.Iterator {
	s.skipUntilCancelled(ctx)
	return &emptyTraceIter{}
}

func (s *slowSkipStore) ReverseIteratorWithContext(ctx context.Context, _, _ []byte) storetypes.Iterator {
	s.skipUntilCancelled(ctx)
	return &emptyTraceIter{}
}

func (s *slowSkipStore) Iterator(_, _ []byte) storetypes.Iterator {
	panic("Iterator called without context; expected IteratorWithContext")
}

func (s *slowSkipStore) ReverseIterator(_, _ []byte) storetypes.Iterator {
	panic("ReverseIterator called without context; expected ReverseIteratorWithContext")
}

func (s *slowSkipStore) GetStoreType() sdk.StoreType { return sdk.StoreTypeDB }
func (s *slowSkipStore) CacheWrap(sdk.StoreKey) sdk.CacheWrap {
	panic("not implemented")
}
func (s *slowSkipStore) CacheWrapWithTrace(sdk.StoreKey, io.Writer, sdk.TraceContext) sdk.CacheWrap {
	panic("not implemented")
}
func (s *slowSkipStore) Get([]byte) []byte               { return nil }
func (s *slowSkipStore) Has([]byte) bool                 { return false }
func (s *slowSkipStore) Set(_, _ []byte)                 {}
func (s *slowSkipStore) Delete([]byte)                   {}
func (s *slowSkipStore) GetWorkingHash() ([]byte, error) { return nil, nil }
func (s *slowSkipStore) VersionExists(int64) bool        { return true }
func (s *slowSkipStore) DeleteAll(_, _ []byte) error     { return nil }
func (s *slowSkipStore) GetAllKeyStrsInRange(_, _ []byte) []string {
	return nil
}

type emptyTraceIter struct{}

func (emptyTraceIter) Domain() ([]byte, []byte) { return nil, nil }
func (emptyTraceIter) Valid() bool              { return false }
func (emptyTraceIter) Next()                    {}
func (emptyTraceIter) Key() []byte              { return nil }
func (emptyTraceIter) Value() []byte            { return nil }
func (emptyTraceIter) Error() error             { return nil }
func (emptyTraceIter) Close() error             { return nil }

type oneStoreMS struct {
	fakeMultiStore
	kv sdk.KVStore
}

func (m *oneStoreMS) GetKVStore(sdk.StoreKey) sdk.KVStore { return m.kv }

// slowIterTracer is a txTracer whose TraceTransaction iterates over store.
type slowIterTracer struct {
	txTracer
	store *slowSkipStore
}

func (s slowIterTracer) TraceTransaction(ctx context.Context, hash common.Hash, _ *tracers.TraceConfig) (_ interface{}, err error) {
	defer recoverTracePanic(&err, "tx: "+hash.Hex())
	key := sdk.NewKVStoreKey("evm")
	sdkCtx := sdk.NewContext(&oneStoreMS{kv: s.store}, tmproto.Header{}, false).WithContext(ctx)
	iter := sdkCtx.KVStore(key).Iterator(nil, nil)
	defer func() { _ = iter.Close() }()
	for ; iter.Valid(); iter.Next() {
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("slow iteration returned without deadline")
}
