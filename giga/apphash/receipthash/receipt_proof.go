package receipthash

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/giga/apphash/merkle"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// ReceiptProof proves that a receipt is a leaf of the receipts tree under a receipt hash. A ReceiptProof is
// immutable; create one with BuildReceiptProof().
type ReceiptProof struct {
	// The proven receipt, without its logs.
	receipt HashableReceipt

	// The number of logs the proven receipt's transaction emitted.
	logCount uint64

	// The root of the proven receipt's logs tree.
	logsRoot [32]byte

	// The number of receipts in the receipts tree.
	count uint64

	// The receipt's position in the receipts tree.
	index uint64

	// The sibling hashes on the path from the receipt's leaf to the root of the receipts tree, leaf end first.
	siblings [][32]byte
}

// LogProof proves that a log was emitted by a receipt of the receipts tree under a receipt hash. Create one with
// BuildLogProof(). It shares the proven log's topics and data with the receipts it was built from.
type LogProof struct {
	// The account that emitted the proven log.
	address common.Address

	// The proven log's topics.
	topics []common.Hash

	// The proven log's data.
	data []byte

	// The log's position in its receipt's logs tree.
	logIndex uint64

	// The sibling hashes on the path from the log's leaf to the root of its receipt's logs tree, leaf end first.
	logSiblings [][32]byte

	// The receipt that emitted the log, without its logs.
	receipt HashableReceipt

	// The number of logs the receipt's transaction emitted.
	receiptLogCount uint64

	// The number of receipts in the receipts tree.
	receiptCount uint64

	// The receipt's position in the receipts tree.
	receiptIndex uint64

	// The sibling hashes on the path from the receipt's leaf to the root of the receipts tree, leaf end first.
	receiptSiblings [][32]byte
}

// BuildReceiptProof returns the proof of one of a block's receipts. It returns an error if index is out of range.
// Each call rehashes every receipt, so it costs as much as ComputeReceiptHash().
func BuildReceiptProof(
	// The block's receipts, as passed to ComputeReceiptHash().
	receipts []HashableReceipt,
	// The position of the receipt to prove among receipts.
	index int,
) (*ReceiptProof, error) {
	if index < 0 || index >= len(receipts) {
		return nil, fmt.Errorf("receipt %d is out of range for %d receipts", index, len(receipts))
	}
	leafHashes := receiptLeafHashes(receipts)
	receipt := receipts[index]
	logHashes, _ := logLeafHashes(receipt.logs, nil)
	logCount := uint64(len(receipt.logs))
	receipt.logs = nil
	return &ReceiptProof{
		receipt:  receipt,
		logCount: logCount,
		logsRoot: merkle.MerkleRoot(logHashes),
		count:    uint64(len(receipts)),
		index:    uint64(index), //nolint:gosec // G115 - a slice index is never negative
		siblings: merkle.MerkleSiblings(leafHashes, index),
	}, nil
}

// BuildLogProof returns the proof of one log of one of a block's receipts. It returns an error if an index is out of
// range. Each call rehashes every receipt, so it costs as much as ComputeReceiptHash().
func BuildLogProof(
	// The block's receipts, as passed to ComputeReceiptHash(). The proof retains the proven log's topics and data,
	// so they must not be mutated afterward.
	receipts []HashableReceipt,
	// The position of the receipt that emitted the log among receipts.
	receiptIndex int,
	// The position of the log among the receipt's logs.
	logIndex int,
) (*LogProof, error) {
	if receiptIndex < 0 || receiptIndex >= len(receipts) {
		return nil, fmt.Errorf("receipt %d is out of range for %d receipts", receiptIndex, len(receipts))
	}
	receipt := receipts[receiptIndex]
	if logIndex < 0 || logIndex >= len(receipt.logs) {
		return nil, fmt.Errorf("log %d is out of range for receipt %d's %d logs",
			logIndex, receiptIndex, len(receipt.logs))
	}
	leafHashes := receiptLeafHashes(receipts)
	log := receipt.logs[logIndex]
	logHashes, _ := logLeafHashes(receipt.logs, nil)
	logCount := uint64(len(receipt.logs))
	receipt.logs = nil
	return &LogProof{
		address:         log.address,
		topics:          log.topics,
		data:            log.data,
		logIndex:        uint64(logIndex), //nolint:gosec // G115 - a slice index is never negative
		logSiblings:     merkle.MerkleSiblings(logHashes, logIndex),
		receipt:         receipt,
		receiptLogCount: logCount,
		receiptCount:    uint64(len(receipts)),
		receiptIndex:    uint64(receiptIndex), //nolint:gosec // G115 - a slice index is never negative
		receiptSiblings: merkle.MerkleSiblings(leafHashes, receiptIndex),
	}, nil
}

// ComputeReceiptHash returns the receipt hash of the receipts tree the proof places its receipt in. The proof shows
// that a block produced the receipt only when the result equals that block's receipt hash, taken from a trusted
// source. It returns an error unless the proof's index is less than its count and it holds the number of siblings
// they define.
func (p *ReceiptProof) ComputeReceiptHash() (apphash.ReceiptHash, error) {
	leafHash := merkle.MerkleLeafHash(appendReceiptLeaf(nil, &p.receipt, p.logCount, p.logsRoot))
	receiptsRoot, err := merkle.MerkleRootFromSiblings(p.count, p.index, leafHash, p.siblings)
	if err != nil {
		return apphash.ReceiptHash{}, fmt.Errorf("computing receipt hash from receipt proof: %w", err)
	}
	return computeReceiptHash(p.count, receiptsRoot), nil
}

