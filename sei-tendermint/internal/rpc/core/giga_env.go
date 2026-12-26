package core

import (
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// GigaEnvironment provides RPC services for Autobahn and the EVM-only application.
type GigaEnvironment struct {
	*abevm.Proxy
	*bootstrap.ChainReader
	// HistoricalHead observes the newest block the historical state DB serves, or is None when this node runs none.
	HistoricalHead utils.Option[utils.AtomicRecv[uint64]]
	Router         *p2p.GigaRouterCommon
	GenDoc         *types.GenesisDoc
}

// BlockByNumber returns the finalized block at height with its base fee, using the latest servable height when
// omitted. A block not yet servable returns None; non-positive and pruned heights return abevm.ErrPruned.
func (env *GigaEnvironment) BlockByNumber(
	ctx context.Context,
	height utils.Option[int64],
) (utils.Option[*abevm.EvmBlock], error) {
	found, err := env.ChainReader.BlockByNumber(ctx, height)
	if err != nil {
		return utils.None[*abevm.EvmBlock](), fmt.Errorf("read the block: %w", err)
	}
	return env.withBaseFee(ctx, found)
}

// BlockByHash returns the finalized block with hash with its base fee, or None when no servable block has it.
func (env *GigaEnvironment) BlockByHash(ctx context.Context, hash common.Hash) (utils.Option[*abevm.EvmBlock], error) {
	found, err := env.ChainReader.BlockByHash(ctx, hash)
	if err != nil {
		return utils.None[*abevm.EvmBlock](), fmt.Errorf("read block %s: %w", hash, err)
	}
	return env.withBaseFee(ctx, found)
}

// EvmWaitForBlock waits until BlockByNumber() serves the block at height and returns it. A negative height fails
// with abevm.ErrPruned.
func (env *GigaEnvironment) EvmWaitForBlock(ctx context.Context, height int64) (*abevm.EvmBlock, error) {
	if height < 0 {
		return nil, abevm.ErrPruned
	}
	// A block becomes servable once the receipt store and the store holding its base fee have both reached it.
	watches := []utils.AtomicUpdate{env.ReceiptHead()}
	if historical, ok := env.HistoricalHead.Get(); ok {
		watches = append(watches, historical)
	}
	var found utils.Option[*abevm.EvmBlock]
	var err error
	waitErr := utils.WaitAny(ctx, func() bool {
		found, err = env.BlockByNumber(ctx, utils.Some(height))
		return err != nil || found.IsPresent()
	}, watches...)
	if waitErr != nil {
		return nil, fmt.Errorf("wait for block %d: %w", height, waitErr)
	}
	if err != nil {
		return nil, fmt.Errorf("wait for block %d: %w", height, err)
	}
	return found.OrPanic("WaitAny() returns nil only once the block is found"), nil
}

// InsertTx admits input into this validator's mempool, or on a full node forwards
// it to the lane that the node picks for its sender, and returns the transaction hash.
func (env *GigaEnvironment) InsertTx(ctx context.Context, input abevm.RawTx) (common.Hash, error) {
	return env.Router.InsertTx(ctx, input)
}

// EvmTransactionCount returns the committed EVM nonce for address.
func (env *GigaEnvironment) EvmTransactionCount(address common.Address) uint64 {
	return env.EvmNonce(address)
}

// EvmPendingNonce returns the next nonce of address from this validator's mempool,
// or on a full node from the lane that the node picks for address.
func (env *GigaEnvironment) EvmPendingNonce(ctx context.Context, address common.Address) (uint64, error) {
	return env.Router.EvmPendingNonce(ctx, address)
}

// HighestFinalizedBlock returns the highest block this node holds a CommitQC for.
func (env *GigaEnvironment) HighestFinalizedBlock() int64 { return env.Router.HighestFinalizedBlock() }

// Epoch returns the epoch this node is processing blocks in.
func (env *GigaEnvironment) Epoch() *atypes.Epoch { return env.Router.Epoch() }

// PeerCount returns the number of remote nodes this node holds a Giga connection with.
func (env *GigaEnvironment) PeerCount() int { return env.Router.PeerCount() }

// GenesisInitialHeight returns the height of the chain's first block.
func (env *GigaEnvironment) GenesisInitialHeight() int64 { return env.GenDoc.InitialHeight }

// withBaseFee returns found with its base fee set. A block whose base fee lies above the head of the store holding
// it is not yet servable and returns None.
func (env *GigaEnvironment) withBaseFee(
	ctx context.Context,
	found utils.Option[*abevm.EvmBlock],
) (utils.Option[*abevm.EvmBlock], error) {
	block, ok := found.Get()
	if !ok || block.BaseFee != nil {
		return found, nil
	}
	baseFee, err := env.EvmBaseFeeAt(ctx, uint64(block.Height))
	if err != nil {
		return utils.None[*abevm.EvmBlock](), fmt.Errorf("read the base fee of block %d: %w", block.Height, err)
	}
	switch baseFee.Status {
	case abevm.BlockFound:
		block.BaseFee = baseFee.Fee
		return found, nil
	case abevm.BlockAboveHead:
		return utils.None[*abevm.EvmBlock](), nil
	case abevm.BlockPruned:
		return utils.None[*abevm.EvmBlock](), &abevm.PrunedError{Height: utils.Clamp[int64](block.Height)}
	case abevm.DataTypeNotStored:
		return utils.None[*abevm.EvmBlock](), fmt.Errorf("this node does not store the base fee of block %d",
			block.Height)
	default:
		return utils.None[*abevm.EvmBlock](), fmt.Errorf("unknown base fee status %d for block %d",
			baseFee.Status, block.Height)
	}
}
