package rpc

import (
	"encoding/hex"
	"strconv"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// Sizes of an encoded receipt without its logs, and of one encoded log without its topics and data.
const (
	receiptJSONBaseLen = 1200
	logJSONBaseLen     = 400
	topicJSONLen       = common.HashLength*2 + 5
)

// appendBlockReceiptsJSON appends the JSON array eth_getBlockReceipts returns for records, the
// receipts of the block with blockHash. Each element is byte-identical to the JSON encoding of
// encodeReceipt's result.
func appendBlockReceiptsJSON(dst []byte, records []receipttypes.ReceiptRecord, blockHash common.Hash) []byte {
	dst = append(dst, '[')
	for i, record := range records {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendReceiptJSON(dst, record.TxHash, record.Receipt, blockHash)
	}
	return append(dst, ']')
}

// blockReceiptsJSONLen estimates the length of the array appendBlockReceiptsJSON appends for records.
func blockReceiptsJSONLen(records []receipttypes.ReceiptRecord) int {
	size := 2
	for _, record := range records {
		size += receiptJSONBaseLen
		for _, log := range record.Receipt.Logs {
			if log != nil {
				size += logJSONBaseLen + len(log.Topics)*topicJSONLen + len(log.Data)*2
			}
		}
	}
	return size
}

// appendReceiptJSON appends the JSON encoding of encodeReceipt(hash, stored, blockHash).
func appendReceiptJSON(dst []byte, hash common.Hash, stored *evmtypes.Receipt, blockHash common.Hash) []byte {
	dst = append(dst, `{"blockHash":`...)
	dst = appendHexBytes(dst, blockHash[:])
	dst = append(dst, `,"blockNumber":`...)
	dst = appendHexUint(dst, stored.BlockNumber)
	dst = append(dst, `,"contractAddress":`...)
	dst = appendOptionalAddress(dst, stored.ContractAddress)
	dst = append(dst, `,"cumulativeGasUsed":`...)
	dst = appendHexUint(dst, stored.CumulativeGasUsed)
	dst = append(dst, `,"effectiveGasPrice":`...)
	dst = appendHexUint(dst, stored.EffectiveGasPrice)
	dst = append(dst, `,"from":`...)
	dst = appendAddress(dst, stored.From)
	dst = append(dst, `,"gasUsed":`...)
	dst = appendHexUint(dst, stored.GasUsed)
	dst = append(dst, `,"logs":[`...)
	first := true
	for _, log := range stored.Logs {
		if log == nil {
			continue
		}
		if !first {
			dst = append(dst, ',')
		}
		first = false
		dst = appendLogJSON(dst, log, hash, stored, blockHash)
	}
	dst = append(dst, `],"logsBloom":`...)
	var bloom ethtypes.Bloom
	bloom.SetBytes(stored.LogsBloom)
	dst = appendHexBytes(dst, bloom[:])
	dst = append(dst, `,"status":`...)
	dst = appendHexUint(dst, uint64(stored.Status))
	dst = append(dst, `,"to":`...)
	dst = appendOptionalAddress(dst, stored.To)
	dst = append(dst, `,"transactionHash":`...)
	dst = appendHexBytes(dst, hash[:])
	dst = append(dst, `,"transactionIndex":`...)
	dst = appendHexUint(dst, uint64(stored.TransactionIndex))
	dst = append(dst, `,"type":`...)
	dst = appendHexUint(dst, uint64(stored.TxType))
	return append(dst, '}')
}

// appendLogJSON appends the JSON encoding of the ethtypes.Log encodeReceipt builds for log.
func appendLogJSON(dst []byte, log *evmtypes.Log, hash common.Hash, stored *evmtypes.Receipt, blockHash common.Hash) []byte {
	dst = append(dst, `{"address":`...)
	dst = appendAddress(dst, log.Address)
	dst = append(dst, `,"topics":[`...)
	for i, topic := range log.Topics {
		if i > 0 {
			dst = append(dst, ',')
		}
		decoded := common.HexToHash(topic)
		dst = appendHexBytes(dst, decoded[:])
	}
	dst = append(dst, `],"data":`...)
	dst = appendHexBytes(dst, log.Data)
	dst = append(dst, `,"blockNumber":`...)
	dst = appendHexUint(dst, stored.BlockNumber)
	dst = append(dst, `,"transactionHash":`...)
	dst = appendHexBytes(dst, hash[:])
	dst = append(dst, `,"transactionIndex":`...)
	dst = appendHexUint(dst, uint64(stored.TransactionIndex))
	dst = append(dst, `,"blockHash":`...)
	dst = appendHexBytes(dst, blockHash[:])
	dst = append(dst, `,"logIndex":`...)
	dst = appendHexUint(dst, uint64(log.Index))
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

// appendAddress appends the address a stored hex string names.
func appendAddress(dst []byte, stored string) []byte {
	address := common.HexToAddress(stored)
	return appendHexBytes(dst, address[:])
}

// appendOptionalAddress appends the address a stored hex string names, or null when it is empty.
func appendOptionalAddress(dst []byte, stored string) []byte {
	if stored == "" {
		return append(dst, "null"...)
	}
	return appendAddress(dst, stored)
}
