package evmonly

import (
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
)

// archiveBlock returns the finalized block as the archive stores it.
func archiveBlock(block finalizedBlock, header receiptdb.BlockHeader) *archive.ExecutedBlock {
	txs := make([]archive.Tx, len(block.txs))
	for i, tx := range block.txs {
		txs[i] = archive.Tx{
			Tx:      tx.Transaction(),
			Sender:  tx.Sender(),
			Receipt: block.receipts[i],
		}
	}
	return &archive.ExecutedBlock{
		Number:     block.context.Number,
		Hash:       block.context.BlockHash,
		ParentHash: block.context.ParentHash,
		UnixNano:   block.context.UnixNano,
		GasLimit:   block.context.GasLimit,
		GasUsed:    block.gasUsed,
		BaseFee:    block.context.BaseFee,
		LogsBloom:  header.LogsBloom,
		TxRoot:     header.TxRoot,
		Txs:        txs,
		Changes:    block.changes,
	}
}
