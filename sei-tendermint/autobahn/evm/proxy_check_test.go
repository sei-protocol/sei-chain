package evm

import (
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

type evmCheckApp struct {
	Application
	check func(EvmTx) (CheckTxResp, error)
}

func (a *evmCheckApp) EvmChainID() uint64 { return 1 }

func (a *evmCheckApp) CheckTx(tx EvmTx) (CheckTxResp, error) { return a.check(tx) }

func TestEVMCheckTx(t *testing.T) {
	t.Run("accepted", func(t *testing.T) {
		want := CheckTxResp{GasEstimated: 21_000, CommittedNonce: 3}
		raw := signedProxyTestTx(0)
		app := NewProxy(&evmCheckApp{check: func(tx EvmTx) (CheckTxResp, error) {
			require.Equal(t, raw.Hash(), tx.Hash())
			return want, nil
		}})
		decoded := utils.OrPanic1(newTestSigner(1, 0).ParseTx(utils.OrPanic1(raw.MarshalBinary())))
		got, err := app.CheckTx(decoded.EvmTx())
		require.NoError(t, err)
		require.Equal(t, want, got)
	})
	t.Run("rejected", func(t *testing.T) {
		cause := errors.New("invalid transaction")
		app := NewProxy(&evmCheckApp{check: func(EvmTx) (CheckTxResp, error) { return CheckTxResp{}, cause }})
		_, err := app.CheckTx(utils.OrPanic1(newTestSigner(1, 0).ParseTx(utils.OrPanic1(signedProxyTestTx(0).MarshalBinary()))).EvmTx())
		require.ErrorIs(t, err, ErrTxRejected)
		require.ErrorIs(t, err, cause)
	})
	t.Run("panic propagates", func(t *testing.T) {
		app := NewProxy(&evmCheckApp{check: func(EvmTx) (CheckTxResp, error) { panic("store failure") }})
		require.Panics(t, func() {
			_, _ = app.CheckTx(utils.OrPanic1(newTestSigner(1, 0).ParseTx(utils.OrPanic1(signedProxyTestTx(0).MarshalBinary()))).EvmTx())
		})
	})
}

func TestParseTxRejectsMalformedInput(t *testing.T) {
	_, err := newTestSigner(1, 0).ParseTx([]byte{1})
	require.Error(t, err)
}

func TestParseTxMarksRefusalsRejected(t *testing.T) {
	key := utils.OrPanic1(crypto.GenerateKey())
	unprotected := utils.OrPanic1(ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{}), ethtypes.HomesteadSigner{}, key))
	wrongChain := utils.OrPanic1(ethtypes.SignTx(ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: big.NewInt(2)}), ethtypes.LatestSignerForChainID(big.NewInt(2)), key))
	for name, raw := range map[string]RawTx{
		"malformed":         {1},
		"unprotected":       utils.OrPanic1(unprotected.MarshalBinary()),
		"blob":              utils.OrPanic1(ethtypes.NewTx(&ethtypes.BlobTx{ChainID: uint256.NewInt(1)}).MarshalBinary()),
		"wrong chain":       utils.OrPanic1(wrongChain.MarshalBinary()),
		"invalid signature": utils.OrPanic1(ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: big.NewInt(1)}).MarshalBinary()),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := newTestSigner(1, 0).ParseTx(raw)
			require.ErrorIs(t, err, ErrTxRejected)
		})
	}
}

func signedProxyTestTx(nonce uint64) *ethtypes.Transaction {
	key := utils.OrPanic1(crypto.HexToECDSA("4c0883a69102937d6231471b5dbb6204fe512961708279011d44f4d6b2c7d7f7"))
	tx := utils.OrPanic1(ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{Nonce: nonce}), ethtypes.LatestSignerForChainID(big.NewInt(1)), key))
	return tx
}

func proxyTestSender(tx *ethtypes.Transaction) common.Address {
	return utils.OrPanic1(ethtypes.Sender(ethtypes.LatestSignerForChainID(tx.ChainId()), tx))
}

