package littidx

import (
	"encoding/binary"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
)

// A block part's value in LittDB lists the part's transaction hashes, then the lengths of its receipt
// records, then the records themselves, all in execution order:
//
//	[version:1][count:4 BE][count × txHash:32][count × recordLen:4 BE][records...]
//
// Each record is a receiptData encoding (see codec.go). The prefix [version][count][txHashes] is
// readable on its own, so the hashes can be fetched without the records.
const (
	// blockValueV1 is the current block value encoding version.
	blockValueV1 byte = 1

	// blockValueCountLen is the width of the uint32 receipt count.
	blockValueCountLen = 4

	// blockValueHeaderLen is the version byte plus the receipt count.
	blockValueHeaderLen = versionLen + blockValueCountLen

	// blockValueRecordLenLen is the width of one uint32 record length.
	blockValueRecordLenLen = 4

	// blockTxHashesKeySuffix follows a part key to name the secondary key aliasing that part's hash list.
	blockTxHashesKeySuffix = 'h'
)

// blockReceipt is one receipt in a block value.
type blockReceipt struct {
	// txHash is the hash of the receipt's transaction.
	txHash common.Hash
	// record is the receipt's receiptData encoding.
	record []byte
}

// blockTxHashesKey is the secondary key aliasing the hash list of one part of a block. Its length is
// disjoint from both the part keys and the tx-hash secondary keys.
func blockTxHashesKey(blockNumber uint64, part uint32) []byte {
	return append(littPartKey(blockNumber, part), blockTxHashesKeySuffix)
}

// blockTxHashesLen returns the length of a block value's hash-list prefix for count receipts.
func blockTxHashesLen(count int) uint32 {
	return uint32(blockValueHeaderLen + count*common.HashLength) //nolint:gosec // bounded by the value size
}

// serializeBlockValue encodes receipts as a block value. recordOffsets[i] is the offset of
// receipts[i].record within value.
func serializeBlockValue(receipts []blockReceipt) (value []byte, recordOffsets []uint32) {
	size := blockValueHeaderLen + len(receipts)*(common.HashLength+blockValueRecordLenLen)
	for _, receipt := range receipts {
		size += len(receipt.record)
	}
	value = make([]byte, 0, size)
	value = append(value, blockValueV1)
	value = binary.BigEndian.AppendUint32(value, uint32(len(receipts))) //nolint:gosec // bounded by the value size
	for _, receipt := range receipts {
		value = append(value, receipt.txHash[:]...)
	}
	for _, receipt := range receipts {
		value = binary.BigEndian.AppendUint32(value, uint32(len(receipt.record))) //nolint:gosec // see above
	}
	recordOffsets = make([]uint32, len(receipts))
	for i, receipt := range receipts {
		recordOffsets[i] = uint32(len(value)) //nolint:gosec // bounded by the value size
		value = append(value, receipt.record...)
	}
	return value, recordOffsets
}

// deserializeBlockTxHashes decodes the hash-list prefix of a block value, as aliased by blockTxHashesKey().
// It returns an error for an unknown version or a length that does not match the count.
func deserializeBlockTxHashes(bz []byte) ([]common.Hash, error) {
	count, err := blockValueCount(bz)
	if err != nil {
		return nil, err
	}
	if want := uint64(blockValueHeaderLen) + count*common.HashLength; uint64(len(bz)) != want {
		return nil, fmt.Errorf("block tx hashes have %d bytes, want %d for %d hashes", len(bz), want, count)
	}
	return readBlockTxHashes(bz, count), nil
}

// deserializeBlockValue decodes a block value. Each record aliases bz. It returns an error for an unknown
// version or lengths that do not account for the value exactly.
func deserializeBlockValue(bz []byte) ([]blockReceipt, error) {
	count, err := blockValueCount(bz)
	if err != nil {
		return nil, err
	}
	recordsStart := uint64(blockValueHeaderLen) + count*(common.HashLength+blockValueRecordLenLen)
	if uint64(len(bz)) < recordsStart {
		return nil, fmt.Errorf("block value has %d bytes, too short for the header of %d receipts",
			len(bz), count)
	}
	hashes := readBlockTxHashes(bz, count)
	lengths := bz[uint64(blockValueHeaderLen)+count*common.HashLength : recordsStart]

	receipts := make([]blockReceipt, count)
	offset := recordsStart
	for i := range receipts {
		end := offset + uint64(binary.BigEndian.Uint32(lengths[i*blockValueRecordLenLen:]))
		if end > uint64(len(bz)) {
			return nil, fmt.Errorf("block value has %d bytes, too short for receipt %d ending at %d",
				len(bz), i, end)
		}
		receipts[i] = blockReceipt{txHash: hashes[i], record: bz[offset:end]}
		offset = end
	}
	if offset != uint64(len(bz)) {
		return nil, fmt.Errorf("block value has %d bytes, but its receipts end at %d", len(bz), offset)
	}
	return receipts, nil
}

// blockValueCount validates the version of a block value, or of its hash-list prefix, and returns its
// receipt count.
func blockValueCount(bz []byte) (uint64, error) {
	if len(bz) < blockValueHeaderLen {
		return 0, fmt.Errorf("block value too short: %d bytes", len(bz))
	}
	if bz[0] != blockValueV1 {
		return 0, fmt.Errorf("unsupported block value version %d", bz[0])
	}
	return uint64(binary.BigEndian.Uint32(bz[versionLen:blockValueHeaderLen])), nil
}

// readBlockTxHashes copies the count hashes that follow a block value's header. bz must hold them.
func readBlockTxHashes(bz []byte, count uint64) []common.Hash {
	hashes := make([]common.Hash, count)
	for i := range hashes {
		copy(hashes[i][:], bz[blockValueHeaderLen+i*common.HashLength:])
	}
	return hashes
}
