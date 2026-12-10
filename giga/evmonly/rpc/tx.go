package rpc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/export"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

type txAPI struct {
	backend Backend
	store   receiptdb.GigaReceiptStore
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
	height, latest, err := stateHeight(ctx, api.backend, api.store, block)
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
	stored, err := api.lookupReceipt(ctx, hash)
	if err != nil {
		return nil, err
	}
	if stored == nil {
		return api.historyReceipt(ctx, hash)
	}
	block, err := api.finalizedBlock(ctx, stored)
	if err != nil || block == nil {
		return nil, err
	}
	return encodeReceipt(hash, stored, block.Hash), nil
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
	if tx.Receipt.BlockNumber.Uint64() > utils.Clamp[uint64](committedHead(ctx, api.backend)) {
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
	stored, err := api.lookupReceipt(ctx, hash)
	if err != nil {
		return nil, err
	}
	if stored == nil {
		return api.historyTransactionByHash(ctx, hash)
	}
	block, err := api.finalizedBlock(ctx, stored)
	if err != nil || block == nil {
		return nil, err
	}
	raw, err := receiptBlockTx(stored, block)
	if err != nil {
		return nil, err
	}
	ethtx, err := decodeBlockTx(raw, utils.Clamp[int64](block.Height), int(stored.TransactionIndex))
	if err != nil {
		return nil, err
	}
	chainConfig := api.backend.EvmChainConfig()
	blockUnix, ok := utils.SafeCast[uint64](block.Time.Unix())
	if !ok {
		return nil, fmt.Errorf("block %d time is negative: %s", stored.BlockNumber, block.Time)
	}
	baseFee, err := blockBaseFee(ctx, api.backend, api.store, int64(stored.BlockNumber)) //nolint:gosec // G115: finalizedBlock rejects block numbers above MaxInt64.
	if err != nil {
		return nil, err
	}
	result := export.NewRPCTransaction(ethtx, block.Hash, stored.BlockNumber, blockUnix,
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
	result := export.NewRPCTransaction(tx.Tx, tx.BlockHash, tx.BlockNumber, tx.BlockUnixNano/uint64(time.Second), uint64(tx.Index),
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
	if tx.BlockNumber > utils.Clamp[uint64](committedHead(ctx, api.backend)) {
		// A restarted node executes again blocks history already holds.
		return nil, nil
	}
	return tx, nil
}

// GetRawTransactionByHash returns the binary encoding of hash's transaction as committed in a
// finalized block, from the node's own stores or, when they hold no receipt for it, from history.
// It returns no bytes, encoded as "0x", when neither holds it or its block is not yet finalized.
func (api *txAPI) GetRawTransactionByHash(ctx context.Context, hash common.Hash) (hexutil.Bytes, error) {
	stored, err := api.lookupReceipt(ctx, hash)
	if err != nil {
		return nil, err
	}
	if stored == nil {
		return api.historyRawTransactionByHash(ctx, hash)
	}
	block, err := api.finalizedBlock(ctx, stored)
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
	stored, _, err := api.lookupFinalizedTx(ctx, hash)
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
	stored, _, err := api.lookupFinalizedTx(ctx, hash)
	if err != nil || stored == nil {
		return "", err
	}
	return stored.VmError, nil
}

// lookupFinalizedTx resolves hash's stored receipt and finalized block. It
// returns a nil receipt with a nil error when hash is unknown or its block is
// not yet finalized.
func (api *txAPI) lookupFinalizedTx(ctx context.Context, hash common.Hash) (*evmtypes.Receipt, *abevm.EvmBlock, error) {
	stored, err := api.lookupReceipt(ctx, hash)
	if err != nil || stored == nil {
		return nil, nil, err
	}
	block, err := api.finalizedBlock(ctx, stored)
	if err != nil || block == nil {
		return nil, nil, err
	}
	return stored, block, nil
}

// lookupReceipt returns hash's stored receipt, or nil when the store holds none.
func (api *txAPI) lookupReceipt(ctx context.Context, hash common.Hash) (*evmtypes.Receipt, error) {
	stored, err := api.store.GetReceipt(receiptContext(ctx), hash)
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
func (api *txAPI) finalizedBlock(ctx context.Context, stored *evmtypes.Receipt) (*abevm.EvmBlock, error) {
	if stored.BlockNumber > math.MaxInt64 {
		return nil, fmt.Errorf("receipt block number %d exceeds int64", stored.BlockNumber)
	}
	height := int64(stored.BlockNumber)
	block, err := loadBackendBlock(ctx, api.backend, utils.Some(height))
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

func receiptContext(ctx context.Context) sdk.Context {
	return sdk.Context{}.WithContext(ctx)
}
