package bootstrap

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// blockStartArchive is a stateArchive that returns start, or err, as the state every block executed against, and
// counts those reads in starts.
type blockStartArchive struct {
	*stateArchive
	start  *archive.State
	err    error
	starts int
}

func (a *blockStartArchive) BlockStart(context.Context, uint64) (*archive.State, error) {
	a.starts++
	return a.start, a.err
}

// failedReadOf returns the error read panicked with, or nil when it did not panic.
func failedReadOf(read func()) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = p.(error)
		}
	}()
	read()
	return nil
}

func TestArchiveViewServesTheStateThisNodeNoLongerHolds(t *testing.T) {
	codeHash := common.Hash{0xc0}
	history := &stateArchive{
		accounts: map[uint64]gigatypes.Account{1: {Nonce: 7, Balance: common.Hash{31: 9}, CodeHash: codeHash}},
		slots:    map[uint64]common.Hash{1: {0x05}},
		code:     []byte{0x60, 0x00},
		newest:   3,
	}
	view, err := NewStateReader(newHeadOnlyStateDB(t), history).ViewAt(t.Context(), 1)
	require.NoError(t, err)
	defer view.Close()

	require.Equal(t, int64(1), view.GetBlockHeight())
	require.Equal(t, uint64(7), view.GetNonce(common.Address{1}))
	require.Equal(t, common.Hash{31: 9}, view.GetBalance(common.Address{1}))
	require.True(t, view.AccountExists(common.Address{1}))
	require.Equal(t, codeHash, view.GetCodeHash(common.Address{1}))
	require.Equal(t, []byte{0x60, 0x00}, view.GetCode(common.Address{1}))
	require.Equal(t, 2, view.GetCodeSize(common.Address{1}))
	account, ok := view.ReadAccount(common.Address{1})
	require.True(t, ok)
	require.Equal(t, history.accounts[1], account)
	require.Equal(t, 1, history.reads, "an account is read from the archive once")
	require.Equal(t, common.Hash{0x05}, view.GetStorage(common.Address{1}, common.Hash{0x01}))
	require.Equal(t, common.Hash{0x05}, view.GetStorage(common.Address{1}, common.Hash{0x01}))
	require.Equal(t, 2, history.reads, "a slot is read from the archive once")
}

func TestArchiveViewReportsAnAccountTheStateDoesNotHold(t *testing.T) {
	history := &stateArchive{accounts: map[uint64]gigatypes.Account{1: {CodeHash: gigatypes.EmptyCodeHash}}}
	view, err := NewStateReader(newHeadOnlyStateDB(t), history).ViewAt(t.Context(), 1)
	require.NoError(t, err)
	defer view.Close()

	require.False(t, view.AccountExists(common.Address{1}))
	require.Equal(t, common.Hash{}, view.GetCodeHash(common.Address{1}), "the code hash of an account that does not exist")
	require.Nil(t, view.GetCode(common.Address{1}))
	account, ok := view.ReadAccount(common.Address{1})
	require.False(t, ok)
	require.Zero(t, account)
}

func TestArchiveViewReadsWhatNoArchivedBlockChangedFromThisNode(t *testing.T) {
	view, err := NewStateReader(newHeadOnlyStateDB(t), &stateArchive{err: archive.ErrUnchanged, newest: 3}).ViewAt(t.Context(), 1)
	require.NoError(t, err)
	defer view.Close()

	require.Equal(t, uint64(3), view.GetNonce(common.Address{3}), "the nonce after the archive's newest block")
	require.True(t, view.AccountExists(common.Address{3}))
	require.False(t, view.AccountExists(common.Address{9}), "an account the state after the archive's newest block lacks")
}

func TestArchiveViewRejectsLiveStateAheadOfTheArchiveTip(t *testing.T) {
	history := &blockStartArchive{
		stateArchive: &stateArchive{newest: 2, err: archive.ErrUnchanged},
		start:        &archive.State{},
	}
	reader := NewStateReader(newHeadOnlyStateDB(t), history)
	call, err := reader.ViewAt(t.Context(), 1)
	require.NoError(t, err)
	defer call.Close()
	replay, err := reader.BlockStartView(t.Context(), 2)
	require.NoError(t, err)
	defer replay.Close()

	// Block 3 created this account. Its live value cannot answer a read at block 1.
	addr := common.Address{3}
	for _, view := range []gigatypes.EVMStateView{call, replay} {
		require.ErrorIs(t, failedReadOf(func() { view.GetNonce(addr) }), abevm.ErrPruned)
		require.ErrorIs(t, failedReadOf(func() { view.GetStorage(addr, common.Hash{1}) }), abevm.ErrPruned)
	}
}

