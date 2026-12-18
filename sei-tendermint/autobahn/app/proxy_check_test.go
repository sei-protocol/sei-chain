package app

import (
	"errors"
	"math/big"
	"testing"

	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

type evmCheckApp struct {
	Application
	check func(abevm.EvmTx) (CheckTxResp, error)
}

func (a *evmCheckApp) EvmChainID() uint64 { return 1 }

func (a *evmCheckApp) CheckTx(tx abevm.EvmTx) (CheckTxResp, error) { return a.check(tx) }

func TestEVMCheckTx(t *testing.T) {
	key := utils.OrPanic1(crypto.GenerateKey())
	signer := ethtypes.LatestSignerForChainID(big.NewInt(1))
	signed := utils.OrPanic1(ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{}), signer, key))
	parser := abevm.NewSigner(signer, 0, 1)
	decoded := utils.OrPanic1(parser.ParseTx(utils.OrPanic1(signed.MarshalBinary()))).EvmTx()

	t.Run("accepted", func(t *testing.T) {
		want := CheckTxResp{GasEstimated: 21_000, CommittedNonce: 3}
		app := NewProxy(&evmCheckApp{check: func(tx abevm.EvmTx) (CheckTxResp, error) {
			require.Equal(t, signed.Hash(), tx.Hash())
			return want, nil
		}})
		got, err := app.CheckTx(decoded)
		require.NoError(t, err)
		require.Equal(t, want, got)
	})
	t.Run("rejected", func(t *testing.T) {
		cause := errors.New("invalid transaction")
		app := NewProxy(&evmCheckApp{check: func(abevm.EvmTx) (CheckTxResp, error) { return CheckTxResp{}, cause }})
		_, err := app.CheckTx(decoded)
		require.ErrorIs(t, err, abevm.ErrTxRejected)
		require.ErrorIs(t, err, cause)
	})
	t.Run("panic propagates", func(t *testing.T) {
		app := NewProxy(&evmCheckApp{check: func(abevm.EvmTx) (CheckTxResp, error) { panic("store failure") }})
		require.Panics(t, func() {
			_, _ = app.CheckTx(decoded)
		})
	})
}

func TestEpochRegistryRejectsARegistryOfAnotherChain(t *testing.T) {
	rng := utils.TestRng()
	weights := map[types.PublicKey]uint64{types.GenSecretKey(rng).Public(): 1}
	registry := utils.OrPanic1(types.GenesisRegistry(types.TestChainID, weights, 1, types.DefaultEpochParams()))
	app := NewProxy(epochSnapshotApp{snapshot: func() *types.EpochRegistry { return registry }, chainID: types.OtherTestChainID})
	_, err := app.EpochRegistry()
	require.ErrorIs(t, err, types.ErrWrongChainID{Got: types.TestChainID, Want: types.OtherTestChainID})
}
