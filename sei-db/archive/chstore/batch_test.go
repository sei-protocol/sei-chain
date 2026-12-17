package chstore

import (
	"math/big"
	"testing"
	"time"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/ClickHouse/ch-go/proto"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
)

// testBlock returns block number with two transactions: a contract creation that emits one log,
// and a reverted transaction.
func testBlock(number abevm.EvmHeight) archive.ExecutedBlock {
	sender := common.BytesToAddress([]byte{0x5e})
	contract := common.BytesToAddress([]byte{0xc0, byte(number)})
	code := []byte{0x60, 0x00, byte(number)}
	creation := ethtypes.NewTx(&ethtypes.DynamicFeeTx{Nonce: uint64(2 * number), Gas: 100_000, GasFeeCap: big.NewInt(10), Data: code})
	reverted := ethtypes.NewTx(&ethtypes.LegacyTx{Nonce: uint64(2*number + 1), Gas: 21_000, GasPrice: big.NewInt(10), To: &sender})
	lg := &ethtypes.Log{Address: contract, Topics: []common.Hash{{0x70}}, Data: []byte{0xd0}, Index: 0}
	return archive.ExecutedBlock{
		Number:     number,
		Hash:       common.BytesToHash([]byte{0xb0, byte(number)}),
		ParentHash: common.BytesToHash([]byte{0xb0, byte(number - 1)}),
		// A sub-second time, so a store that keeps whole seconds fails.
		UnixNano: abevm.EvmTimestamp((1_700_000_000+uint64(number))*uint64(time.Second) + 123_456_789),
		GasLimit: 10_000_000,
		GasUsed:  81_000,
		BaseFee:  big.NewInt(7),
		Txs: []archive.Tx{
			{Tx: creation, Sender: sender, Receipt: &ethtypes.Receipt{
				Type: ethtypes.DynamicFeeTxType, Status: 1, TxHash: creation.Hash(), ContractAddress: contract,
				GasUsed: 60_000, CumulativeGasUsed: 60_000, EffectiveGasPrice: big.NewInt(7), Logs: []*ethtypes.Log{lg}}},
			{Tx: reverted, Sender: sender, Receipt: &ethtypes.Receipt{
				Type: ethtypes.LegacyTxType, TxHash: reverted.Hash(), GasUsed: 21_000, CumulativeGasUsed: 81_000, EffectiveGasPrice: big.NewInt(10)}},
		},
		Changes: gigatypes.StateChangeSet{
			Accounts: []gigatypes.AccountChange{
				{Address: sender, Account: gigatypes.AccountState{Balance: big.NewInt(900), Nonce: uint64(2*number + 2)},
					Prior: gigatypes.AccountState{Balance: big.NewInt(1000), Nonce: uint64(2 * number)}},
				{Address: contract, Account: gigatypes.AccountState{Code: code}},
			},
			Storage: []gigatypes.StorageChange{
				{Address: contract, Key: common.Hash{0x51}, Value: common.Hash{0x7a, byte(number)}},
				{Address: contract, Key: common.Hash{0x52}, Delete: true, Value: common.Hash{0xff}},
			},
		},
	}
}

