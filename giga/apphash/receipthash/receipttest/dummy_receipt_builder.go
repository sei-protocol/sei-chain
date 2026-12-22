// Package receipttest builds transactions and receipts for tests that pass the validation real ones do.
package receipttest

import (
	"crypto/ecdsa"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// DummyChainID is the chain a NewDummyReceiptBuilder() transaction is signed for.
const DummyChainID = 713700

// DummyReceiptBuilder builds a signed transaction and its receipt for a test. Start from NewDummyReceiptBuilder() and
// set the fields the test cares about.
type DummyReceiptBuilder struct {
	// The key that signs the transaction. Its address is the transaction's sender.
	Key *ecdsa.PrivateKey

	// The chain the transaction is signed for.
	ChainID *big.Int

	// The transaction's nonce.
	Nonce uint64

	// The transaction's EIP-2718 type: ethtypes.LegacyTxType or ethtypes.DynamicFeeTxType.
	TxType uint8

	// The transaction's recipient. None for a contract creation.
	To utils.Option[common.Address]

	// The most gas the transaction may use.
	GasLimit uint64

	// The transaction's gas price, or for a dynamic fee transaction both its fee cap and its tip cap, in wei.
	GasPrice *big.Int

	// The transaction's input.
	Input []byte

	// Whether the transaction succeeded.
	Succeeded bool

	// The gas the transaction used.
	GasUsed uint64

	// The price per unit of gas the transaction paid, in wei.
	EffectiveGasPrice *big.Int

	// The address a contract creation deploys to, even one that reverted. None for any other transaction.
	ContractAddress utils.Option[common.Address]

	// The logs the transaction emitted, in emission order.
	Logs []DummyLog
}

// DummyLog describes a log a transaction emitted.
type DummyLog struct {
	// The account that emitted the log.
	Address common.Address

	// The log's topics. At most 4.
	Topics []common.Hash

	// The log's data.
	Data []byte
}

// NewDummyReceiptBuilder returns a builder of a successful legacy transfer with the given nonce, signed with
// DummyReceiptKey() for DummyChainID, that emits no logs. Builders differing only in nonce build transactions with
// distinct hashes.
func NewDummyReceiptBuilder(nonce uint64) DummyReceiptBuilder {
	return DummyReceiptBuilder{
		Key:               DummyReceiptKey(),
		ChainID:           big.NewInt(DummyChainID),
		Nonce:             nonce,
		TxType:            ethtypes.LegacyTxType,
		To:                utils.Some(common.HexToAddress("0x7e57")),
		GasLimit:          21_000,
		GasPrice:          big.NewInt(1_000_000_000),
		Succeeded:         true,
		GasUsed:           21_000,
		EffectiveGasPrice: big.NewInt(1_000_000_000),
		ContractAddress:   utils.None[common.Address](),
	}
}

// DummyReceiptKey returns the key that signs a NewDummyReceiptBuilder() transaction.
func DummyReceiptKey() *ecdsa.PrivateKey {
	key, err := crypto.HexToECDSA("8a3c1f5e2d7b9046a1e3c5f7092b4d6e8a0c2e4f6183a5c7e9b1d3f5a7c9e0b2")
	if err != nil {
		panic(err)
	}
	return key
}

// Build returns the signed transaction and its receipt. It fails the test if the transaction does not sign, or
// NewHashableReceipt() or NewHashableLog() rejects the receipt.
func (b DummyReceiptBuilder) Build(t testing.TB) (*ethtypes.Transaction, receipthash.HashableReceipt) {
	t.Helper()
	tx, err := ethtypes.SignNewTx(b.Key, ethtypes.LatestSignerForChainID(b.ChainID), b.txData(t))
	require.NoError(t, err, "sign the transaction")
	logs := make([]receipthash.HashableLog, len(b.Logs))
	for i, log := range b.Logs {
		logs[i], err = receipthash.NewHashableLog(log.Address, log.Topics, log.Data)
		require.NoError(t, err, "log %d", i)
	}
	receipt, err := receipthash.NewHashableReceipt(
		b.Succeeded,
		tx.Hash(),
		b.GasUsed,
		b.TxType,
		crypto.PubkeyToAddress(b.Key.PublicKey),
		b.To,
		b.ContractAddress,
		b.EffectiveGasPrice,
		logs,
	)
	require.NoError(t, err, "build the receipt")
	return tx, receipt
}

// txData returns the unsigned transaction.
func (b DummyReceiptBuilder) txData(t testing.TB) ethtypes.TxData {
	t.Helper()
	var to *common.Address
	if address, ok := b.To.Get(); ok {
		to = &address
	}
	switch b.TxType {
	case ethtypes.LegacyTxType:
		return &ethtypes.LegacyTx{
			Nonce:    b.Nonce,
			GasPrice: b.GasPrice,
			Gas:      b.GasLimit,
			To:       to,
			Data:     b.Input,
		}
	case ethtypes.DynamicFeeTxType:
		return &ethtypes.DynamicFeeTx{
			ChainID:   b.ChainID,
			Nonce:     b.Nonce,
			GasTipCap: b.GasPrice,
			GasFeeCap: b.GasPrice,
			Gas:       b.GasLimit,
			To:        to,
			Data:      b.Input,
		}
	}
	require.FailNow(t, "unsupported transaction type", "type %d", b.TxType)
	return nil
}
