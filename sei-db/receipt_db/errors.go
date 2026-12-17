package receiptdb

import (
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// PrunedError identifies a pruned block height and its retention floor when known.
type PrunedError struct {
	Height abevm.EvmHeight
	Base   utils.Option[abevm.EvmHeight]
}

// Error returns the pruning sentinel's message.
func (e *PrunedError) Error() string { return abevm.ErrPruned.Error() }

// Unwrap returns the pruning sentinel.
func (e *PrunedError) Unwrap() error { return abevm.ErrPruned }
