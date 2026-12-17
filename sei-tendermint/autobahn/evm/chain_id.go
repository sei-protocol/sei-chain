package evm

import (
	"errors"
	"math/big"
)

// ChainID is an EVM chain identifier.
type ChainID uint64

// ToBig returns the chain ID as a new big integer.
func (id ChainID) ToBig() *big.Int { return new(big.Int).SetUint64(uint64(id)) }

// ChainIDFromBig converts a non-negative chain ID that fits in uint64.
func ChainIDFromBig(id *big.Int) (ChainID, error) {
	if id == nil || !id.IsUint64() {
		return 0, errors.New("chain ID must fit in uint64")
	}
	return ChainID(id.Uint64()), nil
}
