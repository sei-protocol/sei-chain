package evmonlyapp

import (
	"context"
	"testing"
	"time"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	rpccore "github.com/sei-protocol/sei-chain/sei-tendermint/internal/rpc/core"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// laggingBaseFees serves the base fees of its application's blocks only up to the head historicalHead publishes, as
// a historical state DB trailing the receipt store does.
type laggingBaseFees struct {
	*evmOnlyApplication
	// historicalHead is the newest block whose base fee is served.
	historicalHead *utils.AtomicSend[uint64]
}

// EvmBaseFeeAt reports a block above the head historicalHead publishes as above the head, and otherwise looks its
// base fee up in the application.
func (a laggingBaseFees) EvmBaseFeeAt(ctx context.Context, height uint64) (abevm.BaseFee, error) {
	if height > a.historicalHead.Load() {
		return abevm.BaseFee{Status: abevm.BlockAboveHead}, nil
	}
	return a.evmOnlyApplication.EvmBaseFeeAt(ctx, height)
}

// waitedBlock is what EvmWaitForBlock() returns.
type waitedBlock struct {
	block *abevm.EvmBlock
	err   error
}

// A block whose base fee lies above the head of the store holding it is not yet served, and a wait for it returns
// once that head reaches it.
func TestGigaEnvironmentServesABlockOnceItsBaseFeeIsHeld(t *testing.T) {
	committee, keys := atypes.GenCommittee(utils.TestRng(), 1)
	validators := abevm.CommitteeWeights{keys[0].Public(): committee.Weight(keys[0].Public())}
	app := newEVMOnlyTestApp(t, validators).(*evmOnlyApplication)
	require.NoError(t, app.InitChain(evmOnlyTestInitChain()))
	finalizeRoadBlock(t, app, keys, nil)
	require.NoError(t, app.AwaitCommits())
	require.NoError(t, app.storage.ReceiptDB().Flush())
	want, err := app.EvmBaseFeeAt(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, abevm.BlockFound, want.Status)

	historicalHead := utils.NewAtomicSend[uint64](0)
	lagging := laggingBaseFees{evmOnlyApplication: app, historicalHead: &historicalHead}
	env := &rpccore.GigaEnvironment{
		Proxy:          abevm.NewProxy(lagging),
		ChainReader:    app.storage.ChainReader(),
		HistoricalHead: utils.Some(historicalHead.Subscribe()),
		GenDoc:         &types.GenesisDoc{ChainID: "giga-env-base-fee-test", InitialHeight: 1},
	}
	found, err := env.BlockByNumber(t.Context(), utils.Some[int64](1))
	require.NoError(t, err)
	require.False(t, found.IsPresent(), "block 1 is not served before its base fee is")
	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = env.EvmWaitForBlock(short, 1)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	waited := make(chan waitedBlock, 1)
	go func() {
		block, err := env.EvmWaitForBlock(t.Context(), 1)
		waited <- waitedBlock{block: block, err: err}
	}()
	historicalHead.Store(1)
	result := <-waited
	require.NoError(t, result.err)
	require.Equal(t, want.Fee, result.block.BaseFee)
	found, err = env.BlockByNumber(t.Context(), utils.Some[int64](1))
	require.NoError(t, err)
	require.Equal(t, want.Fee, found.OrPanic("block 1 is served").BaseFee)
}
