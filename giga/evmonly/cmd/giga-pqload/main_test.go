package main

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
)

// The addresses are sei-load's for this seed and shard, so it can send from the accounts setup creates.
func TestSendersMatchSeiLoad(t *testing.T) {
	*seed, *shard = "giga-pq", 3
	for scheme, want := range map[string][]string{
		"ML-DSA-44": {"0xDceB94e053C1Fe75094Da784C97700565621aB01", "0xaBf0bF8a9eb513719d119cEEbf4aD65A93fA9B4d"},
		"ML-DSA-65": {"0xc710259c3B0E3b3446b30C06CA58537fFd0E5f33", "0xD26BfAee3722581A7C64c3d90A9197Bd05C09a60"},
	} {
		*schemeName = scheme
		require.Equal(t, want, []string{deriveSender(0).address.Hex(), deriveSender(1).address.Hex()})
	}
}

// A signer refuses a transaction whose gas limit is below what its signature costs.
func TestSignedTransactionsPayForTheirSignature(t *testing.T) {
	for _, scheme := range pqsig.Schemes {
		*schemeName = scheme.Name()
		a := deriveSender(0)
		signer := abevm.NewSigner(ethtypes.LatestSignerForChainID(big.NewInt(*chainID)), 0, 1)
		raw, _, _ := a.sign([]*abevm.PQTx{a.tx(0, common.Address{1}, big.NewInt(1), nil, 21_000)})
		txs, dropped := signer.ParseValidTxs([]abevm.RawTx{abevm.RawTx(raw)})
		require.Empty(t, dropped, scheme.Name())
		require.GreaterOrEqual(t, txs[0].Gas(), 21_000+txs[0].PQSurcharge(), scheme.Name())
	}
}

func TestGenesisContract(t *testing.T) {
	// The constructor stores 7 in slot 1 and clears slot 2, and the contract returns nothing.
	code := common.FromHex("0x6007600155" + "6000600255" + "6001600c60003960016000f3")
	code = append(code, 0x00)
	code[bytes.IndexByte(code, 0x0c)] = byte(len(code) - 1)
	first, entry, err := genesisContract(code, 0)
	require.NoError(t, err)
	require.Equal(t, hexutil.Bytes{0x00}, entry.Code)
	require.Equal(t, map[common.Hash]common.Hash{{31: 1}: {31: 7}}, entry.Storage)

	second, _, err := genesisContract(code, 1)
	require.NoError(t, err)
	require.NotEqual(t, first, second)
}
