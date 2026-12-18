package core

import (
	"testing"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

type evmStateApp struct{ abapp.Application }

func (a evmStateApp) EvmChainID() uint64 { return 1 }

func (a evmStateApp) LastBlockHeight() int64 { return 17 }
func (a evmStateApp) EvmBlockNumber() utils.AtomicRecv[int64] {
	head := utils.NewAtomicSend[int64](17)
	return head.Subscribe()
}
func (a evmStateApp) EvmNonce(common.Address) uint64               { return 3 }
func (a evmStateApp) EvmCommittedNonce(addr common.Address) uint64 { return a.EvmNonce(addr) }
func (a evmStateApp) EvmBalance(common.Address) uint256.Int        { return *uint256.NewInt(99) }

func TestGigaRPCBackendReadsStateWithoutABCI(t *testing.T) {
	app := abapp.NewProxy(evmStateApp{})
	env := newAutobahnEnvWithApp(t, false, app)
	require.Equal(t, int64(17), env.EvmBlockNumber().Load())
	require.Equal(t, uint64(3), env.EvmTransactionCount(common.Address{1}))
	require.Equal(t, *uint256.NewInt(99), app.EvmBalance(common.Address{1}))
}

func newTestSigner(chainID abevm.ChainID, workers int) *abevm.Signer {
	return abevm.NewSigner(ethtypes.LatestSignerForChainID(chainID.ToBig()), 1024, workers)
}
