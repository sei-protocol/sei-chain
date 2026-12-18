package evmonly

import (
	"fmt"
	"slices"

	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// finalizedBlock contains the transactions included in an executed EVM block.
type finalizedBlock struct {
	context  BlockContext
	txs      []abevm.EvmTx
	receipts ethtypes.Receipts
	gasUsed  uint64
	changes  StateChangeSet
}

// finalizeBlock excludes rejected attempts and assigns final transaction and log indexes.
func finalizeBlock(block OrderedBlock, result *BlockResult) (finalizedBlock, error) {
	if len(result.Txs) != len(block.Txs) || len(result.Receipts) != len(block.Txs) {
		return finalizedBlock{}, fmt.Errorf("block has %d transactions but %d results and %d receipts",
			len(block.Txs), len(result.Txs), len(result.Receipts))
	}
	finalized := finalizedBlock{
		context:  block.Context,
		txs:      make([]abevm.EvmTx, 0, len(block.Txs)),
		receipts: make(ethtypes.Receipts, 0, len(block.Txs)),
		gasUsed:  result.GasUsed,
		changes:  result.ChangeSet,
	}
	var logIndex uint
	for i, tx := range block.Txs {
		if result.Txs[i].Rejected {
			continue
		}
		if result.Receipts[i] == nil {
			return finalizedBlock{}, fmt.Errorf("receipt %d is nil", i)
		}
		// Execution diagnostics retain their original positions and own receipts and logs.
		receipt := *result.Receipts[i]
		receipt.TransactionIndex = uint(len(finalized.txs)) //nolint:gosec // a slice length is non-negative.
		receipt.Logs = slices.Clone(receipt.Logs)
		for j, original := range result.Receipts[i].Logs {
			log := *original
			log.TxIndex = receipt.TransactionIndex
			log.Index = logIndex
			receipt.Logs[j] = &log
			logIndex++
		}
		finalized.txs = append(finalized.txs, tx)
		finalized.receipts = append(finalized.receipts, &receipt)
	}
	return finalized, nil
}

// receiptHeader returns the metadata for the finalized transaction body.
func (b finalizedBlock) receiptHeader() (receiptdb.BlockHeader, error) {
	header := receiptdb.BlockHeader{
		Number: b.context.Number, Hash: (abevm.EvmBlockHeader{Height: abevm.EvmHeight(b.context.Number)}).Hash(), ParentHash: b.context.ParentHash,
		UnixNano: b.context.UnixNano, GasLimit: b.context.GasLimit, GasUsed: b.gasUsed,
		LogsBloom: ethtypes.MergeBloom(b.receipts), TxCount: uint64(len(b.txs)),
	}
	if b.context.BaseFee != nil {
		fee, overflow := uint256.FromBig(b.context.BaseFee)
		if overflow || b.context.BaseFee.Sign() < 0 {
			return receiptdb.BlockHeader{}, fmt.Errorf("block base fee %s is not a 256-bit unsigned value", b.context.BaseFee)
		}
		header.BaseFee = *fee
	}
	txs := make(ethtypes.Transactions, len(b.txs))
	for i, tx := range b.txs {
		txs[i] = tx.Transaction()
		header.TxBytes += txs[i].Size()
	}
	header.TxRoot = ethtypes.DeriveSha(txs, trie.NewStackTrie(nil))
	return header, nil
}