func TestParseTxRejectsBlobTransactions(t *testing.T) {
	// The unsigned transaction also has an invalid signature, so the error proves
	// rejection happens before sender recovery.
	tx := ethtypes.NewTx(&ethtypes.BlobTx{ChainID: uint256.NewInt(1)})
	raw := utils.OrPanic1(tx.MarshalBinary())
	_, err := newTestSigner(1, 0).ParseTx(raw)
	require.ErrorIs(t, err, ethtypes.ErrTxTypeNotSupported)
	for _, workers := range []int{1, 4} {
		_, err := newTestSigner(1, workers).ParseTxs([]RawTx{raw})
		require.ErrorIs(t, err, ethtypes.ErrTxTypeNotSupported)
	}
}

func TestParseTxRejectsInvalidSignature(t *testing.T) {
	raw := utils.OrPanic1(ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: big.NewInt(1)}).MarshalBinary())
	_, err := newTestSigner(1, 0).ParseTx(raw)
	require.Error(t, err)
	require.ErrorIs(t, err, ethtypes.ErrInvalidSig)
}

func TestParseTxRejectsMismatchedZeroChainID(t *testing.T) {
	raw := utils.OrPanic1(ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: big.NewInt(0)}).MarshalBinary())
	_, err := newTestSigner(1, 0).ParseTx(raw)
	require.Error(t, err)
	require.ErrorIs(t, err, ethtypes.ErrInvalidChainId)
}

func TestParseTxChecksChainBeforeSender(t *testing.T) {
	recoverer := &TestCountingSigner{Signer: ethtypes.LatestSignerForChainID(big.NewInt(1))}
	app := NewSigner(recoverer, 1024, 4)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	tx := signedProxyTestTx(0)
	raw := utils.OrPanic1(tx.MarshalBinary())
	sender := proxyTestSender(tx)
	app.Remember(TestSignedEvmTx(tx))
	oversized := new(big.Int).Lsh(big.NewInt(1), 64)
	oversized.Add(oversized, big.NewInt(1))
	for _, wrongChain := range []*big.Int{big.NewInt(2), oversized} {
		invalid, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: wrongChain}), ethtypes.LatestSignerForChainID(wrongChain), key)
		require.NoError(t, err)
		invalidRaw := utils.OrPanic1(invalid.MarshalBinary())
		app.Remember(TestSignedEvmTx(invalid))
		_, err = app.ParseTx(invalidRaw)
		require.Error(t, err)
		require.ErrorIs(t, err, ethtypes.ErrInvalidChainId)
		for _, workers := range []int{1, 4} {
			batch := newTestSigner(1, workers)
			batch.Remember(TestSignedEvmTx(invalid))
			_, err := batch.ParseTxs([]RawTx{raw, invalidRaw})
			require.Error(t, err)
			require.ErrorIs(t, err, ethtypes.ErrInvalidChainId)
		}
	}
	require.Equal(t, uint64(0), recoverer.Calls.Load())
	accepted, err := app.ParseTx(raw)
	require.NoError(t, err)
	require.Equal(t, sender, accepted.Sender())
}

func TestParseTxRejectsUnprotectedTransaction(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	signed, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{}), ethtypes.HomesteadSigner{}, key)
	require.NoError(t, err)
	app := newTestSigner(1, 0)
	raw := utils.OrPanic1(signed.MarshalBinary())
	_, err = app.ParseTx(raw)
	require.Error(t, err)
	for _, workers := range []int{1, 4} {
		batch := newTestSigner(1, workers)
		_, err = batch.ParseTxs([]RawTx{utils.OrPanic1(signedProxyTestTx(0).MarshalBinary()), raw})
		require.Error(t, err)
	}
}

