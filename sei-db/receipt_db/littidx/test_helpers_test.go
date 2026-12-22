package littidx

import (
	"math/big"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

	"github.com/ethereum/go-ethereum/common"
	storetypes "github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/testutil"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/stretchr/testify/require"
)

// requireReceiptVersion waits for the store to publish height. A write may be applied after
// SetReceipts returns, and LatestVersion is how a reader learns that it landed.
func requireReceiptVersion(t *testing.T, store receiptdb.GigaReceiptStore, height uint64) {
	t.Helper()
	require.Eventually(t, func() bool { return store.LatestVersion() >= height },
		5*time.Second, time.Millisecond)
}

// testSender is the account that sends every transaction of a test receipt.
var testSender = common.HexToAddress("0x5e5de4")

func newTestContext() (sdk.Context, storetypes.StoreKey) {
	storeKey := storetypes.NewKVStoreKey("evm")
	tkey := storetypes.NewTransientStoreKey("evm_transient")
	ctx := testutil.DefaultContext(storeKey, tkey).WithBlockHeight(1)
	return ctx, storeKey
}

// newTestReceipt returns the receipt of a successful call by testSender with hash txHash, using gasUsed gas at
// effectiveGasPrice wei a unit, that emitted logs.
func newTestReceipt(
	t testing.TB,
	txHash common.Hash,
	gasUsed uint64,
	effectiveGasPrice int64,
	logs ...receipthash.HashableLog,
) receipthash.HashableReceipt {
	t.Helper()
	receipt, err := receipthash.NewHashableReceipt(true, txHash, gasUsed, 0, testSender,
		tmutils.Some(common.HexToAddress("0xc0")), tmutils.None[common.Address](),
		big.NewInt(effectiveGasPrice), logs)
	require.NoError(t, err)
	return receipt
}

// newTestLog returns a log emitted by addr with the given topics and one byte of data.
func newTestLog(t testing.TB, addr common.Address, topics ...common.Hash) receipthash.HashableLog {
	t.Helper()
	log, err := receipthash.NewHashableLog(addr, topics, []byte{0x1})
	require.NoError(t, err)
	return log
}

// indexTestBlock returns receipts as the store reads them back once written as block.
func indexTestBlock(t testing.TB, block uint64, receipts ...receipthash.HashableReceipt) []receipthash.IndexedReceipt {
	t.Helper()
	indexed, err := receipthash.NewIndexedReceipts(block, receipts)
	require.NoError(t, err)
	return indexed
}
