package app

import (
	"errors"
	"math/big"
	"testing"

	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

type evmCheckApp struct {
	Application
	check func(abevm.EvmTx) (CheckTxResp, error)
}

func (a *evmCheckApp) EvmChainID() abevm.ChainID { return 1 }

func (a *evmCheckApp) CheckTx(tx abevm.EvmTx) (CheckTxResp, error) { return a.check(tx) }

func TestEVMCheckTx(t *testing.T) {
	t.Run("accepted", func(t *testing.T) {
		want := CheckTxResp{GasEstimated: 21_000, CommittedNonce: 3}
		raw := signedProxyTestTx(0)
		app := NewProxy(&evmCheckApp{check: func(tx abevm.EvmTx) (CheckTxResp, error) {
			require.Equal(t, raw.Hash(), tx.Hash())
			return want, nil
		}})
		decoded := abevm.TestSignedEvmTx(raw)
		got, err := app.CheckTx(decoded)
		require.NoError(t, err)
		require.Equal(t, want, got)
	})
	t.Run("rejected", func(t *testing.T) {
		cause := errors.New("invalid transaction")
		app := NewProxy(&evmCheckApp{check: func(abevm.EvmTx) (CheckTxResp, error) { return CheckTxResp{}, cause }})
		_, err := app.CheckTx(abevm.TestSignedEvmTx(signedProxyTestTx(0)))
		require.ErrorIs(t, err, ErrTxRejected)
		require.ErrorIs(t, err, cause)
	})
	t.Run("panic propagates", func(t *testing.T) {
		app := NewProxy(&evmCheckApp{check: func(abevm.EvmTx) (CheckTxResp, error) { panic("store failure") }})
		require.Panics(t, func() {
			_, _ = app.CheckTx(abevm.TestSignedEvmTx(signedProxyTestTx(0)))
		})
	})
}

func signedProxyTestTx(nonce uint64) *ethtypes.Transaction {
	key := utils.OrPanic1(crypto.HexToECDSA("4c0883a69102937d6231471b5dbb6204fe512961708279011d44f4d6b2c7d7f7"))
	tx := utils.OrPanic1(ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{Nonce: nonce}), ethtypes.LatestSignerForChainID(big.NewInt(1)), key))
	return tx
}
