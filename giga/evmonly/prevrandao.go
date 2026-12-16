package evmonly

import (
	"time"

	"github.com/ethereum/go-ethereum/common"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// PrevRandao returns the PREVRANDAO of a block with the given time: the Keccak-256 hash of the time
// in Unix nanoseconds, as a big-endian uint64. It is a hash of the proposer-chosen block time, not
// randomness. blockTime must not be before the Unix epoch.
func PrevRandao(blockTime time.Time) common.Hash {
	return utils.OrPanic1(abevm.EvmTimestampFromTime(blockTime)).PrevRandao()
}
