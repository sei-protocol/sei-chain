package evmonly_test

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

func metadataFixture(height abevm.EvmHeight) (receiptdb.BlockMetadata, []receipttypes.ReceiptRecord) {
	timestamp := time.Unix(1_700_000_000, 123_456_789).UTC()
	block := receiptdb.BlockMetadata{EvmBlockHeader: abevm.EvmBlockHeader{GasLimit: 100_000, GasUsed: 43_000, Height: height, Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(timestamp)), ParentHash: common.Hash{1}, BaseFee: *uint256.NewInt(7)}, RoadHeight: 3}
	block.LogsBloom[0] = 3
	record := func(index byte, gas uint64) receipttypes.ReceiptRecord {
		hash := common.Hash{index + 10}
		bloom := make([]byte, len(block.LogsBloom))
		bloom[0] = index + 1
		return receipttypes.ReceiptRecord{TxHash: hash, Receipt: &evmtypes.Receipt{
			TxHashHex: hash.Hex(), BlockNumber: uint64(height), TransactionIndex: uint32(index), GasUsed: gas, LogsBloom: bloom,
		}}
	}
	block.Hash = common.Hash{0xf0, byte(height)}
	return block, []receipttypes.ReceiptRecord{record(1, 22_000), record(0, 21_000)}
}

func requireMetadata(t *testing.T, want receiptdb.BlockMetadata, found utils.Option[receiptdb.BlockMetadata]) {
	t.Helper()
	got, ok := found.Get()
	require.True(t, ok)
	require.Equal(t, want.Height, got.Height)
	require.Equal(t, want.RoadHeight, got.RoadHeight)
	require.Equal(t, want.Timestamp, got.Timestamp)
	require.Equal(t, want.EvmBlockHeader, got.EvmBlockHeader)
	require.Equal(t, want.Hash, got.Hash)
}

func TestReceiptBlockMetadata(t *testing.T) {
	for _, backend := range []string{"memory", "littidx"} {
		for _, async := range []int{0, 2} {
			t.Run(fmt.Sprintf("%s/async=%d", backend, async), func(t *testing.T) {
				dir := t.TempDir()
				store := openTestReceiptStore(t, backend, async, dir)
				defer func() { require.NoError(t, store.Close()) }()
				block, records := metadataFixture(10)
				want := block
				require.NoError(t, store.SetBlock(t.Context(), block, records))
				block.BaseFee.SetUint64(999) // The queued metadata owns its base fee.
				empty := want
				empty.Height = 11
				empty.Hash = common.Hash{11}
				empty.ParentHash = want.Hash
				empty.GasUsed = 0
				empty.LogsBloom = [256]byte{}
				empty.BaseFee.Clear()
				require.NoError(t, store.SetBlock(t.Context(), empty, nil))
				nextRoad := empty
				nextRoad.Height = 12
				nextRoad.Hash = common.Hash{12}
				nextRoad.RoadHeight = math.MaxUint64
				nextRoad.Timestamp = math.MaxUint64
				nextRoad.ParentHash = empty.Hash
				nextRoad.BaseFee.SetUint64(8)
				require.NoError(t, store.SetBlock(t.Context(), nextRoad, nil))
				require.NoError(t, store.Flush())
				check := func() {
					t.Helper()
					for _, metadata := range []receiptdb.BlockMetadata{want, empty, nextRoad} {
						found, err := store.GetBlockMetadata(t.Context(), metadata.Height)
						require.NoError(t, err)
						requireMetadata(t, metadata, found)
						got, ok := found.Get()
						require.True(t, ok)
						got.BaseFee.SetUint64(888) // A read must not mutate later reads or the hash index.
						byHash, err := store.GetBlockMetadataByHash(t.Context(), metadata.Hash)
						require.NoError(t, err)
						requireMetadata(t, metadata, byHash)
					}
					native, err := store.GetBlockMetadataByHash(t.Context(), want.EvmBlockHeader.Hash())
					require.NoError(t, err)
					require.False(t, native.IsPresent())
					hashes, err := store.GetBlockTxHashes(want.Height)
					require.NoError(t, err)
					ordered, ok := hashes.Get()
					require.True(t, ok)
					require.Equal(t, []common.Hash{records[1].TxHash, records[0].TxHash}, ordered)
					hashes, err = store.GetBlockTxHashes(empty.Height)
					require.NoError(t, err)
					ordered, ok = hashes.Get()
					require.True(t, ok)
					require.Empty(t, ordered)
				}
				check()
				if backend == "littidx" {
					require.NoError(t, store.Close())
					store = openTestReceiptStore(t, backend, async, dir)
					check()
				}
				require.NoError(t, store.PruneHistory(11))
				pruned, err := store.GetBlockMetadata(t.Context(), 10)
				require.NoError(t, err)
				require.False(t, pruned.IsPresent())
				pruned, err = store.GetBlockMetadataByHash(t.Context(), want.Hash)
				require.NoError(t, err)
				require.False(t, pruned.IsPresent())
				retained, err := store.GetBlockMetadataByHash(t.Context(), empty.Hash)
				require.NoError(t, err)
				requireMetadata(t, empty, retained)
			})
		}
	}
}

