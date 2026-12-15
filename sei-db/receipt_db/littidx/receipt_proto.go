package littidx

import (
	"fmt"

	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// convertToHashableReceipts returns the receipts of records, in the same order. It returns an error if a receipt does
// not convert (see receipthash.ConvertToHashableReceipt()).
func convertToHashableReceipts(records []receipttypes.ReceiptRecord) ([]receipthash.HashableReceipt, error) {
	receipts := make([]receipthash.HashableReceipt, len(records))
	for i := range records {
		var err error
		if receipts[i], err = receipthash.ConvertToHashableReceipt(records[i].Receipt); err != nil {
			return nil, fmt.Errorf("convert the receipt of tx %s: %w", records[i].TxHash, err)
		}
	}
	return receipts, nil
}

// convertToReceiptProto returns receipt as a receipt proto, with its bloom computed from its logs and each log
// numbered across the block. It returns an error if the effective gas price does not fit in a uint64.
func convertToReceiptProto(receipt *receipthash.IndexedReceipt) (*evmtypes.Receipt, error) {
	effectiveGasPrice := receipt.Receipt.EffectiveGasPrice()
	if !effectiveGasPrice.IsUint64() {
		return nil, fmt.Errorf("receipt of tx %s has effective gas price %s, wider than 64 bits",
			receipt.Receipt.TxHash(), effectiveGasPrice)
	}
	var status uint32
	if receipt.Receipt.Succeeded() {
		status = 1
	}
	logs := receipthash.ConvertToEthLogs(receipt)
	bloom := ethtypes.CreateBloom(&ethtypes.Receipt{Logs: logs})
	proto := &evmtypes.Receipt{
		TxType:            uint32(receipt.Receipt.TxType()),
		CumulativeGasUsed: receipt.CumulativeGasUsed,
		TxHashHex:         receipt.Receipt.TxHash().Hex(),
		GasUsed:           receipt.Receipt.GasUsed(),
		EffectiveGasPrice: effectiveGasPrice.Uint64(),
		BlockNumber:       receipt.BlockNumber,
		TransactionIndex:  receipt.TransactionIndex,
		Status:            status,
		From:              receipt.Receipt.From().Hex(),
		LogsBloom:         bloom[:],
	}
	if to, ok := receipt.Receipt.To().Get(); ok {
		proto.To = to.Hex()
	}
	if contractAddress, ok := receipt.Receipt.ContractAddress().Get(); ok {
		proto.ContractAddress = contractAddress.Hex()
	}
	if len(logs) > 0 {
		// A receipt proto without logs unmarshals with nil logs, and this keeps to that form.
		proto.Logs = evmtypes.NewLogsFromEth(logs)
	}
	return proto, nil
}
