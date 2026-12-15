package rpc

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/export"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

type txAPI struct {
	backend Backend
}

// GetTransactionCount returns the address nonce in the committed EVM state after block. The pending
// tag returns the next nonce the sender's transactions are admitted at instead.
func (api *txAPI) GetTransactionCount(ctx context.Context, address common.Address, block ethrpc.BlockNumberOrHash) (*hexutil.Uint64, error) {
	if number, ok := block.Number(); ok && number == ethrpc.PendingBlockNumber {
		nonce, err := api.backend.EvmPendingNonce(ctx, address)
		if err != nil {
			if errors.Is(err, abevm.ErrPendingNonceUnavailable) || errors.Is(err, abevm.ErrLaneUnavailable) {
				return nil, rpcerr.ResourceUnavailable(err)
			}
			return nil, err
		}
		return (*hexutil.Uint64)(&nonce), nil
	}
	height, latest, err := stateHeight(ctx, api.backend, block)
	if err != nil {
		return nil, err
	}
	nonce, err := readState(ctx, func() (uint64, error) {
		if latest {
			return api.backend.EvmTransactionCount(address), nil
		}
		return api.backend.EvmNonceAt(address, height)
	})
	if err != nil {
		return nil, err
	}
	return (*hexutil.Uint64)(&nonce), nil
}

// GetTransactionReceipt returns the receipt of hash's transaction, or nil when no finalized block
// holds it.
func (api *txAPI) GetTransactionReceipt(ctx context.Context, hash common.Hash) (map[string]any, error) {
	found, err := transactionReceipt(ctx, api.backend, hash)
	receipt, ok := found.Get()
	if err != nil || !ok {
		return nil, err
	}
	return encodeReceipt(hash, receipt.Receipt, receipt.BlockHash), nil
}

// GetTransactionByHash returns hash's transaction as committed in a finalized block, or nil when
// no finalized block holds it. This server tracks no local mempool, so unlike a full Ethereum node
// it never returns a pending result.
func (api *txAPI) GetTransactionByHash(ctx context.Context, hash common.Hash) (*export.RPCTransaction, error) {
	found, err := transactionByHash(ctx, api.backend, hash)
	tx, ok := found.Get()
	if err != nil || !ok {
		return nil, err
	}
	blockUnix, ok := utils.SafeCast[uint64](tx.BlockTime.Unix())
	if !ok {
		return nil, fmt.Errorf("block %d time is negative: %s", tx.BlockNumber, tx.BlockTime)
	}
	baseFee := tx.BaseFee
	if baseFee == nil {
		baseFee, err = blockBaseFee(ctx, api.backend, utils.Clamp[int64](tx.BlockNumber))
		if err != nil {
			return nil, err
		}
	}
	result := export.NewRPCTransaction(tx.Tx, tx.BlockHash, tx.BlockNumber, blockUnix, uint64(tx.Index),
		baseFee, api.backend.EvmChainConfig())
	if result.From == (common.Address{}) {
		// The transaction's own signature did not resolve a sender, an edge case for some legacy
		// transaction shapes.
		result.From = tx.Sender
	}
	return result, nil
}

// GetRawTransactionByHash returns the binary encoding of hash's transaction as committed in a
// finalized block. It returns no bytes, encoded as "0x", when no finalized block holds it.
func (api *txAPI) GetRawTransactionByHash(ctx context.Context, hash common.Hash) (hexutil.Bytes, error) {
	found, err := transactionByHash(ctx, api.backend, hash)
	tx, ok := found.Get()
	if err != nil || !ok {
		return nil, err
	}
	raw, err := tx.Tx.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("encode transaction %s: %w", hash, err)
	}
	return raw, nil
}

// transactionByHash returns the transaction with hash and its place in the chain, or None when no finalized block
// holds it.
func transactionByHash(ctx context.Context, backend Backend, hash common.Hash) (utils.Option[*receipttypes.Transaction], error) {
	found, err := backend.TransactionByHash(ctx, hash)
	if err != nil {
		return utils.None[*receipttypes.Transaction](), TranslateBlockError(err, utils.None[int64]())
	}
	return found, nil
}