func TestBatchAdd(t *testing.T) {
	block := testBlock(3)
	b := newBatch()
	require.NoError(t, b.add(&block))
	require.Equal(t, abevm.EvmHeight(3), b.first)
	require.Equal(t, abevm.EvmHeight(3), b.last)
	require.Equal(t, 1, b.blocks)
	require.Equal(t, 2, b.txs)

	blocks := &b.blockRows
	require.Equal(t, proto.ColUInt64{3}, blocks.number)
	require.Equal(t, proto.ColFixedStr32{block.Hash}, blocks.hash)
	require.Equal(t, proto.ColFixedStr32{block.ParentHash}, blocks.parent)
	require.Equal(t, int64(1_700_000_003), blocks.time.Row(0).Unix())
	require.Equal(t, proto.ColUInt32{2}, blocks.txCount)
	require.Equal(t, proto.ColUInt64{81_000}, blocks.gasUsed)
	require.Equal(t, proto.ColUInt256{u256(big.NewInt(7))}, blocks.baseFee)

	txs := &b.txRows
	require.Equal(t, 2, txs.number.Rows())
	for i, tx := range block.Txs {
		want, err := tx.Tx.MarshalBinary()
		require.NoError(t, err)
		require.Equal(t, string(want), txs.payload.Row(i), "transaction %d is stored in its canonical encoding", i)
	}
	require.Equal(t, proto.ColUInt8{ethtypes.DynamicFeeTxType, ethtypes.LegacyTxType}, txs.txType)
	require.Equal(t, proto.ColUInt8{1, 0}, txs.status)
	require.Equal(t, proto.ColUInt8{1, 0}, txs.hasContract)
	require.Equal(t, common.BytesToAddress([]byte{0xc0, 3}).Bytes(), txs.contract.Row(0))
	require.Equal(t, u256(big.NewInt(7)), txs.price[0])

	// The block and every archived transaction are located.
	require.Equal(t, proto.ColUInt64{3}, b.blockLocatorRows.location)
	require.Equal(t, proto.ColUInt64{3 << txIndexBits, 3<<txIndexBits | 1}, b.txLocatorRows.location)

	logs := &b.logRows
	require.Equal(t, 1, logs.number.Rows())
	require.Equal(t, [][32]byte{{0x70}}, logs.topics.Row(0))
	require.Equal(t, "\xd0", logs.data.Row(0))
	require.Equal(t, proto.ColFixedStr32{block.Txs[0].Receipt.TxHash}, logs.txHash)

	code := []byte{0x60, 0x00, 3}
	accounts := &b.accountRows
	require.Equal(t, proto.ColUInt64{8, 0}, accounts.nonce)
	require.Equal(t, proto.ColUInt256{u256(big.NewInt(900)), {}}, accounts.balance)
	require.Equal(t, proto.ColFixedStr32{ethtypes.EmptyCodeHash, crypto.Keccak256Hash(code)}, accounts.codeHash)
	require.Equal(t, proto.ColFixedStr32{crypto.Keccak256Hash(code)}, b.codeRows.hash)
	require.Equal(t, string(code), b.codeRows.code.Row(0))

	// A deleted slot is stored as zero.
	require.Equal(t, proto.ColFixedStr32{{0x51}, {0x52}}, b.storageRows.slot)
	require.Equal(t, proto.ColFixedStr32{{0x7a, 3}, {}}, b.storageRows.value)
}

func TestBatchOwnsItsRows(t *testing.T) {
	block := testBlock(3)
	b := newBatch()
	require.NoError(t, b.add(&block))
	block.Txs[0].Receipt.Logs[0].Data[0] = 0xff
	block.Changes.Accounts[1].Account.Code[0] = 0xff
	block.BaseFee.SetInt64(99)
	require.Equal(t, "\xd0", b.logRows.data.Row(0))
	require.Equal(t, byte(0x60), b.codeRows.code.Row(0)[0])
	require.Equal(t, u256(big.NewInt(7)), b.blockRows.baseFee[0])
}

func TestBatchRejectsATxWithoutReceipt(t *testing.T) {
	block := testBlock(3)
	block.Txs[1].Receipt = nil
	b := newBatch()
	require.Error(t, b.add(&block))
	require.Zero(t, b.blocks)
	require.Zero(t, b.maxRows())
	require.Zero(t, b.blockRows.number.Rows())
}

func TestBatchReset(t *testing.T) {
	b := newBatch()
	for n := abevm.EvmHeight(1); n <= 2; n++ {
		block := testBlock(n)
		require.NoError(t, b.add(&block))
	}
	require.Equal(t, abevm.EvmHeight(1), b.first)
	require.Equal(t, abevm.EvmHeight(2), b.last)
	b.reset()
	require.Zero(t, b.blocks)
	require.Zero(t, b.bytes)
	for _, table := range b.tables() {
		for _, col := range table.input {
			require.Zero(t, col.Data.Rows(), "%s.%s", table.name, col.Name)
		}
	}
}

func TestU256(t *testing.T) {
	require.Equal(t, proto.UInt256{}, u256(nil))
	require.Equal(t, proto.UInt256{}, u256(big.NewInt(-1)))
	require.Equal(t, proto.UInt256{Low: proto.UInt128{Low: 5}}, u256(big.NewInt(5)))
	tooBig := new(big.Int).Lsh(big.NewInt(1), 256)
	allOnes := proto.UInt128{Low: ^uint64(0), High: ^uint64(0)}
	require.Equal(t, proto.UInt256{Low: allOnes, High: allOnes}, u256(tooBig))
}
