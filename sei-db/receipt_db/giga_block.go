package receiptdb

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/bitutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
)

// ValidateBlockReceipts checks that records describe exactly the block whose metadata is supplied.
func ValidateBlockReceipts(block BlockMetadata, records []receipttypes.ReceiptRecord) error {
	if err := block.Validate(); err != nil {
		return err
	}
	hashes := make(map[common.Hash]struct{}, len(records))
	indexes := make(map[uint32]struct{}, len(records))
	var gas uint64
	var bloom ethtypes.Bloom
	for _, record := range records {
		if record.Receipt == nil {
			return fmt.Errorf("block %d contains a nil receipt", block.Height)
		}
		r := record.Receipt
		if r.BlockNumber != uint64(block.Height) {
			return fmt.Errorf("receipt height %d does not match EVM block %d", r.BlockNumber, block.Height)
		}
		if _, ok := hashes[record.TxHash]; ok {
			return fmt.Errorf("duplicate transaction hash %s in EVM block %d", record.TxHash, block.Height)
		}
		if _, ok := indexes[r.TransactionIndex]; ok {
			return fmt.Errorf("duplicate transaction index %d in EVM block %d", r.TransactionIndex, block.Height)
		}
		hashes[record.TxHash] = struct{}{}
		indexes[r.TransactionIndex] = struct{}{}
		if r.GasUsed > block.GasUsed-gas {
			return fmt.Errorf("receipt gas exceeds EVM block %d gas used", block.Height)
		}
		gas += r.GasUsed
		if len(r.LogsBloom) != 0 && len(r.LogsBloom) != len(bloom) {
			return fmt.Errorf("receipt bloom has %d bytes, want %d", len(r.LogsBloom), len(bloom))
		}
		bitutil.ORBytes(bloom[:], bloom[:], r.LogsBloom)
	}
	if gas != block.GasUsed || bloom != block.LogsBloom {
		return fmt.Errorf("receipts do not match EVM block %d gas used or logs bloom", block.Height)
	}
	return nil
}
