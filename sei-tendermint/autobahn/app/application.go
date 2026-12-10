package app

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// Application executes EVM transactions for Autobahn and serves read-only
// EVM calls and execution parameters.
type Application interface {
	// Application state and initialization.
	Info() *ResponseInfo
	EpochRegistry() (*atypes.EpochRegistry, error)
	LastBlockHeight() atypes.RoadHeight
	// EvmBlockNumber returns the receipt-indexed EVM block head and its updates.
	EvmBlockNumber() utils.AtomicRecv[abevm.EvmHeight]
	// EvmBlockTxHashes returns receipt-backed transaction hashes in execution order, or None for a future height.
	EvmBlockTxHashes(height abevm.EvmHeight) (utils.Option[[]common.Hash], error)
	InitChain(InitConfig) error

	// Transaction admission and block execution.
	// CheckTx returns admission metadata or an error rejecting the transaction.
	CheckTx(abevm.EvmTx) (CheckTxResp, error)
	EvmBalance(common.Address) uint256.Int
	EvmNonce(common.Address) uint64
	// EvmCommittedNonce returns addr's nonce in the last committed EVM state without waiting for a
	// commit in flight, so it can trail EvmNonce by the most recently finalized block.
	EvmCommittedNonce(common.Address) uint64
	// FinalizeBlock executes the block at req.Height. It may be called before the call for the
	// previous block returns; it then waits for it, and ctx cancels only that wait.
	FinalizeBlock(context.Context, FinalizeBlockReq) (FinalizeBlockResp, error)
	// AwaitCommits waits for finalized blocks to reach the store and returns any commit failure.
	AwaitCommits() error

	// EvmCode returns the contract code at address in the current EVM state.
	EvmCode(address common.Address) []byte
	// EvmStorage returns the value at key in address's current EVM storage.
	EvmStorage(address common.Address, key common.Hash) common.Hash
	// EvmBalanceAt returns address's balance in the committed EVM state after height.
	EvmBalanceAt(address common.Address, height abevm.EvmHeight) (uint256.Int, error)
	// EvmCodeAt returns the contract code at address in the committed EVM state after height.
	EvmCodeAt(address common.Address, height abevm.EvmHeight) ([]byte, error)
	// EvmNonceAt returns address's nonce in the committed EVM state after height.
	EvmNonceAt(address common.Address, height abevm.EvmHeight) (uint64, error)
	// EvmStorageAt returns the value at key in address's committed EVM storage after height.
	EvmStorageAt(address common.Address, key common.Hash, height abevm.EvmHeight) (common.Hash, error)

	// EvmCall executes msg as a read-only call against the current EVM state,
	// with overrides applied.
	EvmCall(ctx context.Context, msg *core.Message, overrides abevm.CallOverrides) (*core.ExecutionResult, error)
	// EvmEstimateGas returns the lowest gas limit at or below gasCap that lets
	// msg succeed with overrides applied, and any revert data.
	EvmEstimateGas(ctx context.Context, msg *core.Message, gasCap uint64, overrides abevm.CallOverrides) (uint64, []byte, error)
	// EvmCallAt executes msg as a read-only call against the committed EVM
	// state after block, in the context that block executed at, with
	// overrides applied.
	EvmCallAt(ctx context.Context, msg *core.Message, block abevm.BlockRef, overrides abevm.CallOverrides) (*core.ExecutionResult, error)
	// EvmEstimateGasAt returns the lowest gas limit at or below gasCap that
	// lets msg succeed against the committed EVM state after block,
	// with overrides applied, and any revert data.
	EvmEstimateGasAt(ctx context.Context, msg *core.Message, gasCap uint64, block abevm.BlockRef, overrides abevm.CallOverrides) (uint64, []byte, error)
	// EvmEstimateGasAfterCalls returns what EvmEstimateGas returns for msg with overrides and
	// then calls applied to the current EVM state first, in order.
	EvmEstimateGasAfterCalls(ctx context.Context, calls []*core.Message, msg *core.Message, gasCap uint64, overrides abevm.CallOverrides) (uint64, []byte, error)
	// EvmEstimateGasAfterCallsAt returns what EvmEstimateGasAt returns for msg with overrides and
	// then calls applied to the committed EVM state after block first, in order.
	EvmEstimateGasAfterCallsAt(ctx context.Context, calls []*core.Message, msg *core.Message, gasCap uint64, block abevm.BlockRef, overrides abevm.CallOverrides) (uint64, []byte, error)
	// EvmCreateAccessList returns the access list msg touches against the current EVM state, and
	// the result of executing msg with that list.
	EvmCreateAccessList(ctx context.Context, msg *core.Message) (ethtypes.AccessList, *core.ExecutionResult, error)
	// EvmCreateAccessListAt returns the access list msg touches against the committed EVM state
	// after block, in the context that block executed at, and the result of executing
	// msg with that list.
	EvmCreateAccessListAt(ctx context.Context, msg *core.Message, block abevm.BlockRef) (ethtypes.AccessList, *core.ExecutionResult, error)
	// EvmChainID returns the EVM chain ID transactions are signed for.
	EvmChainID() abevm.ChainID
	// EvmChainConfig returns the EVM chain configuration transactions execute
	// against.
	EvmChainConfig() *params.ChainConfig
	// EvmBaseFee returns the base fee the most recently committed block ran at.
	EvmBaseFee() *big.Int
	// EvmNextBaseFee returns the base fee the block after the most recently committed one runs at.
	EvmNextBaseFee() *big.Int
	// EvmGasLimit returns the gas limit of the most recently committed block.
	EvmGasLimit() uint64
	// EvmMinGasPrice returns the minimum effective gas price a transaction is
	// admitted at.
	EvmMinGasPrice() *big.Int
	// EvmBlockContext returns the block context block executed at, with BLOCKHASH reading earlier
	// blocks' hashes from state, the state before block or any state within it. A nil state
	// answers only the parent's hash.
	EvmBlockContext(block abevm.BlockRef, state vm.StateDB) (vm.BlockContext, error)
	// EvmStateAt returns the committed EVM state after height, or the latest
	// committed state when height is None, held until the returned handle is closed.
	EvmStateAt(ctx context.Context, height utils.Option[abevm.EvmHeight]) (*abevm.StateHandle, error)
	// EvmStateBeforeTx returns the EVM state the transaction at index len(txs)
	// of block executed against, held until the returned handle is closed.
	EvmStateBeforeTx(ctx context.Context, block abevm.BlockRef, txs []abevm.RawTx) (*abevm.StateHandle, error)
}
