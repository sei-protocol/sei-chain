package bootstrap

import (
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// noReceipts is the read side of a receipt store that holds no blocks. Calling any other method panics.
type noReceipts struct {
	receiptdb.GigaReceiptStore
	head tmutils.AtomicSend[uint64]
}

func (n *noReceipts) LatestVersion() uint64            { return 0 }
func (n *noReceipts) Head() tmutils.AtomicRecv[uint64] { return n.head.Subscribe() }
func (n *noReceipts) EarliestVersion() uint64          { return 0 }

func (n *noReceipts) GetBlockTxHashes(uint64) (tmutils.Option[[]common.Hash], error) {
	return tmutils.None[[]common.Hash](), nil
}

func (n *noReceipts) GetReceipt(sdk.Context, common.Hash) (tmutils.Option[receipthash.IndexedReceipt], error) {
	return tmutils.None[receipthash.IndexedReceipt](), nil
}

func (n *noReceipts) GetBlockStats(sdk.Context, uint64) (receipttypes.BlockStats, error) {
	return receipttypes.BlockStats{}, receiptdb.ErrNotFound
}

func (n *noReceipts) GetBlockReceipts(uint64) (tmutils.Option[[]receipthash.IndexedReceipt], error) {
	return tmutils.None[[]receipthash.IndexedReceipt](), nil
}

func (n *noReceipts) FilterLogs(sdk.Context, uint64, uint64, filters.FilterCriteria, *logfilter.LogBudget) ([]*ethtypes.Log, error) {
	return nil, receiptdb.ErrLogRangeNotIndexed
}

// SubmitOnlyChainReader returns a ChainReader for a node without a receipt store. It reports head block 0 and no
// blocks, transactions, receipts or logs, so an EVM RPC over it serves transaction submission and state reads.
func (m *GigaStorageManager) SubmitOnlyChainReader() *ChainReader {
	return NewChainReader(m.blockStore, &noReceipts{head: tmutils.NewAtomicSend[uint64](0)}, nil)
}
