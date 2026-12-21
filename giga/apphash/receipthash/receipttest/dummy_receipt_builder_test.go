package receipttest

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

func TestBuildSignsATransactionWhoseReceiptMatchesIt(t *testing.T) {
	for _, txType := range []uint8{ethtypes.LegacyTxType, ethtypes.DynamicFeeTxType} {
		builder := NewDummyReceiptBuilder(3)
		builder.TxType = txType
		tx, receipt := builder.Build(t)

		sender, err := ethtypes.Sender(ethtypes.LatestSignerForChainID(big.NewInt(DummyChainID)), tx)
		require.NoError(t, err)
		require.Equal(t, crypto.PubkeyToAddress(DummyReceiptKey().PublicKey), sender)
		require.Equal(t, sender, receipt.From())
		require.Equal(t, tx.Hash(), receipt.TxHash())
		require.Equal(t, txType, tx.Type())
		require.Equal(t, txType, receipt.TxType())
		require.Equal(t, *tx.To(), receipt.To().OrPanic("recipient"))
		require.Equal(t, uint64(3), tx.Nonce())
	}
}

func TestBuildGivesDistinctNoncesDistinctHashes(t *testing.T) {
	first, _ := NewDummyReceiptBuilder(1).Build(t)
	second, _ := NewDummyReceiptBuilder(2).Build(t)
	require.NotEqual(t, first.Hash(), second.Hash())
}

func TestBuildDescribesAContractCreation(t *testing.T) {
	builder := NewDummyReceiptBuilder(0)
	builder.To = utils.None[common.Address]()
	builder.ContractAddress = utils.Some(common.HexToAddress("0xc0"))
	tx, receipt := builder.Build(t)
	require.Nil(t, tx.To())
	require.False(t, receipt.To().IsPresent())
	require.Equal(t, common.HexToAddress("0xc0"), receipt.ContractAddress().OrPanic("created contract"))
}
