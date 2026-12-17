package rpc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/export"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

type txAPI struct {
	backend Backend
	// TODO: Refactor the interfaces so that the rpc doesnt need to chose between short term vs long term storage.
	// it should be abstracted away from here.
	// history serves the transactions and receipts store does not hold. It is nil when the node has none.
	history archive.ArchivalReader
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

// GetTransactionReceipt returns the finalized Ethereum receipt for hash, from the node's own stores or, when
// they hold no receipt for it, from history.
func (api *txAPI) GetTransactionReceipt(ctx context.Context, hash common.Hash) (map[string]any, error) {
	stored, err := lookupReceipt(ctx, api.backend, hash)
	if err != nil {
		return nil, err
	}
	if stored == nil {
		return api.historyReceipt(ctx, hash)
	}
	block, err := finalizedHeader(ctx, api.backend, stored)
	if err != nil || block == nil {
		return nil, err
	}
	return encodeReceipt(hash, stored, block.Hash()), nil
}

// historyReceipt returns hash's receipt from history, or nil when the node has no history, history holds no
// such transaction, or holds it in a block above the committed head. It returns the request's error once the
// request has ended.
func (api *txAPI) historyReceipt(ctx context.Context, hash common.Hash) (map[string]any, error) {
	if api.history == nil {
		return nil, nil
	}
	tx, err := api.history.ReceiptByHash(ctx, hash)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		// A read cut short by the request can fail with a connection error rather than the request's own.
		return nil, ctx.Err()
	case errors.Is(err, archive.ErrNotFound):
		return nil, nil
	default:
		return nil, fmt.Errorf("read transaction receipt from history: %w", err)
	}
	if tx.Receipt.BlockNumber.Uint64() > uint64(committedHead(ctx, api.backend)) {
		// A restarted node executes again blocks history already holds.
		return nil, nil
	}
	return encodeReceipt(hash, evmonly.ArchivedReceipt(tx), tx.Receipt.BlockHash), nil
}

// GetTransactionByHash returns hash's transaction as committed in a finalized
// block, from the node's own stores or, when they hold no receipt for it, from
// history. It returns nil when neither holds it or its block is not yet
// finalized. This server tracks no local mempool, so unlike a full Ethereum
// node it never returns a pending result.
func (api *txAPI) GetTransactionByHash(ctx context.Context, hash common.Hash) (*export.RPCTransaction, error) {
	stored, err := lookupReceipt(ctx, api.backend, hash)
	if err != nil {
		return nil, err
	}
	if stored == nil {
		return api.historyTransactionByHash(ctx, hash)
	}
	block, err := finalizedBlock(ctx, api.backend, stored)
	if err != nil || block == nil {
		return nil, err
	}
	raw, err := receiptBlockTx(stored, block)
	if err != nil {
		return nil, err
	}
	ethtx, err := decodeBlockTx(raw, block.Height, int(stored.TransactionIndex))
	if err != nil {
		return nil, err
	}
	chainConfig := api.backend.EvmChainConfig()
	baseFee := block.BaseFee.ToBig()
	if block.GasLimit == 0 {
		baseFee, err = blockBaseFee(ctx, api.backend, abevm.EvmHeight(stored.BlockNumber))
		if err != nil {
			return nil, err
		}
	}
	result := export.NewRPCTransaction(ethtx, block.Hash(), stored.BlockNumber, block.Timestamp.Unix(),
		uint64(stored.TransactionIndex), baseFee, chainConfig)
	replaceFrom(result, stored)
	return result, nil
}

// historyTransactionByHash returns hash's transaction from history in RPC form, or nil when
// historyTransaction finds none.
func (api *txAPI) historyTransactionByHash(ctx context.Context, hash common.Hash) (*export.RPCTransaction, error) {
	tx, err := api.historyTransaction(ctx, hash)
	if err != nil || tx == nil {
		return nil, err
	}
	result := export.NewRPCTransaction(tx.Tx, tx.BlockHash, uint64(tx.BlockNumber), tx.BlockUnixNano.Unix(), uint64(tx.Index),
		tx.BaseFee, api.backend.EvmChainConfig())
	if result.From == (common.Address{}) {
		result.From = tx.Sender
	}
	return result, nil
}

// historyRawTransactionByHash returns the binary encoding of hash's transaction from history, or no
// bytes when historyTransaction finds none.
func (api *txAPI) historyRawTransactionByHash(ctx context.Context, hash common.Hash) (hexutil.Bytes, error) {
	tx, err := api.historyTransaction(ctx, hash)
	if err != nil || tx == nil {
		return nil, err
	}
	raw, err := tx.Tx.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("encode transaction %s from history: %w", hash, err)
	}
	return raw, nil
}

// historyTransaction returns hash's transaction from history, or nil when the node has no history,
// history holds no such transaction, or holds it in a block above the committed head. It returns the
// request's error once the request has ended.
func (api *txAPI) historyTransaction(ctx context.Context, hash common.Hash) (*archive.Transaction, error) {
	if api.history == nil {
		return nil, nil
	}
	tx, err := api.history.TransactionByHash(ctx, hash)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		// A read cut short by the request can fail with a connection error rather than the request's own.
		return nil, ctx.Err()
	case errors.Is(err, archive.ErrNotFound):
		return nil, nil
	default:
		return nil, fmt.Errorf("read transaction from history: %w", err)
	}
	if tx.BlockNumber > committedHead(ctx, api.backend) {
		// A restarted node executes again blocks history already holds.
		return nil, nil
	}
	return tx, nil
}