// TxHash returns the hash of the proven receipt's transaction.
func (p *ReceiptProof) TxHash() common.Hash {
	return p.receipt.txHash
}

// Succeeded returns whether the proven receipt's transaction succeeded.
func (p *ReceiptProof) Succeeded() bool {
	return p.receipt.succeeded
}

// GasUsed returns the gas used by the proven receipt's transaction alone.
func (p *ReceiptProof) GasUsed() uint64 {
	return p.receipt.gasUsed
}

// LogCount returns the number of logs the proven receipt's transaction emitted.
func (p *ReceiptProof) LogCount() uint64 {
	return p.logCount
}

// Index returns the proven receipt's position among the block's receipts, which is also its transaction's index in
// the block.
func (p *ReceiptProof) Index() uint64 {
	return p.index
}

// TxType returns the EIP-2718 type of the proven receipt's transaction.
func (p *ReceiptProof) TxType() uint8 {
	return p.receipt.TxType()
}

// From returns the account that sent the proven receipt's transaction.
func (p *ReceiptProof) From() common.Address {
	return p.receipt.From()
}

// To returns the recipient of the proven receipt's transaction, or None for a contract creation.
func (p *ReceiptProof) To() utils.Option[common.Address] {
	return p.receipt.To()
}

// ContractAddress returns the address the proven receipt's transaction deploys a contract to, even if it reverted, or
// None unless that transaction is a contract creation.
func (p *ReceiptProof) ContractAddress() utils.Option[common.Address] {
	return p.receipt.ContractAddress()
}

// EffectiveGasPrice returns a copy of the price per unit of gas the proven receipt's transaction paid, in wei.
func (p *ReceiptProof) EffectiveGasPrice() *big.Int {
	return p.receipt.EffectiveGasPrice()
}

// ComputeReceiptHash returns the receipt hash of the receipts tree the proof places its log's receipt in. The proof
// shows that a block's transaction emitted the log only when the result equals that block's receipt hash, taken from
// a trusted source. It returns an error unless, in both the logs tree and the receipts tree, the proof's index is
// less than the tree's count and it holds the number of siblings they define.
func (p *LogProof) ComputeReceiptHash() (apphash.ReceiptHash, error) {
	logLeafHash := merkle.MerkleLeafHash(appendLogLeaf(nil, p.address, p.topics, p.data))
	logsRoot, err := merkle.MerkleRootFromSiblings(p.receiptLogCount, p.logIndex, logLeafHash, p.logSiblings)
	if err != nil {
		return apphash.ReceiptHash{}, fmt.Errorf("computing logs root from log proof: %w", err)
	}
	receiptLeafHash := merkle.MerkleLeafHash(appendReceiptLeaf(nil, &p.receipt, p.receiptLogCount, logsRoot))
	receiptsRoot, err := merkle.MerkleRootFromSiblings(
		p.receiptCount, p.receiptIndex, receiptLeafHash, p.receiptSiblings)
	if err != nil {
		return apphash.ReceiptHash{}, fmt.Errorf("computing receipts root from log proof: %w", err)
	}
	return computeReceiptHash(p.receiptCount, receiptsRoot), nil
}

// Address returns the account that emitted the proven log.
func (p *LogProof) Address() common.Address {
	return p.address
}

// Topics returns the proven log's topics. The caller must not mutate them.
func (p *LogProof) Topics() []common.Hash {
	return p.topics
}

// Data returns the proven log's data. The caller must not mutate it.
func (p *LogProof) Data() []byte {
	return p.data
}

// LogIndex returns the proven log's position among its receipt's logs.
func (p *LogProof) LogIndex() uint64 {
	return p.logIndex
}

// TxHash returns the hash of the transaction that emitted the proven log.
func (p *LogProof) TxHash() common.Hash {
	return p.receipt.txHash
}

// ReceiptIndex returns the position among the block's receipts of the proven log's receipt, which is also the index in
// the block of the transaction that emitted the log.
func (p *LogProof) ReceiptIndex() uint64 {
	return p.receiptIndex
}

// Succeeded returns whether the transaction that emitted the proven log succeeded.
func (p *LogProof) Succeeded() bool {
	return p.receipt.Succeeded()
}

// GasUsed returns the gas used by the transaction that emitted the proven log, alone.
func (p *LogProof) GasUsed() uint64 {
	return p.receipt.GasUsed()
}

// ReceiptLogCount returns the number of logs emitted by the transaction that emitted the proven log.
func (p *LogProof) ReceiptLogCount() uint64 {
	return p.receiptLogCount
}

// TxType returns the EIP-2718 type of the transaction that emitted the proven log.
func (p *LogProof) TxType() uint8 {
	return p.receipt.TxType()
}

// From returns the account that sent the transaction that emitted the proven log.
func (p *LogProof) From() common.Address {
	return p.receipt.From()
}

// To returns the recipient of the transaction that emitted the proven log, or None for a contract creation.
func (p *LogProof) To() utils.Option[common.Address] {
	return p.receipt.To()
}

// ContractAddress returns the address the transaction that emitted the proven log deploys a contract to, even if it
// reverted, or None unless that transaction is a contract creation.
func (p *LogProof) ContractAddress() utils.Option[common.Address] {
	return p.receipt.ContractAddress()
}

// EffectiveGasPrice returns a copy of the price per unit of gas paid by the transaction that emitted the proven log,
// in wei.
func (p *LogProof) EffectiveGasPrice() *big.Int {
	return p.receipt.EffectiveGasPrice()
}
