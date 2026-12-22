package types

import (
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
)

// Transaction is a transaction committed in a finalized block, and its place in the chain.
type Transaction struct {
	Tx *ethtypes.Transaction
	// Sender is the address the transaction executed for.
	Sender common.Address
	// Index is the transaction's position in its block.
	Index       uint32
	BlockNumber uint64
	BlockHash   common.Hash
	BlockTime   time.Time
	// BaseFee is the block's base fee when supplied with the transaction.
	BaseFee *big.Int
}

// Receipt is the receipt of a transaction committed in a finalized block.
type Receipt struct {
	Receipt receipthash.IndexedReceipt
	// BlockHash is the hash of the block holding the transaction.
	BlockHash common.Hash
}
