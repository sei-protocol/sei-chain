package littidx_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	receiptfixture "github.com/sei-protocol/sei-chain/sei-db/receipt_db/testutil"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/eth/filters"
	storetypes "github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/testutil"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	"github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/littidx"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	autobahn "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/stretchr/testify/require"
)

var (
	startupAddr  = common.HexToAddress("0x5ea7")
	startupTopic = common.HexToHash("0xbeef")
)

// nonceChange is a one-account EVM state change for block, distinct per block.
func nonceChange(block uint64) *gigatypes.StateChangeSet {
	return &gigatypes.StateChangeSet{Accounts: []gigatypes.AccountChange{{
		Address: common.Address{byte(block)},
		Account: gigatypes.AccountState{Nonce: block},
	}}}
}

// writeBlockLedger finalizes SuperBlocks [1, through] in the block store.
func writeBlockLedger(t *testing.T, manager *bootstrap.GigaStorageManager, through uint64) {
	t.Helper()
	rng := tmutils.TestRng()
	for height := autobahn.RoadHeight(1); height <= autobahn.RoadHeight(through); height++ {
		block := autobahn.GenLaneBlock(rng)
		qc := autobahn.GenFullCommitQCAt(rng, height, 1)
		qc = autobahn.NewFullCommitQC(qc.QC(), []*autobahn.LaneBlockHeader{block.Header()})
		require.NoError(t, manager.BlockStore().WriteBlock(t.Context(), autobahn.NewRoadBlock(qc, []*autobahn.LaneBlock{block})))
	}
}

// reportMissingBlockHashes reports a block hash for each committed height above the newest app hash the
// builder has published, then waits until it publishes the state version's app hash. It returns nil when
// the state version is 0.
func reportMissingBlockHashes(manager *bootstrap.GigaStorageManager) error {
	version := manager.StateDB().LiveStateDB().Version()
	if version <= 0 {
		return nil
	}
	//nolint:gosec // state heights are non-negative
	height := abevm.EvmHeight(version)
	_, published, ok, err := manager.AppHashBuilder().Bounds()
	if err != nil {
		return fmt.Errorf("read the published app hash bounds: %w", err)
	}
	if !ok {
		published = 0
	}
	for n := published + 1; n <= height; n++ {
		var blockHash [32]byte
		binary.BigEndian.PutUint64(blockHash[:8], uint64(n))
		if err := manager.AppHashBuilder().ReportBlockHash(context.Background(), n, blockHash); err != nil {
			return fmt.Errorf("report the block hash of block %d: %w", n, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := manager.AppHashBuilder().GetAppHash(ctx, height); err != nil {
		return fmt.Errorf("await the app hash of block %d: %w", height, err)
	}
	return nil
}

// executeBlocks commits state and receipts for blocks [from, through], submits an empty receipt list
// for each, and stores the app hash of every committed height the vault does not yet hold.
func executeBlocks(t *testing.T, manager *bootstrap.GigaStorageManager, ctx sdk.Context, from, through uint64) {
	t.Helper()
	for block := from; block <= through; block++ {
		height := int64(block) //nolint:gosec // small test heights
		require.NoError(t, manager.StateDB().CommitStateChanges(abevm.EvmHeight(height), nonceChange(block)))
		require.NoError(t, manager.ReceiptHasher().Submit(t.Context(), abevm.EvmHeight(block), nil))
		require.NoError(t, receiptfixture.SetReceipts(manager.ReceiptDB(), ctx.WithBlockHeight(height),
			[]receipttypes.ReceiptRecord{litReceipt(block, 0, startupAddr, startupTopic)}))
	}
	require.Eventually(t, func() bool {
		return manager.ReceiptDB().LatestVersion() == abevm.EvmHeight(through) //nolint:gosec // small test heights
	}, 5*time.Second, time.Millisecond)
	require.NoError(t, reportMissingBlockHashes(manager))
}

// requireEveryReceiptOnce checks that every block in [1, through] has block stats and is returned exactly
// once by GetReceipt, FilterLogs and GetBlockReceipts.
func requireEveryReceiptOnce(t *testing.T, store receiptdb.GigaReceiptStore, ctx sdk.Context, through uint64) {
	t.Helper()
	var want []uint64
	for block := uint64(1); block <= through; block++ {
		want = append(want, block)
		got, err := store.GetReceipt(ctx.Context(), litTxHash(block, 0))
		require.NoErrorf(t, err, "block %d", block)
		require.Equal(t, block, got.BlockNumber)
		_, err = store.GetBlockStats(ctx.Context(), abevm.EvmHeight(block))
		require.NoErrorf(t, err, "block %d's stats", block)
	}

	logs, err := store.FilterLogs(ctx.Context(), 1, abevm.EvmHeight(through),
		filters.FilterCriteria{Addresses: []common.Address{startupAddr}}, nil)
	require.NoError(t, err)
	logBlocks := make([]uint64, 0, len(logs))
	for _, lg := range logs {
		logBlocks = append(logBlocks, lg.BlockNumber)
	}
	require.Equal(t, want, logBlocks)

	for block := uint64(1); block <= through; block++ {
		found, err := store.GetBlockReceipts(abevm.EvmHeight(block))
		require.NoErrorf(t, err, "block %d", block)
		records, ok := found.Get()
		require.Truef(t, ok, "block %d must be stored", block)
		require.Lenf(t, records, 1, "block %d must hold its receipt once", block)
		require.Equal(t, litTxHash(block, 0), records[0].TxHash)
	}
}

// After a crash leaves litt and the index at different heads, startup recovery rolls the node's state
// back to the lower head, and replaying the lost blocks stores every receipt exactly once.
func TestStartupRecoveryRollsBackToTheLowerReceiptHead(t *testing.T) {
	for _, tc := range []struct {
		name  string
		crash func(dir string, keep uint64) error
	}{
		{name: "index behind litt", crash: littidx.LoseIndexAbove},
		{name: "litt behind the index", crash: littidx.LoseLittAbove},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.DefaultGigaStorageConfig(t.TempDir())
			require.NoError(t, err)
			cfg.AppHashBuilderConfig.ChainID = 713700
			cfg.SSConfig.Enable = false
			storeKey := storetypes.NewKVStoreKey("evm")
			ctx := testutil.DefaultContext(storeKey, storetypes.NewTransientStoreKey("evm_transient"))

			manager, err := bootstrap.NewGigaStorageManager(t.Context(), cfg)
			require.NoError(t, err)
			writeBlockLedger(t, manager, 6)
			executeBlocks(t, manager, ctx, 1, 6)
			require.NoError(t, manager.Close())

			require.NoError(t, tc.crash(cfg.ReceiptDBConfig.DBDirectory, 4))

			manager, err = bootstrap.NewGigaStorageManager(t.Context(), cfg)
			require.NoError(t, err)
			defer func() { require.NoError(t, manager.Close()) }()

			blockHead, err := manager.BlockStore().GetLatestBlock()
			require.NoError(t, err)
			require.Equal(t, uint64(6), blockHead, "recovery never cuts the block store")
			require.Equal(t, abevm.EvmHeight(4), manager.ReceiptDB().LatestVersion())
			require.Equal(t, int64(4), manager.StateDB().LiveStateDB().Version(),
				"state must follow the receipt store back")

			executeBlocks(t, manager, ctx, 5, 6)
			requireEveryReceiptOnce(t, manager.ReceiptDB(), ctx, 6)
		})
	}
}
