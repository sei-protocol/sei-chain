// Package types holds the records the receipt stores and the Giga chain reader read and return.
package types

import (
	"github.com/ethereum/go-ethereum/common"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

type ReceiptRecord struct {
	TxHash       common.Hash
	Receipt      *evmtypes.Receipt
	ReceiptBytes []byte // Optional pre-marshaled receipt (must match Receipt if set)
	// TxOffset and TxLength locate the transaction within its block's marshalled
	// proto(Block) body, excluding the block store's value framing. TxLength is 0
	// when the location is unknown.
	TxOffset uint32
	TxLength uint32
}

// MarshaledReceipt returns ReceiptBytes when set, and otherwise marshals Receipt.
func (r ReceiptRecord) MarshaledReceipt() ([]byte, error) {
	if len(r.ReceiptBytes) > 0 {
		return r.ReceiptBytes, nil
	}
	return r.Receipt.Marshal()
}
