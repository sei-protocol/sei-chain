package apphash

import (
	"encoding/binary"
	"fmt"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// Design note: protobuf format intentionally not used, as protobuf serialization is notoriously non-deterministic.

// Byte offsets of each field in the canonical format, which is the fields in declaration order with no padding.
const (
	versionOffset         = 0
	chainIDOffset         = versionOffset + 1
	blockHeightOffset     = chainIDOffset + 8
	blockHashOffset       = blockHeightOffset + 8
	stateHashOffset       = blockHashOffset + 32
	budHashOffset         = stateHashOffset + 32
	receiptHashOffset     = budHashOffset + 32
	previousAppHashOffset = receiptHashOffset + 32

	// serializedSize is the length of the canonical format.
	serializedSize = previousAppHashOffset + 32
)

// Serialize the app hash into the canonical byte format.
// Produces deterministic output. Errors on a record built by NewZeroAppHashData() or NewRestoreAnchorAppHashData().
func (ahd *AppHashData) Serialize() ([]byte, error) {
	if ahd.zeroHash {
		return nil, fmt.Errorf("the zero app hash data of block %d cannot be serialized", ahd.blockHeight)
	}
	if ahd.restoreAnchor {
		return nil, fmt.Errorf("the restore anchor of block %d has no preimage to serialize", ahd.blockHeight)
	}
	return ahd.canonicalBytes(), nil
}

// Returns the canonical byte format of the app hash.
func (ahd *AppHashData) canonicalBytes() []byte {
	data := make([]byte, 0, serializedSize)
	data = append(data, ahd.version)
	data = binary.BigEndian.AppendUint64(data, uint64(ahd.chainID))
	data = binary.BigEndian.AppendUint64(data, uint64(ahd.blockHeight))
	data = append(data, ahd.blockHash[:]...)
	data = append(data, ahd.stateHash[:]...)
	data = append(data, ahd.budHash[:]...)
	data = append(data, ahd.receiptHash[:]...)
	data = append(data, ahd.previousAppHash[:]...)
	return data
}

// Deserialize the app hash from the canonical byte format. It returns an error unless data starts with a
// supported schema version and is exactly the length that version defines.
func Deserialize(data []byte) (*AppHashData, error) {
	if len(data) < 1 {
		return nil, fmt.Errorf("app hash data is empty")
	}
	if version := data[versionOffset]; version != appHashVersion {
		return nil, fmt.Errorf("unsupported app hash version %d, want %d", version, appHashVersion)
	}
	if len(data) != serializedSize {
		return nil, fmt.Errorf("app hash data is %d bytes, want %d", len(data), serializedSize)
	}
	return NewAppHashData(
		abevm.ChainID(binary.BigEndian.Uint64(data[chainIDOffset:blockHeightOffset])),
		abevm.EvmHeight(binary.BigEndian.Uint64(data[blockHeightOffset:blockHashOffset])),
		[32]byte(data[blockHashOffset:stateHashOffset]),
		[32]byte(data[stateHashOffset:budHashOffset]),
		BUDHash(data[budHashOffset:receiptHashOffset]),
		ReceiptHash(data[receiptHashOffset:previousAppHashOffset]),
		[32]byte(data[previousAppHashOffset:serializedSize]),
	), nil
}
