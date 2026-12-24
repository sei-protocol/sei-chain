package evmonlyapp

import (
	"math/big"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

func TestPQTransferEndToEnd(t *testing.T) {
	for _, workers := range []int{1, 4} {
		execution := gigaconfig.DefaultConfig.Execution
		execution.OCCWorkers = workers
		app := newEVMOnlyTestAppWithExecution(t, nil, execution).(*evmOnlyApplication)
		require.NoError(t, app.InitChain(evmOnlyTestInitChain()))
		chainID := new(big.Int).SetUint64(evmOnlyTestChainID)
		ethSigner := ethtypes.LatestSignerForChainID(chainID)
		signer := abevm.NewSigner(ethSigner, 0, 4)
		signer.SetPQState(app.OpenPQState)
		fee := big.NewInt(evmOnlyMinGasPrice)

		key := newEVMOnlyTestKey()
		sender := crypto.PubkeyToAddress(key.PublicKey)
		classical := func(nonce, gas uint64, to *common.Address, data []byte) abevm.RawTx {
			tx, err := ethtypes.SignNewTx(key, ethSigner, &ethtypes.DynamicFeeTx{ChainID: chainID, Nonce: nonce,
				GasTipCap: fee, GasFeeCap: fee, Gas: gas, To: to, Data: data})
			require.NoError(t, err)
			raw, err := tx.MarshalBinary()
			require.NoError(t, err)
			return raw
		}
		block := func(height int64, raw ...abevm.RawTx) uint64 {
			txs, dropped := signer.ParseValidTxs(raw)
			require.Empty(t, dropped)
			req := evmOnlyTestBlock(app, height)
			req.Txs = txs
			resp, err := app.FinalizeBlock(t.Context(), req)
			require.NoError(t, err)
			require.NoError(t, app.AwaitCommits())
			return resp.GasUsed
		}

		code := abevm.PQRegistryCode()
		init := append([]byte{0x61, byte(len(code) >> 8), byte(len(code)), 0x80, 0x60, 0x0a, 0x5f, 0x39, 0x5f, 0xf3}, code...)
		block(1, classical(0, 5_000_000, nil, init))
		abevm.PQRegistry = crypto.CreateAddress(sender, 0)

		pk, sk := mldsa44.NewKeyFromSeed(&[32]byte{7})
		pub, err := pk.MarshalBinary()
		require.NoError(t, err)
		registerGas := block(2, classical(1, 3_600_000, &abevm.PQRegistry, pub))
		require.Greater(t, registerGas, uint64(900_000))
		t.Log("registration gas", registerGas)

		to := common.Address{0xaa}
		pq := func(nonce uint64, sk *mldsa44.PrivateKey) abevm.RawTx {
			raw, err := abevm.SignPQTx(&abevm.PQAuthTx{ChainID: chainID, Nonce: nonce, GasTipCap: fee, GasFeeCap: fee,
				Gas: 102_236, To: &to, Value: big.NewInt(5), Sender: sender}, sk)
			require.NoError(t, err)
			return raw
		}
		good := pq(2, sk)
		parsed, err := signer.ParseTx(good)
		require.NoError(t, err)
		require.Equal(t, sender, parsed.Sender())
		_, err = app.CheckTx(parsed.EvmTx())
		require.NoError(t, err)

		_, forger := mldsa44.NewKeyFromSeed(&[32]byte{8})
		_, err = signer.ParseTx(pq(2, forger))
		require.ErrorIs(t, err, abevm.ErrTxRejected)

		before, err := app.EvmBalanceAt(sender, 2)
		require.NoError(t, err)
		require.Equal(t, uint64(102_236), block(3, good))
		after, err := app.EvmBalanceAt(sender, 3)
		require.NoError(t, err)
		spent := new(big.Int).Sub(before.ToBig(), after.ToBig())
		require.Equal(t, new(big.Int).Add(new(big.Int).Mul(fee, big.NewInt(102_236)), big.NewInt(5)), spent)
		got, err := app.EvmBalanceAt(to, 3)
		require.NoError(t, err)
		require.Equal(t, uint64(5), got.Uint64())
		t.Log("PQ tx bytes", len(good))

		// Three transactions, room for two: the third is rejected, and the block still commits.
		benchGasSteps = []benchGasStep{{from: 4, limit: 250_000}, {from: 5, limit: 100_000_000}}
		defer func() { benchGasSteps = nil }()
		require.Equal(t, uint64(2*102_236), block(4, pq(3, sk), pq(4, sk), pq(5, sk)))
		require.Equal(t, uint64(102_236), block(5, pq(5, sk)))
	}
}
