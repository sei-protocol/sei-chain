package evm

import (
	"encoding/binary"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// EvmTimestamp is a block timestamp in Unix nanoseconds.
type EvmTimestamp uint64

// EvmTimestampFromTime converts a time within the unsigned Unix nanosecond range.
func EvmTimestampFromTime(t time.Time) (EvmTimestamp, error) {
	timestamp := EvmTimestamp(t.Unix())*EvmTimestamp(time.Second) + EvmTimestamp(t.Nanosecond()) //nolint:gosec // The round-trip check rejects overflow and negative times.
	if !timestamp.ToTime().Equal(t) {
		return 0, fmt.Errorf("time %s is outside unsigned Unix nanoseconds", t)
	}
	return timestamp, nil
}

// ToTime returns the timestamp as a UTC time.
func (t EvmTimestamp) ToTime() time.Time {
	return time.Unix(int64(t/1_000_000_000), int64(t%1_000_000_000)).UTC() //nolint:gosec // Quotient and remainder fit in int64.
}

// Unix returns the timestamp in whole Unix seconds.
func (t EvmTimestamp) Unix() uint64 { return uint64(t) / 1_000_000_000 }

// UnixMilli returns the timestamp in whole Unix milliseconds.
func (t EvmTimestamp) UnixMilli() uint64 { return uint64(t) / 1_000_000 }

// UnixNano returns the timestamp in Unix nanoseconds.
func (t EvmTimestamp) UnixNano() uint64 { return uint64(t) }

// PrevRandao returns the Keccak-256 hash of the timestamp encoded as a big-endian uint64.
func (t EvmTimestamp) PrevRandao() common.Hash {
	return crypto.Keccak256Hash(binary.BigEndian.AppendUint64(nil, uint64(t)))
}

// PrevRandao returns the PREVRANDAO for a block time within the unsigned Unix nanosecond range.
func PrevRandao(blockTime time.Time) common.Hash {
	return utils.OrPanic1(EvmTimestampFromTime(blockTime)).PrevRandao()
}

// EvmBlockHeader contains an EVM block's header and execution context.
type EvmBlockHeader struct {
	// Field order and types define the RLP encoding used for the block hash.
	Height     EvmHeight
	Timestamp  EvmTimestamp
	ParentHash common.Hash
	BaseFee    uint256.Int
	GasLimit   uint64
	GasUsed    uint64
	LogsBloom  ethtypes.Bloom
	TxRoot     common.Hash
}

// PrevRandao returns the PREVRANDAO derived from the header timestamp.
func (b EvmBlockHeader) PrevRandao() common.Hash { return b.Timestamp.PrevRandao() }

// Hash returns the Keccak-256 hash of the RLP-encoded header.
func (b EvmBlockHeader) Hash() common.Hash {
	return crypto.Keccak256Hash(utils.OrPanic1(rlp.EncodeToBytes(b)))
}