func TestArchiveViewPanicsWithTheErrorOfAFailedRead(t *testing.T) {
	stateDB := newHeadOnlyStateDB(t)
	view, err := NewStateReader(stateDB, &stateArchive{}).ViewAt(t.Context(), 1)
	require.NoError(t, err)
	defer view.Close()
	err = failedReadOf(func() { view.GetNonce(common.Address{1}) })
	require.ErrorIs(t, err, abevm.ErrPruned)
	require.ErrorContains(t, err, "the EVM state after block 1 is held neither by this node nor by the archive")

	down := errors.New("connection refused")
	view, err = NewStateReader(stateDB, &stateArchive{err: down}).ViewAt(t.Context(), 1)
	require.NoError(t, err)
	defer view.Close()
	err = failedReadOf(func() { view.GetStorage(common.Address{1}, common.Hash{0x01}) })
	require.ErrorIs(t, err, down)
	require.NotErrorIs(t, err, abevm.ErrPruned)
}

func TestBlockStartViewHoldsTheStateTheBlockChangedFromTheOutset(t *testing.T) {
	start := &archive.State{
		Accounts: map[common.Address]gigatypes.Account{{1}: {Nonce: 4, CodeHash: gigatypes.EmptyCodeHash}},
		Slots:    map[archive.Slot]common.Hash{{Address: common.Address{1}, Key: common.Hash{0x01}}: {0x06}},
		Code:     map[common.Hash][]byte{},
	}
	history := &blockStartArchive{
		stateArchive: &stateArchive{accounts: map[uint64]gigatypes.Account{1: {Nonce: 8, CodeHash: gigatypes.EmptyCodeHash}}},
		start:        start,
	}
	view, err := NewStateReader(newHeadOnlyStateDB(t), history).BlockStartView(t.Context(), 2)
	require.NoError(t, err)
	defer view.Close()

	require.Equal(t, int64(1), view.GetBlockHeight(), "the state after the block before")
	require.Equal(t, uint64(4), view.GetNonce(common.Address{1}))
	require.Equal(t, common.Hash{0x06}, view.GetStorage(common.Address{1}, common.Hash{0x01}))
	require.Zero(t, history.reads, "the block's state is not read again")
	require.Equal(t, uint64(8), view.GetNonce(common.Address{2}), "an account the block did not change")
	require.Equal(t, 1, history.reads)
}

func TestBlockStartViewOfABlockTheArchiveHasNotCommitted(t *testing.T) {
	stateDB := newHeadOnlyStateDB(t)
	history := &blockStartArchive{stateArchive: &stateArchive{}, err: archive.ErrNotFound}
	view, err := NewStateReader(stateDB, history).BlockStartView(t.Context(), 4)
	require.NoError(t, err)
	require.Equal(t, uint64(3), view.GetNonce(common.Address{3}), "the state this node holds after block 3")
	view.Close()
	require.Zero(t, history.starts, "a state this node holds is not read from the archive")

	view, err = NewStateReader(stateDB, history).BlockStartView(t.Context(), 2)
	require.NoError(t, err, "the archive may hold the state before a block it has not committed")
	view.Close()

	history.err = errors.New("connection refused")
	_, err = NewStateReader(stateDB, history).BlockStartView(t.Context(), 2)
	require.ErrorIs(t, err, history.err)
	require.ErrorContains(t, err, "read the EVM state archived block 2 executed against")
}

func TestArchiveViewRejectsUnavailableHeightsBeforeReading(t *testing.T) {
	history := &stateArchive{newest: 1}
	reader := NewStateReader(newHeadOnlyStateDB(t), history)
	for _, height := range []int64{0, 2, 4} {
		_, err := reader.ViewAt(t.Context(), height)
		require.ErrorIs(t, err, abevm.ErrPruned)
		_, err = reader.BlockStartView(t.Context(), height+1)
		require.ErrorIs(t, err, abevm.ErrPruned)
	}
	require.Zero(t, history.reads)
}