// GetRawTransactionByHash returns the binary encoding of hash's transaction as committed in a
// finalized block, from the node's own stores or, when they hold no receipt for it, from history.
// It returns no bytes, encoded as "0x", when neither holds it or its block is not yet finalized.
func (api *txAPI) GetRawTransactionByHash(ctx context.Context, hash common.Hash) (hexutil.Bytes, error) {
	stored, err := lookupReceipt(ctx, api.backend, hash)
	if err != nil {
		return nil, err
	}
	if stored == nil {
		return api.historyRawTransactionByHash(ctx, hash)
	}
	block, err := finalizedBlock(ctx, api.backend, stored)
	if err != nil || block == nil {
		return nil, err
	}
	raw, err := receiptBlockTx(stored, block)
	if err != nil {
		return nil, err
	}
	return hexutil.Bytes(raw), nil
}

// GetVMError returns the EVM error hash's transaction failed with, or "" when it
// succeeded. It returns an error when hash has no finalized receipt.
func (api *txAPI) GetVMError(ctx context.Context, hash common.Hash) (string, error) {
	stored, _, err := lookupFinalized(ctx, api.backend, hash, loadBackendHeader)
	if err != nil {
		return "", err
	}
	if stored == nil {
		return "", rpcerr.ResourceNotFound(receiptdb.ErrNotFound)
	}
	return stored.VmError, nil
}

// GetTransactionErrorByHash returns the EVM error hash's transaction failed with,
// or "" when it succeeded or has no finalized receipt.
func (api *txAPI) GetTransactionErrorByHash(ctx context.Context, hash common.Hash) (string, error) {
	stored, _, err := lookupFinalized(ctx, api.backend, hash, loadBackendHeader)
	if err != nil || stored == nil {
		return "", err
	}
	return stored.VmError, nil
}

// lookupFinalized resolves hash's stored receipt and finalized block. It
// returns a nil receipt with a nil error when hash is unknown or its block is
// not yet finalized.
func lookupFinalized[T any](ctx context.Context, backend Backend, hash common.Hash, load func(context.Context, Backend, utils.Option[abevm.EvmHeight]) (*T, error)) (*evmtypes.Receipt, *T, error) {
	stored, err := lookupReceipt(ctx, backend, hash)
	if err != nil || stored == nil {
		return nil, nil, err
	}
	block, err := loadFinalized(ctx, backend, stored, load)
	if err != nil || block == nil {
		return nil, nil, err
	}
	return stored, block, nil
}

// lookupReceipt returns hash's stored receipt, or nil when the store holds none.
func lookupReceipt(ctx context.Context, backend Backend, hash common.Hash) (*evmtypes.Receipt, error) {
	stored, err := backend.GetReceipt(ctx, hash)
	if errors.Is(err, receiptdb.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read transaction receipt: %w", err)
	}
	if stored == nil {
		return nil, errors.New("receipt store returned a nil receipt")
	}
	return stored, nil
}

// finalizedBlock returns the block of stored's transaction, or nil when that block is not yet finalized.
// It returns a resource unavailable error when that block is pruned.
func finalizedBlock(ctx context.Context, backend Backend, stored *evmtypes.Receipt) (*abevm.EvmBlock, error) {
	return loadFinalized(ctx, backend, stored, loadBackendBlock)
}

func finalizedHeader(ctx context.Context, backend Backend, stored *evmtypes.Receipt) (*abevm.EvmBlockHeader, error) {
	return loadFinalized(ctx, backend, stored, loadBackendHeader)
}

func loadFinalized[T any](ctx context.Context, backend Backend, stored *evmtypes.Receipt, load func(context.Context, Backend, utils.Option[abevm.EvmHeight]) (*T, error)) (*T, error) {
	if stored.BlockNumber > math.MaxInt64 {
		return nil, fmt.Errorf("receipt block number %d exceeds int64", stored.BlockNumber)
	}
	height := abevm.EvmHeight(stored.BlockNumber)
	block, err := load(ctx, backend, utils.Some(height))
	if errors.Is(err, errBlockAboveHead) {
		return nil, nil
	}
	if errors.Is(err, abevm.ErrPruned) {
		// Returned unwrapped so the client receives its resource unavailable code.
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("read receipt block %d: %w", stored.BlockNumber, err)
	}
	if block == nil {
		return nil, nil
	}
	return block, nil
}

// receiptBlockTx returns the raw transaction at stored's index in block.
func receiptBlockTx(stored *evmtypes.Receipt, block *abevm.EvmBlock) (abevm.RawTx, error) {
	if int(stored.TransactionIndex) >= len(block.Txs) {
		return nil, fmt.Errorf("receipt transaction index %d exceeds block %d transaction count %d",
			stored.TransactionIndex, stored.BlockNumber, len(block.Txs))
	}
	return block.Txs[stored.TransactionIndex], nil
}

// replaceFrom patches a decoded transaction's From field from its stored
// receipt when the tx's own signature did not resolve a sender, an edge case
// for some legacy transaction shapes.
func replaceFrom(tx *export.RPCTransaction, stored *evmtypes.Receipt) {
	if tx.From == (common.Address{}) {
		tx.From = common.HexToAddress(stored.From)
	}
}

// decodeBlockTx decodes the raw transaction bytes stored at index in block
// blockNumber, identifying the failing position in the returned error.
func decodeBlockTx(raw abevm.RawTx, blockNumber abevm.EvmHeight, index int) (*ethtypes.Transaction, error) {
	if blockNumber > math.MaxInt64 {
		return nil, fmt.Errorf("block height %d exceeds int64 range", blockNumber)
	}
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