func TestReceiptBlockMetadataRejectsInvalidWrites(t *testing.T) {
	for _, backend := range []string{"memory", "littidx"} {
		for _, async := range []int{0, 2} {
			t.Run(fmt.Sprintf("%s/async=%d", backend, async), func(t *testing.T) {
				store := openTestReceiptStore(t, backend, async, t.TempDir())
				defer func() { require.NoError(t, store.Close()) }()
				for _, tc := range []struct {
					name   string
					change func(*receiptdb.BlockMetadata, *[]receipttypes.ReceiptRecord)
				}{
					{"wrong height", func(_ *receiptdb.BlockMetadata, r *[]receipttypes.ReceiptRecord) { (*r)[0].Receipt.BlockNumber++ }},
					{"duplicate hash", func(_ *receiptdb.BlockMetadata, r *[]receipttypes.ReceiptRecord) { (*r)[0].TxHash = (*r)[1].TxHash }},
					{"duplicate index", func(_ *receiptdb.BlockMetadata, r *[]receipttypes.ReceiptRecord) {
						(*r)[0].Receipt.TransactionIndex = (*r)[1].Receipt.TransactionIndex
					}},
					{"nil receipt", func(_ *receiptdb.BlockMetadata, r *[]receipttypes.ReceiptRecord) { (*r)[0].Receipt = nil }},
					{"gas total", func(b *receiptdb.BlockMetadata, _ *[]receipttypes.ReceiptRecord) { b.GasUsed++ }},
					{"gas limit", func(b *receiptdb.BlockMetadata, _ *[]receipttypes.ReceiptRecord) { b.GasLimit = 1 }},
					{"bloom", func(b *receiptdb.BlockMetadata, _ *[]receipttypes.ReceiptRecord) { b.LogsBloom[0]++ }},
					{"bloom length", func(_ *receiptdb.BlockMetadata, r *[]receipttypes.ReceiptRecord) {
						(*r)[0].Receipt.LogsBloom = []byte{1}
					}},
					{"zero height", func(b *receiptdb.BlockMetadata, _ *[]receipttypes.ReceiptRecord) { b.Height = 0 }},
					{"signed height overflow", func(b *receiptdb.BlockMetadata, _ *[]receipttypes.ReceiptRecord) { b.Height = math.MaxInt64 + 1 }},
				} {
					t.Run(tc.name, func(t *testing.T) {
						block, records := metadataFixture(1)
						tc.change(&block, &records)
						require.Error(t, store.SetBlock(t.Context(), block, records))
						require.NoError(t, store.Flush())
						require.Zero(t, store.LatestVersion())
					})
				}
				block, records := metadataFixture(1)
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				require.ErrorIs(t, store.SetBlock(ctx, block, records), context.Canceled)
				_, err := store.GetBlockMetadata(ctx, 1)
				require.ErrorIs(t, err, context.Canceled)
				_, err = store.GetBlockMetadataByHash(ctx, block.Hash)
				require.ErrorIs(t, err, context.Canceled)
				require.NoError(t, store.SetBlock(t.Context(), block, records))
				require.NoError(t, store.Flush())
				found, err := store.GetBlockMetadata(t.Context(), 1)
				require.NoError(t, err)
				requireMetadata(t, block, found)
			})
		}
	}
}