// transactionReceipt returns the receipt of the transaction with hash, or None when no finalized block holds it.
func transactionReceipt(ctx context.Context, backend Backend, hash common.Hash) (utils.Option[*receipttypes.Receipt], error) {
	found, err := backend.TransactionReceipt(ctx, hash)
	if err != nil {
		return utils.None[*receipttypes.Receipt](), TranslateBlockError(err, utils.None[int64]())
	}
	return found, nil
}

// GetVMError returns the EVM error hash's transaction failed with, or "" when it succeeded or the
// error is no longer recorded. It returns an error when no finalized block holds hash.
func (api *txAPI) GetVMError(ctx context.Context, hash common.Hash) (string, error) {
	found, err := transactionReceipt(ctx, api.backend, hash)
	if err != nil {
		return "", err
	}
	receipt, ok := found.Get()
	if !ok {
		return "", rpcerr.ResourceNotFound(receiptdb.ErrNotFound)
	}
	return receipt.Receipt.VmError, nil
}

// GetTransactionErrorByHash returns the EVM error hash's transaction failed with, or "" when it
// succeeded, the error is no longer recorded, or no finalized block holds hash.
func (api *txAPI) GetTransactionErrorByHash(ctx context.Context, hash common.Hash) (string, error) {
	found, err := transactionReceipt(ctx, api.backend, hash)
	receipt, ok := found.Get()
	if err != nil || !ok {
		return "", err
	}
	return receipt.Receipt.VmError, nil
}

// decodeBlockTx decodes the raw transaction bytes stored at index in block
// blockNumber, identifying the failing position in the returned error.
func decodeBlockTx(raw abevm.RawTx, blockNumber int64, index int) (*ethtypes.Transaction, error) {
	ethtx := new(ethtypes.Transaction)
	if err := ethtx.UnmarshalBinary(raw); err != nil {
		return nil, fmt.Errorf("decode transaction at block %d index %d: %w", blockNumber, index, err)
	}
	return ethtx, nil
}

func encodeReceipt(hash common.Hash, stored *evmtypes.Receipt, blockHash common.Hash) map[string]any {
	logs := make([]*ethtypes.Log, 0, len(stored.Logs))
	for _, storedLog := range stored.Logs {
		if storedLog == nil {
			continue
		}
		topics := make([]common.Hash, len(storedLog.Topics))
		for i, topic := range storedLog.Topics {
			topics[i] = common.HexToHash(topic)
		}
		logs = append(logs, &ethtypes.Log{
			Address:     common.HexToAddress(storedLog.Address),
			Topics:      topics,
			Data:        append([]byte(nil), storedLog.Data...),
			BlockNumber: stored.BlockNumber,
			TxHash:      hash,
			TxIndex:     uint(stored.TransactionIndex),
			BlockHash:   blockHash,
			Index:       uint(storedLog.Index),
		})
	}

	bloom := ethtypes.Bloom{}
	bloom.SetBytes(stored.LogsBloom)
	effectiveGasPrice := new(big.Int).SetUint64(stored.EffectiveGasPrice)

	var contractAddress *common.Address
	if stored.ContractAddress != "" {
		address := common.HexToAddress(stored.ContractAddress)
		contractAddress = &address
	}
	var to *common.Address
	if stored.To != "" {
		address := common.HexToAddress(stored.To)
		to = &address
	}

	return map[string]any{
		"blockHash":         blockHash,
		"blockNumber":       hexutil.Uint64(stored.BlockNumber),
		"contractAddress":   contractAddress,
		"cumulativeGasUsed": hexutil.Uint64(stored.CumulativeGasUsed),
		"effectiveGasPrice": (*hexutil.Big)(effectiveGasPrice),
		"from":              common.HexToAddress(stored.From),
		"gasUsed":           hexutil.Uint64(stored.GasUsed),
		"logs":              logs,
		"logsBloom":         bloom,
		"status":            hexutil.Uint64(stored.Status),
		"to":                to,
		"transactionHash":   hash,
		"transactionIndex":  hexutil.Uint64(stored.TransactionIndex),
		"type":              hexutil.Uint64(stored.TxType),
	}
}