func TestParseTxsPreservesOrder(t *testing.T) {
	raw := make([]RawTx, 2*minTxsPerHashWorker+1)
	transactions := make([]*ethtypes.Transaction, len(raw))
	sender := proxyTestSender(signedProxyTestTx(0))
	for i := range raw {
		transactions[i] = signedProxyTestTx(uint64(i))
		raw[i] = utils.OrPanic1(transactions[i].MarshalBinary())
	}
	for _, workers := range []int{0, 1, 4} {
		app := newTestSigner(1, workers)
		for i := range raw {
			if i%2 == 0 {
				app.Remember(TestSignedEvmTx(transactions[i]))
			}
		}
		for _, count := range []int{0, 1, minTxsPerHashWorker - 1, minTxsPerHashWorker, minTxsPerHashWorker + 1, len(raw)} {
			txs, err := app.ParseTxs(raw[:count])
			require.NoError(t, err)
			require.Equal(t, count, len(txs))
			for i, tx := range txs {
				require.Equal(t, uint64(i), tx.Nonce())
				require.Equal(t, sender, tx.Sender())
				require.Equal(t, signedProxyTestTx(uint64(i)).Hash(), tx.Hash())
			}
		}
	}
	app := newTestSigner(1, 4)
	valid := raw[minTxsPerHashWorker]
	raw[minTxsPerHashWorker] = []byte{1}
	_, err := app.ParseTxs(raw)
	require.Error(t, err)
	raw[minTxsPerHashWorker] = valid
	raw[minTxsPerHashWorker+1] = utils.OrPanic1(ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: big.NewInt(1)}).MarshalBinary())
	_, err = app.ParseTxs(raw)
	require.Error(t, err)
	require.ErrorIs(t, err, ethtypes.ErrInvalidSig)
}

func TestParseValidTxsDropsRejectedTransactions(t *testing.T) {
	key := utils.OrPanic1(crypto.GenerateKey())
	unprotected := utils.OrPanic1(ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{}), ethtypes.HomesteadSigner{}, key))
	wrongChain := utils.OrPanic1(ethtypes.SignTx(ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: big.NewInt(2)}), ethtypes.LatestSignerForChainID(big.NewInt(2)), key))
	raw := make([]RawTx, 2*minTxsPerHashWorker+1)
	// The rejected transactions sit at both ends and in different claims of the decode workers.
	rejected := map[int]struct {
		raw RawTx
		err utils.Option[error]
	}{
		0:             {raw: RawTx{1}},
		claimSize + 4: {raw: utils.OrPanic1(unprotected.MarshalBinary())},
		2*claimSize + 8: {
			raw: utils.OrPanic1(ethtypes.NewTx(&ethtypes.BlobTx{ChainID: uint256.NewInt(1)}).MarshalBinary()),
			err: utils.Some(ethtypes.ErrTxTypeNotSupported),
		},
		4*claimSize + 6: {raw: utils.OrPanic1(wrongChain.MarshalBinary()), err: utils.Some(ethtypes.ErrInvalidChainId)},
		len(raw) - 1: {
			raw: utils.OrPanic1(ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: big.NewInt(1)}).MarshalBinary()),
			err: utils.Some(ethtypes.ErrInvalidSig),
		},
	}
	var wantHashes []common.Hash
	var wantDropped []int
	for i := range raw {
		if bad, ok := rejected[i]; ok {
			raw[i] = bad.raw
			wantDropped = append(wantDropped, i)
			continue
		}
		tx := signedProxyTestTx(uint64(i))
		raw[i] = utils.OrPanic1(tx.MarshalBinary())
		wantHashes = append(wantHashes, tx.Hash())
	}
	sender := proxyTestSender(signedProxyTestTx(0))
	for _, workers := range []int{1, 4} {
		for _, cached := range []bool{false, true} {
			t.Run(fmt.Sprintf("workers=%d/cached=%t", workers, cached), func(t *testing.T) {
				signer := newTestSigner(1, workers)
				if cached {
					// Admission fills the cache the same way, after a parse of the transaction alone.
					for i := 0; i < len(raw); i += 2 {
						if parsed, err := signer.ParseTx(raw[i]); err == nil {
							signer.Remember(parsed.EvmTx())
						}
					}
				}

				txs, dropped := signer.ParseValidTxs(raw)

				var gotHashes []common.Hash
				for _, tx := range txs {
					gotHashes = append(gotHashes, tx.Hash())
					require.Equal(t, sender, tx.Sender())
				}
				require.Equal(t, wantHashes, gotHashes)
				var gotDropped []int
				for _, d := range dropped {
					gotDropped = append(gotDropped, d.Index)
					require.Error(t, d.Err)
					if err, ok := rejected[d.Index].err.Get(); ok {
						require.ErrorIs(t, d.Err, err)
					}
				}
				require.Equal(t, wantDropped, gotDropped)
			})
		}
	}
}

