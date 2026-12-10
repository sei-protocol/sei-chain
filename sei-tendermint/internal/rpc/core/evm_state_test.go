package core

import (
	"testing"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

type evmStateApp struct{ abapp.Application }

func (a evmStateApp) EvmChainID() abevm.ChainID { return 1 }

func (a evmStateApp) LastBlockHeight() atypes.RoadHeight { return 17 }
func (a evmStateApp) EvmBlockNumber() utils.AtomicRecv[abevm.EvmHeight] {
	head := utils.NewAtomicSend[abevm.EvmHeight](17)
	return head.Subscribe()
}
func (a evmStateApp) EvmNonce(common.Address) uint64               { return 3 }
func (a evmStateApp) EvmCommittedNonce(addr common.Address) uint64 { return a.EvmNonce(addr) }
func (a evmStateApp) EvmBalance(common.Address) uint256.Int        { return *uint256.NewInt(99) }

func TestGigaEnvironmentReadsStateWithoutABCI(t *testing.T) {
	app := abapp.NewProxy(evmStateApp{})
	env := newAutobahnEnvWithApp(t, false, app)
	require.Equal(t, abevm.EvmHeight(17), env.EvmBlockNumber().Load())
	require.Equal(t, uint64(3), env.EvmTransactionCount(common.Address{1}))
	require.Equal(t, *uint256.NewInt(99), app.EvmBalance(common.Address{1}))
}

func newTestSigner(chainID abevm.ChainID, workers int) *abevm.Signer {
	return abevm.NewSigner(ethtypes.LatestSignerForChainID(chainID.ToBig()), 1024, workers)
}
