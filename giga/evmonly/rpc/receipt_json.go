package rpc

import (
	"encoding/hex"
	"encoding/json"
	"strconv"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// Upper bounds on the encoded length of a receipt without its logs, of a log without its topics
// and data, and of one topic.
const (
	receiptJSONBaseLen = 1100
	logJSONBaseLen     = 360
	topicJSONLen       = 2*common.HashLength + len(`"0x",`)
)

// encodeReceipt returns receipt, held by the block with blockHash, as eth_getTransactionReceipt encodes it.
func encodeReceipt(receipt *receipthash.IndexedReceipt, blockHash common.Hash) json.RawMessage {
	return appendReceiptJSON(make([]byte, 0, receiptJSONLen(receipt)), receipt, blockHash)
}

// encodeBlockReceipts returns receipts, held by the block with blockHash, as the array eth_getBlockReceipts
// returns: each element is what encodeReceipt returns for that receipt.
func encodeBlockReceipts(receipts []receipthash.IndexedReceipt, blockHash common.Hash) json.RawMessage {
	size := len("[]")
	for i := range receipts {
		size += receiptJSONLen(&receipts[i]) + len(",")
	}
	dst := append(make([]byte, 0, size), '[')
	for i := range receipts {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendReceiptJSON(dst, &receipts[i], blockHash)
	}
	return append(dst, ']')
}

// receiptJSONLen returns an upper bound on the length of what appendReceiptJSON appends for receipt.
func receiptJSONLen(receipt *receipthash.IndexedReceipt) int {
	size := receiptJSONBaseLen
	logs := receipt.Receipt.Logs()
	for i := range logs {
		size += logJSONBaseLen + len(logs[i].Topics())*topicJSONLen + hex.EncodedLen(len(logs[i].Data()))
	}
	return size
}

// appendReceiptJSON appends the JSON object for receipt, held by the block with blockHash. Its keys are in
// lexical order and its logs are encoded as go-ethereum encodes a log.
func appendReceiptJSON(dst []byte, receipt *receipthash.IndexedReceipt, blockHash common.Hash) []byte {
	txHash := receipt.Receipt.TxHash()
	from := receipt.Receipt.From()
	var status uint64
	if receipt.Receipt.Succeeded() {
		status = 1
	}

	dst = append(dst, `{"blockHash":`...)
	dst = appendHexBytes(dst, blockHash[:])
	dst = append(dst, `,"blockNumber":`...)
	dst = appendHexUint(dst, receipt.BlockNumber)
	dst = append(dst, `,"contractAddress":`...)
	dst = appendOptionalAddress(dst, receipt.Receipt.ContractAddress())
	dst = append(dst, `,"cumulativeGasUsed":`...)
	dst = appendHexUint(dst, receipt.CumulativeGasUsed)
	dst = append(dst, `,"effectiveGasPrice":"0x`...)
	dst = receipt.Receipt.EffectiveGasPrice().Append(dst, 16)
	dst = append(dst, `","from":`...)
	dst = appendHexBytes(dst, from[:])
	dst = append(dst, `,"gasUsed":`...)
	dst = appendHexUint(dst, receipt.Receipt.GasUsed())
	dst = append(dst, `,"logs":[`...)
	logs := receipt.Receipt.Logs()
	for i := range logs {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendLogJSON(dst, &logs[i], receipt, i, blockHash)
	}
	dst = append(dst, `],"logsBloom":`...)
	dst = appendHexBytes(dst, receipt.LogsBloom[:])
	dst = append(dst, `,"status":`...)
	dst = appendHexUint(dst, status)
	dst = append(dst, `,"to":`...)
	dst = appendOptionalAddress(dst, receipt.Receipt.To())
	dst = append(dst, `,"transactionHash":`...)
	dst = appendHexBytes(dst, txHash[:])
	dst = append(dst, `,"transactionIndex":`...)
	dst = appendHexUint(dst, uint64(receipt.TransactionIndex))
	dst = append(dst, `,"type":`...)
	dst = appendHexUint(dst, uint64(receipt.Receipt.TxType()))
	return append(dst, '}')
}

// appendLogJSON appends the JSON object for log, the i-th log of receipt, held by the block with blockHash.
func appendLogJSON(
	dst []byte, log *receipthash.HashableLog, receipt *receipthash.IndexedReceipt, i int, blockHash common.Hash,
) []byte {
	address := log.Address()
	txHash := receipt.Receipt.TxHash()

	dst = append(dst, `{"address":`...)
	dst = appendHexBytes(dst, address[:])
	dst = append(dst, `,"topics":`...)
	topics := log.Topics()
	if topics == nil {
		dst = append(dst, "null"...)
	} else {
		dst = append(dst, '[')
		for j := range topics {
			if j > 0 {
				dst = append(dst, ',')
			}
			dst = appendHexBytes(dst, topics[j][:])
		}
		dst = append(dst, ']')
	}
	dst = append(dst, `,"data":`...)
	dst = appendHexBytes(dst, log.Data())
	dst = append(dst, `,"blockNumber":`...)
	dst = appendHexUint(dst, receipt.BlockNumber)
	dst = append(dst, `,"transactionHash":`...)
	dst = appendHexBytes(dst, txHash[:])
	dst = append(dst, `,"transactionIndex":`...)
	dst = appendHexUint(dst, uint64(receipt.TransactionIndex))
	dst = append(dst, `,"blockHash":`...)
	dst = appendHexBytes(dst, blockHash[:])
	dst = append(dst, `,"logIndex":`...)
	//nolint:gosec // a slice index is never negative
	dst = appendHexUint(dst, uint64(receipt.FirstLogIndex)+uint64(i))
	return append(dst, `,"removed":false}`...)
}

// appendHexBytes appends b as a quoted 0x-prefixed hex string.
func appendHexBytes(dst, b []byte) []byte {
	dst = append(dst, `"0x`...)
	dst = hex.AppendEncode(dst, b)
	return append(dst, '"')
}

// appendHexUint appends v as a quoted 0x-prefixed hex quantity.
func appendHexUint(dst []byte, v uint64) []byte {
	dst = append(dst, `"0x`...)
	dst = strconv.AppendUint(dst, v, 16)
	return append(dst, '"')
}

// appendOptionalAddress appends address as a quoted hex string, or null when there is none.
func appendOptionalAddress(dst []byte, optional utils.Option[common.Address]) []byte {
	address, ok := optional.Get()
	if !ok {
		return append(dst, "null"...)
	}
	return appendHexBytes(dst, address[:])
}
