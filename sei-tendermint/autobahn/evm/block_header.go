package evm

import (
	"encoding/binary"
	"fmt"
	"math"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// EvmTimestamp is an unsigned count of nanoseconds since the Unix epoch.
type EvmTimestamp uint64

// EvmTimestampFromTime returns the elapsed nanoseconds since the Unix epoch.
func EvmTimestampFromTime(t time.Time) (EvmTimestamp, error) {
	seconds, ok := utils.SafeCast[uint64](t.Unix())
	nanos := uint64(t.Nanosecond()) //nolint:gosec // Nanosecond returns a value in [0, 1e9).
	if !ok || seconds > (math.MaxUint64-nanos)/uint64(time.Second) {
		return 0, fmt.Errorf("time %s is outside the EVM timestamp range", t)
	}
	timestamp := EvmTimestamp(seconds*uint64(time.Second) + nanos)
	if !timestamp.ToTime().Equal(t) {
		return 0, fmt.Errorf("time %s is outside the EVM timestamp range", t)
	}
	return timestamp, nil
}

// AddNanoseconds returns the timestamp after nanos have elapsed, or an error if it is out of range.
func (t EvmTimestamp) AddNanoseconds(nanos uint64) (EvmTimestamp, error) {
	if EvmTimestamp(nanos) > math.MaxUint64-t {
		return 0, fmt.Errorf("EVM timestamp %d plus %d nanoseconds is outside the EVM timestamp range", t, nanos)
	}
	return t + EvmTimestamp(nanos), nil
}

// ToTime returns the timestamp as a UTC time.
func (t EvmTimestamp) ToTime() time.Time {
	seconds, nanos := t.UnixNano()/uint64(time.Second), t.UnixNano()%uint64(time.Second)
	return time.Unix(int64(seconds), int64(nanos)).UTC() //nolint:gosec // Both components fit in int64.
}

// Unix returns the timestamp in whole Unix seconds.
func (t EvmTimestamp) Unix() uint64 { return t.UnixNano() / uint64(time.Second) }

// UnixMilli returns the timestamp in whole Unix milliseconds.
func (t EvmTimestamp) UnixMilli() uint64 { return t.UnixNano() / uint64(time.Millisecond) }

// UnixNano returns the timestamp in Unix nanoseconds.
func (t EvmTimestamp) UnixNano() uint64 { return uint64(t) }

// PrevRandao returns the Keccak-256 hash of the timestamp encoded as a big-endian uint64.
func (t EvmTimestamp) PrevRandao() common.Hash {
	return crypto.Keccak256Hash(binary.BigEndian.AppendUint64(nil, t.UnixNano()))
}

// PrevRandao returns the PREVRANDAO for a block time in the EVM timestamp range.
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
	// FinalizedHash is the block hash recorded at execution, when supplied.
	FinalizedHash utils.Option[common.Hash] `rlp:"-"`
}

// PrevRandao returns the PREVRANDAO derived from the header timestamp.
func (b EvmBlockHeader) PrevRandao() common.Hash { return b.Timestamp.PrevRandao() }

// Hash returns the finalized block hash, or the Keccak-256 hash of the RLP-encoded header.
func (b EvmBlockHeader) Hash() common.Hash {
	if hash, ok := b.FinalizedHash.Get(); ok {
		return hash
	}
	return crypto.Keccak256Hash(utils.OrPanic1(rlp.EncodeToBytes(b)))
}

// BlockRef returns the header's execution context for the application.
func (b EvmBlockHeader) BlockRef() BlockRef {
	randao := b.PrevRandao()
	if b.Height == 0 {
		randao = common.Hash{}
	}
	return BlockRef{
		Height: types.RoadHeight(b.Height), UnixNano: b.Timestamp.UnixNano(),
		ParentHash: b.ParentHash, BaseFee: b.BaseFee.ToBig(), PrevRandao: randao,
	}
}
