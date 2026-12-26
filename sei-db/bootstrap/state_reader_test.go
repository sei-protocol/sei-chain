package bootstrap

import (
	"context"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// stateArchive is an archive holding the accounts and slots of blocks, keyed by block, and code, whose newest block is
// newest. It fails every account and slot read with err, and every code read with codeErr, when they are set. reads
// counts the account and slot reads it served.
type stateArchive struct {
	archive.ArchivalReader
	accounts map[uint64]gigatypes.Account
	slots    map[uint64]common.Hash
	code     []byte
	newest   uint64
	err      error
	codeErr  error
	reads    int
}

func (a *stateArchive) FirstBlock() uint64 { return 1 }

func (a *stateArchive) LatestBlock() uint64 {
	if a.newest == 0 {
		return 3
	}
	return a.newest
}

func (a *stateArchive) AccountAt(_ context.Context, _ common.Address, block, through uint64) (gigatypes.Account, error) {
	return heldAt(a, a.accounts, block, through)
}

func (a *stateArchive) StorageAt(_ context.Context, _ common.Address, _ common.Hash, block, through uint64) (common.Hash, error) {
	return heldAt(a, a.slots, block, through)
}

func (a *stateArchive) Code(context.Context, common.Hash, uint64) ([]byte, error) {
	return a.code, a.codeErr
}

// heldAt returns the record held for block, counting the read against a.
func heldAt[T any](a *stateArchive, held map[uint64]T, block, through uint64) (T, error) {
	a.reads++
	var zero T
	if through > a.LatestBlock() {
		return zero, archive.ErrNotFound
	}
	if a.err != nil {
		return zero, a.err
	}
	record, ok := held[block]
	if !ok {
		return zero, archive.ErrNotFound
	}
	return record, nil
}

// newHeadOnlyStateDB returns a state DB that has committed blocks 1 through 3 and holds the state after block 3
// alone. Block n sets the nonce of common.Address{n} to n.
func newHeadOnlyStateDB(t *testing.T) *giga.StateDB {
	t.Helper()
	stateDB := openStandaloneStateDB(t, newHome(t, disableSS))
	t.Cleanup(func() { require.NoError(t, stateDB.Close()) })
	commitStateBlocks(t, stateDB, 1, 3)
	return stateDB
}

func TestStateReaderReadsTheStateThisNodeHolds(t *testing.T) {
	history := &stateArchive{}
	reader := NewStateReader(newHeadOnlyStateDB(t), history)

	nonce, err := reader.NonceAt(t.Context(), common.Address{3}, 3)
	require.NoError(t, err)
	require.Equal(t, uint64(3), nonce)
	require.Zero(t, history.reads)
}

func TestStateReaderReadsTheArchiveForTheStateThisNodeNoLongerHolds(t *testing.T) {
	history := &stateArchive{
		accounts: map[uint64]gigatypes.Account{1: {Nonce: 7, Balance: common.Hash{31: 9}}},
		slots:    map[uint64]common.Hash{1: {0x05}},
		newest:   3,
	}
	reader := NewStateReader(newHeadOnlyStateDB(t), history)

	nonce, err := reader.NonceAt(t.Context(), common.Address{1}, 1)
	require.NoError(t, err)
	require.Equal(t, uint64(7), nonce)
	balance, err := reader.BalanceAt(t.Context(), common.Address{1}, 1)
	require.NoError(t, err)
	require.Equal(t, *uint256.NewInt(9), balance)
	value, err := reader.StorageAt(t.Context(), common.Address{1}, common.Hash{0x01}, 1)
	require.NoError(t, err)
	require.Equal(t, common.Hash{0x05}, value)
}

func TestStateReaderReadsWhatNoArchivedBlockChangedFromThisNode(t *testing.T) {
	stateDB := newHeadOnlyStateDB(t)
	history := &stateArchive{err: archive.ErrUnchanged, newest: 3}

	nonce, err := NewStateReader(stateDB, history).NonceAt(t.Context(), common.Address{3}, 1)
	require.NoError(t, err)
	require.Equal(t, uint64(3), nonce, "the nonce after the archive's newest block")

	history.newest = 2
	_, err = NewStateReader(stateDB, history).NonceAt(t.Context(), common.Address{3}, 1)
	require.ErrorIs(t, err, abevm.ErrPruned, "the archive's newest block, which this node no longer holds either")
	require.ErrorContains(t, err, "the EVM state after block 1 is held neither by this node nor by the archive")
}

func TestStateReaderReportsAStateNeitherHolds(t *testing.T) {
	stateDB := newHeadOnlyStateDB(t)

	_, err := NewStateReader(stateDB, &stateArchive{}).NonceAt(t.Context(), common.Address{1}, 1)
	require.ErrorIs(t, err, abevm.ErrPruned)
	require.ErrorContains(t, err, "the EVM state after block 1 is held neither by this node nor by the archive")

	down := errors.New("connection refused")
	_, err = NewStateReader(stateDB, &stateArchive{err: down}).NonceAt(t.Context(), common.Address{1}, 1)
	require.ErrorIs(t, err, down)
	require.NotErrorIs(t, err, abevm.ErrPruned)
	require.ErrorContains(t, err, "read the EVM state after block 1 from the archive")

	_, err = NewStateReader(stateDB, nil).NonceAt(t.Context(), common.Address{1}, 1)
	require.ErrorIs(t, err, abevm.ErrPruned)
	require.ErrorContains(t, err, "the EVM state after block 1 is not held by this node")
}

func TestStateReaderReadsCodeFromTheArchive(t *testing.T) {
	stateDB := newHeadOnlyStateDB(t)
	codeHash := common.Hash{0xc0}
	history := &stateArchive{
		accounts: map[uint64]gigatypes.Account{1: {CodeHash: codeHash}, 2: {CodeHash: gigatypes.EmptyCodeHash}},
		code:     []byte{0x60, 0x00},
	}
	reader := NewStateReader(stateDB, history)

	code, err := reader.CodeAt(t.Context(), common.Address{1}, 1)
	require.NoError(t, err)
	require.Equal(t, []byte{0x60, 0x00}, code)
	code, err = reader.CodeAt(t.Context(), common.Address{1}, 2)
	require.NoError(t, err)
	require.Nil(t, code, "an account without code")

	history.codeErr = errors.New("connection refused")
	_, err = reader.CodeAt(t.Context(), common.Address{1}, 1)
	require.ErrorIs(t, err, history.codeErr)
	require.ErrorContains(t, err, "read the code of "+common.Address{1}.String()+" after block 1 from the archive")
}
