package receipthash

import (
	"fmt"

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

// receiptLeafHashes returns the leaf hash of each receipt in the receipts tree, in order. It returns an error for
// receipts that fail validateReceipts().
func receiptLeafHashes(
	// The block's receipts, in block order.
	receipts []HashableReceipt,
) ([][32]byte, error) {
	if err := validateReceipts(receipts); err != nil {
		return nil, fmt.Errorf("validating receipts: %w", err)
	}
	leafHashes := make([][32]byte, len(receipts))
	var scratch []byte
	for i := range receipts {
		var logHashes [][32]byte
		logHashes, scratch = logLeafHashes(receipts[i].Logs, scratch)
		logCount := uint64(len(receipts[i].Logs))
		scratch = appendReceiptLeaf(scratch[:0], &receipts[i], logCount, merkle.MerkleRoot(logHashes))
		leafHashes[i] = merkle.MerkleLeafHash(scratch)
	}
	return leafHashes, nil
}

// validateReceipts returns an error unless every receipt passes validateReceipt() and their block indices are
// strictly increasing.
func validateReceipts(
	// The block's receipts, in block order.
	receipts []HashableReceipt,
) error {
	for i := range receipts {
		if err := validateReceipt(&receipts[i]); err != nil {
			return fmt.Errorf("receipt %d: %w", i, err)
		}
		if i > 0 && receipts[i].BlockIndex <= receipts[i-1].BlockIndex {
			return fmt.Errorf("receipt %d: block index %d does not follow block index %d",
				i, receipts[i].BlockIndex, receipts[i-1].BlockIndex)
		}
	}
	return nil
}

// validateReceipt returns an error unless every log of receipt has at most maxLogTopics topics.
func validateReceipt(receipt *HashableReceipt) error {
	for i, log := range receipt.Logs {
		if len(log.Topics) > maxLogTopics {
			return fmt.Errorf("log %d has %d topics, more than %d", i, len(log.Topics), maxLogTopics)
		}
	}
	return nil
}
