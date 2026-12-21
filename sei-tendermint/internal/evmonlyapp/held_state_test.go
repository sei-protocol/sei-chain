package evmonlyapp

import (
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// closeCountingView is a state view at height that counts its closes.
type closeCountingView struct {
	gigatypes.StateView
	height int64
	closes *int
}

func (v *closeCountingView) GetBlockHeight() int64 { return v.height }

func (v *closeCountingView) Close() { *v.closes++ }

// Holds of one height share a single view, which closes once the last hold and the last view opened
// from it end, and each release ends its hold only once.
func TestHeldStatesShareOneViewPerHeight(t *testing.T) {
	var held heldStates
	var firstCloses, secondCloses int

	height, releaseFirst := held.hold(&closeCountingView{height: 4, closes: &firstCloses})
	require.Equal(t, int64(4), height)
	height, releaseSecond := held.hold(&closeCountingView{height: 4, closes: &secondCloses})
	require.Equal(t, int64(4), height)
	require.Equal(t, 1, secondCloses, "a second hold of a held height closes the view it brought")

	view, ok := held.open(4)
	require.True(t, ok)
	require.Equal(t, int64(4), view.GetBlockHeight())
	_, ok = held.open(5)
	require.False(t, ok, "no state at 5 is held")

	releaseFirst()
	releaseFirst()
	releaseSecond()
	require.Zero(t, firstCloses, "an open view still holds the state")
	view.Close()
	view.Close()
	require.Equal(t, 1, firstCloses)
	_, ok = held.open(4)
	require.False(t, ok, "no hold remains")
}

// A state the application holds stays readable at its height after newer blocks commit, on a node
// keeping no history, until its last hold ends.
func TestEVMOnlyApplicationServesAHeldStateAfterNewerBlocks(t *testing.T) {
	app := newInitializedEVMOnlyTestApp(t).(*evmOnlyApplication)
	key := newEVMOnlyTestKey()
	sender := crypto.PubkeyToAddress(key.PublicKey)
	nonceAt := func(height int64) (uint64, error) { return app.EvmNonceAt(sender, height) }

	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 1, signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, 0)))
	require.NoError(t, app.AwaitCommits())
	height, releaseFirst := app.EvmHoldState()
	require.Equal(t, int64(1), height)
	_, releaseSecond := app.EvmHoldState()

	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 2, signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, 1)))
	require.NoError(t, app.AwaitCommits())
	nonce, err := nonceAt(2)
	require.NoError(t, err)
	require.Equal(t, uint64(2), nonce)
	nonce, err = nonceAt(1)
	require.NoError(t, err)
	require.Equal(t, uint64(1), nonce, "the held state after block 1")

	releaseFirst()
	releaseFirst()
	nonce, err = nonceAt(1)
	require.NoError(t, err, "the second hold still holds block 1")
	require.Equal(t, uint64(1), nonce)

	releaseSecond()
	_, err = nonceAt(1)
	require.ErrorIs(t, err, abevm.ErrPruned)
}
