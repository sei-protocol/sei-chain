package receiptdb

import (
	"fmt"
	"math"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/bitutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rlp"

	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

const blockHeaderVersion byte = 2

// ValidateBlockReceipts checks the finalized header, transaction byte count, and receipts.
func ValidateBlockReceipts(header abevm.EvmBlockHeader, txBytes uint64, receipts []receipttypes.ReceiptRecord) error {
	if err := validateBlockHeader(header); err != nil {
		return err
	}
	if err := ValidateBlockTxBytes(header.Height, len(receipts), txBytes); err != nil {
		return err
	}
	var gasUsed uint64
	var bloom ethtypes.Bloom
	for i, record := range receipts {
		receipt := record.Receipt
		if receipt == nil || receipt.BlockNumber != uint64(header.Height) || uint64(receipt.TransactionIndex) != uint64(i) { //nolint:gosec // i is a slice index.
			return fmt.Errorf("invalid receipt %d for EVM block %d", i, header.Height)
		}
		if receipt.GasUsed > header.GasUsed-gasUsed {
			return fmt.Errorf("receipt gas exceeds EVM block %d gas used", header.Height)
		}
		if len(receipt.LogsBloom) != 0 && len(receipt.LogsBloom) != len(bloom) {
			return fmt.Errorf("invalid bloom for receipt %d in EVM block %d", i, header.Height)
		}
		gasUsed += receipt.GasUsed
		bitutil.ORBytes(bloom[:], bloom[:], receipt.LogsBloom)
	}
	if gasUsed != header.GasUsed || bloom != header.LogsBloom {
		return fmt.Errorf("receipts disagree with EVM block %d gas used or logs bloom", header.Height)
	}
	return nil
}

// ValidateBlockTxBytes checks that the transaction byte count is zero exactly when the block is empty.
func ValidateBlockTxBytes(height abevm.EvmHeight, txCount int, txBytes uint64) error {
	if (txBytes == 0) != (txCount == 0) {
		return fmt.Errorf("invalid transaction byte count %d for EVM block %d with %d transactions", txBytes, height, txCount)
	}
	return nil
}

// EncodeBlockHeader encodes a finalized EVM header for receipt storage.
func EncodeBlockHeader(header abevm.EvmBlockHeader) ([]byte, error) {
	raw, err := rlp.EncodeToBytes(header)
	if err != nil {
		return nil, err
	}
	return append([]byte{blockHeaderVersion}, raw...), nil
}

// DecodeBlockHeader decodes a stored EVM header.
func DecodeBlockHeader(raw []byte) (abevm.EvmBlockHeader, error) {
	var header abevm.EvmBlockHeader
	if len(raw) == 0 || raw[0] != blockHeaderVersion {
		return header, fmt.Errorf("invalid EVM block header encoding")
	}
	if err := rlp.DecodeBytes(raw[1:], &header); err != nil {
		return header, err
	}
	return header, validateBlockHeader(header)
}

func validateBlockHeader(header abevm.EvmBlockHeader) error {
	if header.Height == 0 || header.Height > math.MaxInt64 {
		return fmt.Errorf("invalid EVM block height %d", header.Height)
	}
	if header.TxRoot == (common.Hash{}) {
		return fmt.Errorf("missing transaction root for EVM block %d", header.Height)
	}
	if header.GasLimit == 0 || header.GasUsed > header.GasLimit {
		return fmt.Errorf("invalid gas used %d or limit %d for EVM block %d", header.GasUsed, header.GasLimit, header.Height)
	}
	return nil
}