func TestParseValidTxsDropsEveryTransactionOfAnAllBadInput(t *testing.T) {
	txs, dropped := newTestSigner(1, 4).ParseValidTxs([]RawTx{{1}, {1}})
	require.Empty(t, txs)
	require.Equal(t, 2, len(dropped))
	require.Equal(t, 0, dropped[0].Index)
	require.Equal(t, 1, dropped[1].Index)
}

func TestParseTxsReportsTheLowestRejectedIndex(t *testing.T) {
	key := utils.OrPanic1(crypto.GenerateKey())
	wrongChain := utils.OrPanic1(ethtypes.SignTx(ethtypes.NewTx(&ethtypes.DynamicFeeTx{ChainID: big.NewInt(2)}), ethtypes.LatestSignerForChainID(big.NewInt(2)), key))
	raw := make([]RawTx, 2*minTxsPerHashWorker+1)
	for i := range raw {
		raw[i] = utils.OrPanic1(signedProxyTestTx(uint64(i)).MarshalBinary())
	}
	// The two rejected transactions sit in different claims of the workers.
	raw[claimSize+1] = utils.OrPanic1(ethtypes.NewTx(&ethtypes.BlobTx{ChainID: uint256.NewInt(1)}).MarshalBinary())
	raw[4*claimSize+1] = utils.OrPanic1(wrongChain.MarshalBinary())

	_, err := newTestSigner(1, 4).ParseTxs(raw)

	require.ErrorIs(t, err, ethtypes.ErrTxTypeNotSupported)
}

func TestParseTxsMarksTheErrorAsRejected(t *testing.T) {
	_, err := newTestSigner(1, 1).ParseTxs([]RawTx{{1}})

	require.ErrorIs(t, err, ErrTxRejected)
}

func BenchmarkParseTxs(b *testing.B) {
	for _, count := range []int{64, 1024} {
		for _, cached := range []bool{false, true} {
			b.Run(fmt.Sprintf("txs=%d/cached=%t", count, cached), func(b *testing.B) {
				app := newTestSigner(1, 4)
				raw := make([]RawTx, count)
				for i := range raw {
					tx := signedProxyTestTx(uint64(i))
					raw[i] = utils.OrPanic1(tx.MarshalBinary())
					if cached {
						app.Remember(TestSignedEvmTx(tx))
					}
				}
				b.ReportAllocs()
				for b.Loop() {
					if _, err := app.ParseTxs(raw); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func newTestSigner(chainID uint64, workers int) *Signer {
	return NewChainSigner(chainID, 1024, workers)
}

func TestEpochRegistryRejectsARegistryOfAnotherChain(t *testing.T) {
	rng := utils.TestRng()
	weights := map[types.PublicKey]uint64{types.GenSecretKey(rng).Public(): 1}
	registry := utils.OrPanic1(types.GenesisRegistry(types.TestChainID, weights, 1, types.DefaultEpochParams()))
	app := NewProxy(epochSnapshotApp{snapshot: func() *types.EpochRegistry { return registry }, chainID: types.OtherTestChainID})
	_, err := app.EpochRegistry()
	require.ErrorIs(t, err, types.ErrWrongChainID{Got: types.TestChainID, Want: types.OtherTestChainID})
}
