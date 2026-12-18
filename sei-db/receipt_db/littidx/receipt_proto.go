package littidx

import (
	"bytes"
	"fmt"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// convertToHashableReceipts returns the receipts of records, in the same order. It returns an error if a receipt does
// not convert (see receipthash.ConvertToHashableReceipt()), or is the receipt of a tx other than its record's.
func convertToHashableReceipts(records []receipttypes.ReceiptRecord) ([]receipthash.HashableReceipt, error) {
	receipts := make([]receipthash.HashableReceipt, len(records))
	for i := range records {
		var err error
		if receipts[i], err = receipthash.ConvertToHashableReceipt(records[i].Receipt); err != nil {
			return nil, fmt.Errorf("convert the receipt of tx %s: %w", records[i].TxHash, err)
		}
		if receipts[i].TxHash() != records[i].TxHash {
			return nil, fmt.Errorf("record of tx %s holds the receipt of tx %s",
				records[i].TxHash, receipts[i].TxHash())
		}
	}
	return receipts, nil
}

// requireRecordsMatchIndexedReceipts returns an error if a record's receipt holds a transaction index, cumulative gas
// used, logs bloom or log index other than the one its indexed receipt derives.
func requireRecordsMatchIndexedReceipts(
	// A block's records, in block order.
	records []receipttypes.ReceiptRecord,
	// The block's receipts as receipthash.NewIndexedReceipts() indexes them, in the same order as records.
	indexed []receipthash.IndexedReceipt,
) error {
	for i := range records {
		receipt := records[i].Receipt
		if receipt.TransactionIndex != indexed[i].TransactionIndex {
			return fmt.Errorf("receipt of tx %s has transaction index %d, but is at index %d of its block",
				records[i].TxHash, receipt.TransactionIndex, indexed[i].TransactionIndex)
		}
		if receipt.CumulativeGasUsed != indexed[i].CumulativeGasUsed {
			return fmt.Errorf("receipt of tx %s has cumulative gas used %d, but the block's gas sums to %d",
				records[i].TxHash, receipt.CumulativeGasUsed, indexed[i].CumulativeGasUsed)
		}
		if !bytes.Equal(receipt.LogsBloom, indexed[i].LogsBloom[:]) {
			return fmt.Errorf("receipt of tx %s has a logs bloom other than the one its logs produce",
				records[i].TxHash)
		}
		logIndex := indexed[i].FirstLogIndex
		for j, log := range receipt.Logs {
			if log.Index != logIndex {
				return fmt.Errorf("log %d of tx %s has index %d, but is log %d of the block",
					j, records[i].TxHash, log.Index, logIndex)
			}
			logIndex++
		}
	}
	return nil
}

// convertToReceiptProto returns receipt as a receipt proto, with each log numbered across the block. It returns an
// error if the effective gas price does not fit in a uint64.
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
		LogsBloom:         bytes.Clone(receipt.LogsBloom[:]),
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
