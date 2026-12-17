package evmonly

import (
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// archiveBlock returns the finalized block as the archive stores it.
func archiveBlock(block finalizedBlock, header abevm.EvmBlockHeader) *archive.ExecutedBlock {
	txs := make([]archive.Tx, len(block.txs))
	for i, tx := range block.txs {
		txs[i] = archive.Tx{
			Tx:      tx.Transaction(),
			Sender:  tx.Sender(),
			Receipt: block.receipts[i],
		}
	}
	return &archive.ExecutedBlock{
		Number:     header.Height,
		Hash:       block.context.BlockHash,
		ParentHash: header.ParentHash,
		UnixNano:   header.Timestamp,
		GasLimit:   header.GasLimit,
		GasUsed:    header.GasUsed,
		BaseFee:    header.BaseFee.ToBig(),
		Txs:        txs,
		Changes:    block.changes,
	}
}
