package littidx

import (
	"testing"
	"time"

	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	storetypes "github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/testutil"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/utils"
	"github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

// requireReceiptVersion waits for the store to publish height. A write may be applied after
// SetReceipts returns, and LatestVersion is how a reader learns that it landed.
func requireReceiptVersion(t *testing.T, store receiptdb.GigaReceiptStore, height int64) {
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

func makeTestReceipt(
	txHash common.Hash,
	blockNumber uint64,
	txIndex uint32,
	addr common.Address,
	topics []common.Hash,
) *types.Receipt {
	topicHex := make([]string, 0, len(topics))
	for _, topic := range topics {
		topicHex = append(topicHex, topic.Hex())
	}

	logs := []*types.Log{
		{
			Address: addr.Hex(),
			Topics:  topicHex,
			Data:    []byte{0x1},
			Index:   0,
		},
	}
	return &types.Receipt{
		TxHashHex:        txHash.Hex(),
		BlockNumber:      blockNumber,
		TransactionIndex: txIndex,
		From:             testSender.Hex(),
		LogsBloom:        testReceiptBloom(logs),
		Logs:             logs,
	}
}

// testReceiptBloom returns the bloom of logs, as the executor stores it on a receipt.
func testReceiptBloom(logs []*types.Log) []byte {
	ethLogs := make([]*ethtypes.Log, len(logs))
	for i, lg := range logs {
		ethLogs[i] = &ethtypes.Log{
			Address: common.HexToAddress(lg.Address),
			Topics:  utils.Map(lg.Topics, common.HexToHash),
		}
	}
	bloom := ethtypes.CreateBloom(&ethtypes.Receipt{Logs: ethLogs})
	return bloom[:]
}