func TestArchiveViewVerifiesLocalCodeAgainstArchivedHash(t *testing.T) {
	db := newHeadOnlyStateDB(t)
	addr := common.Address{4}
	code := []byte{0x60, 0x01}
	changes := evmBlock(4, 1)
	changes.Accounts[0].Account.Code = code
	require.NoError(t, db.CommitStateChanges(4, changes))
	history := &stateArchive{codeErr: archive.ErrNotFound, accounts: map[uint64]gigatypes.Account{
		1: {Nonce: 1, CodeHash: crypto.Keccak256Hash(code)},
		2: {Nonce: 2, CodeHash: crypto.Keccak256Hash([]byte{0xfe})},
	}}
	reader := NewStateReader(db, history)
	got, err := reader.CodeAt(t.Context(), addr, 1)
	require.NoError(t, err)
	require.Equal(t, code, got)
	nonce, err := reader.NonceAt(t.Context(), addr, 2)
	require.NoError(t, err)
	require.Equal(t, uint64(2), nonce)
	_, err = reader.CodeAt(t.Context(), addr, 2)
	require.ErrorIs(t, err, abevm.ErrPruned)
}

func TestArchiveViewConcurrentReads(t *testing.T) {
	var cache viewCache[int, int]
	var reads atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	var group sync.WaitGroup
	var values [8]int
	for i := range values {
		group.Go(func() {
			values[i] = mustRead(cache.get(1, func() (int, error) {
				if reads.Add(1) == 1 {
					close(started)
				}
				<-release
				return 7, nil
			}))
		})
	}
	<-started
	// A pending read must not hold up reads of unrelated keys.
	other, err := cache.get(2, func() (int, error) { return 9, nil })
	close(release)
	group.Wait()
	require.NoError(t, err)
	require.Equal(t, 9, other)
	require.Equal(t, int32(1), reads.Load())
	for _, value := range values {
		require.Equal(t, 7, value)
	}
}

// laggingArchive has committed block 3 and received blocks 4 and 5.
type laggingArchive struct{ *stateArchive }

func (a *laggingArchive) StorageAt(ctx context.Context, addr common.Address, key common.Hash, after, through uint64) (common.Hash, error) {
	if after == 3 && through == 5 {
		if key == (common.Hash{1}) {
			return common.Hash{}, nil
		}
		return common.Hash{}, archive.ErrUnchanged
	}
	return a.stateArchive.StorageAt(ctx, addr, key, after, through)
}

func TestArchiveViewWhileExporterLags(t *testing.T) {
	db := newHeadOnlyStateDB(t)
	addr := common.Address{2}
	key := common.Hash{1}
	for i := byte(4); i <= 5; i++ {
		changes := evmBlock(2, i)
		changes.Storage = []gigatypes.StorageChange{{Address: addr, Key: key, Value: common.Hash{i}}}
		require.NoError(t, db.CommitStateChanges(int64(i), changes))
	}
	history := &laggingArchive{&stateArchive{newest: 3, err: archive.ErrUnchanged}}
	view, err := NewStateReader(db, history).ViewAt(t.Context(), 2)
	require.NoError(t, err)
	defer view.Close()
	require.Zero(t, view.GetStorage(addr, key), "the first pending change replaced zero")
	require.Zero(t, view.GetStorage(addr, common.Hash{2}), "no change through the live snapshot")
}

// advancingArchive publishes the change in block 4 just after a search through block 3.
type advancingArchive struct {
	*stateArchive
	advance func()
}

func (a *advancingArchive) AccountAt(ctx context.Context, addr common.Address, block, through uint64) (gigatypes.Account, error) {
	account, err := a.stateArchive.AccountAt(ctx, addr, block, through)
	if a.reads == 1 {
		a.advance()
	}
	return account, err
}

func TestArchiveMissRechecksAnAdvancingTip(t *testing.T) {
	db := newHeadOnlyStateDB(t)
	history := &advancingArchive{stateArchive: &stateArchive{newest: 3, err: archive.ErrUnchanged}}
	require.NoError(t, db.CommitStateChanges(4, evmBlock(2, 4)))
	history.advance = func() {
		history.newest = 5
		history.err = nil
		history.accounts = map[uint64]gigatypes.Account{3: {Nonce: 2, CodeHash: gigatypes.EmptyCodeHash}}
		require.NoError(t, db.CommitStateChanges(5, evmBlock(5, 5)))
	}
	nonce, err := NewStateReader(db, history).NonceAt(t.Context(), common.Address{2}, 2)
	require.NoError(t, err)
	require.Equal(t, uint64(2), nonce)
	require.Equal(t, 2, history.reads)
}
