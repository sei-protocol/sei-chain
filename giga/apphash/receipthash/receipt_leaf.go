package receipthash

import (
	"github.com/sei-protocol/sei-chain/giga/apphash/merkle"
)

// appendReceiptLeaf appends the preimage of a receipt's leaf in the receipts tree to dst and returns the extended
// slice.
func appendReceiptLeaf(
	// The bytes to append to.
	dst []byte,
	// The receipt. Its logs are not read, since some callers pass a receipt without its logs.
	receipt *HashableReceipt,
	// The number of logs the receipt's transaction emitted.
	logCount uint64,
	// The root of the receipt's logs tree.
	logsRoot [32]byte,
) []byte {
	dst = appendReceiptFields(dst, receipt, logCount)
	return append(dst, logsRoot[:]...)
}

// receiptLeafHashes returns the leaf hash of each receipt in the receipts tree, in order.
func receiptLeafHashes(
	// The block's receipts, in block order.
	receipts []HashableReceipt,
) [][32]byte {
	leafHashes := make([][32]byte, len(receipts))
	var scratch []byte
	for i := range receipts {
		var logHashes [][32]byte
		logHashes, scratch = logLeafHashes(receipts[i].logs, scratch)
		logCount := uint64(len(receipts[i].logs))
		scratch = appendReceiptLeaf(scratch[:0], &receipts[i], logCount, merkle.MerkleRoot(logHashes))
		leafHashes[i] = merkle.MerkleLeafHash(scratch)
	}
	return leafHashes
}
