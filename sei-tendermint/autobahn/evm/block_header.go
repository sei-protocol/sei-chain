package evm

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// EvmTimestamp is the number of nanoseconds since the Unix epoch, stored as a time.Duration.
type EvmTimestamp time.Duration

// EvmTimestampFromTime returns the elapsed nanoseconds since the Unix epoch.
func EvmTimestampFromTime(t time.Time) (EvmTimestamp, error) {
	timestamp := EvmTimestamp(t.UnixNano())
	if timestamp < 0 || !timestamp.ToTime().Equal(t) {
		return 0, fmt.Errorf("time %s is outside the EVM timestamp range", t)
	}
	return timestamp, nil
}

// EvmTimestampFromUnixNano returns a timestamp from unsigned Unix nanoseconds.
func EvmTimestampFromUnixNano(nanos uint64) (EvmTimestamp, error) {
	timestamp, ok := utils.SafeCast[EvmTimestamp](nanos)
	if !ok {
		return 0, fmt.Errorf("Unix nanoseconds %d are outside the EVM timestamp range", nanos)
	}
	return timestamp, nil
}

// AddNanoseconds returns the timestamp after nanos have elapsed, or an error if it is out of range.
func (t EvmTimestamp) AddNanoseconds(nanos uint64) (EvmTimestamp, error) {
	if t < 0 || nanos > math.MaxInt64-t.UnixNano() {
		return 0, fmt.Errorf("EVM timestamp %d plus %d nanoseconds is outside the EVM timestamp range", t, nanos)
	}
	return EvmTimestamp(t.UnixNano() + nanos), nil //nolint:gosec // The sum fits in a non-negative int64.
}

// ToTime returns the timestamp as a UTC time.
func (t EvmTimestamp) ToTime() time.Time {
	return time.Unix(0, int64(t)).UTC()
}

// Unix returns the timestamp in whole Unix seconds.
func (t EvmTimestamp) Unix() uint64 { return t.UnixNano() / uint64(time.Second) }

// UnixMilli returns the timestamp in whole Unix milliseconds.
func (t EvmTimestamp) UnixMilli() uint64 { return t.UnixNano() / uint64(time.Millisecond) }

// UnixNano returns the timestamp in Unix nanoseconds.
func (t EvmTimestamp) UnixNano() uint64 {
	return uint64(t) //nolint:gosec // Valid EVM timestamps are non-negative.
}

// EncodeRLP writes the timestamp as an unsigned Unix nanosecond count.
func (t EvmTimestamp) EncodeRLP(w io.Writer) error {
	if t < 0 {
		return fmt.Errorf("cannot encode negative EVM timestamp %d", t)
	}
	return rlp.Encode(w, t.UnixNano())
}

// DecodeRLP reads an unsigned Unix nanosecond count in the EVM timestamp range.
func (t *EvmTimestamp) DecodeRLP(s *rlp.Stream) error {
	nanos, err := s.Uint64()
	if err != nil {
		return err
	}
	timestamp, err := EvmTimestampFromUnixNano(nanos)
	if err != nil {
		return err
	}
	*t = timestamp
	return nil
}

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
}

// PrevRandao returns the PREVRANDAO derived from the header timestamp.
func (b EvmBlockHeader) PrevRandao() common.Hash { return b.Timestamp.PrevRandao() }

// Hash returns the Keccak-256 hash of the RLP-encoded header.
func (b EvmBlockHeader) Hash() common.Hash {
	return crypto.Keccak256Hash(utils.OrPanic1(rlp.EncodeToBytes(b)))
}
