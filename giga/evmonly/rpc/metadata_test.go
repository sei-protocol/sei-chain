package rpc

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

func TestExecutionBlockAtUsesStoredHeader(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	metadata := receiptdb.BlockMetadata{
		EvmBlockHeader: abevm.EvmBlockHeader{Height: 7, Timestamp: 1_700_000_000_123_456_789, ParentHash: common.Hash{5}, BaseFee: *uint256.NewInt(17), GasLimit: 700_000},
		RoadHeight:     900,
		Hash:           common.Hash{0xa1},
	}
	require.NoError(t, store.SetBlock(t.Context(), metadata, nil))
	backend := &testBackend{
		blockNumber: func() uint64 { return 7 },
		transactions: func(context.Context, atypes.RoadHeight, []common.Hash) ([]abevm.RawTx, error) {
			t.Fatal("header lookup fetched transaction bytes")
			return nil, nil
		},
		gasLimit: func() uint64 { t.Fatal("header lookup used the current gas limit"); return 0 },
		baseFee:  func() *big.Int { t.Fatal("header lookup used the current base fee"); return nil },
	}
	header, err := (&blockAPI{backend: backend, store: store}).executionBlockAt(t.Context(), 7)
	require.NoError(t, err)
	require.Equal(t, metadata.EvmBlockHeader, header)
}

func TestLoadStoredBlockFetchesTransactionsByRoadHeightAndHash(t *testing.T) {
	tx1, raw1 := testSignedTransaction(t)
	tx2, raw2 := secondSignedTransaction(t)
	store := evmonly.NewMemoryReceiptStore()
	metadata := receiptdb.BlockMetadata{EvmBlockHeader: abevm.EvmBlockHeader{Height: 7, Timestamp: 100, GasLimit: 1_000}, RoadHeight: 900, Hash: common.Hash{0xa2}}
	records := []receipttypes.ReceiptRecord{
		{TxHash: tx2.Hash(), Receipt: &evmtypes.Receipt{BlockNumber: 7, TransactionIndex: 1}},
		{TxHash: tx1.Hash(), Receipt: &evmtypes.Receipt{BlockNumber: 7}},
	}
	require.NoError(t, store.SetBlock(t.Context(), metadata, records))
	calls := 0
	backend := &testBackend{
		blockNumber: func() uint64 { return 7 },
		transactions: func(ctx context.Context, height atypes.RoadHeight, hashes []common.Hash) ([]abevm.RawTx, error) {
			calls++
			require.Equal(t, atypes.RoadHeight(900), height)
			require.Equal(t, []common.Hash{tx1.Hash(), tx2.Hash()}, hashes)
			return []abevm.RawTx{raw1, raw2}, nil
		},
	}
	block, err := loadStoredBlock(t.Context(), backend, store, utils.Some[abevm.EvmHeight](7), true)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Equal(t, metadata.EvmBlockHeader, block.EvmBlockHeader)
	require.Equal(t, metadata.Hash, block.Hash)
	require.NotEqual(t, metadata.EvmBlockHeader.Hash(), block.Hash)
	require.Equal(t, []abevm.RawTx{raw1, raw2}, block.Txs)
}
