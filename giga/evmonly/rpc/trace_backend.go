package rpc

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/tracersutils"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/export"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/holiman/uint256"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

var (
	errTraceBlockNotIndexed = errors.New("block receipts are not indexed yet")
	errTraceBlockPruned     = errors.New("block receipts are pruned")
	errTraceTxIndex         = errors.New("transaction index out of range")
)

var _ tracers.Backend = (*traceBackend)(nil)

// traceBackend serves go-ethereum's tracer API from the EVM-only node: finalized blocks holding the
// transactions that executed, and the state a transaction executed against. A transaction the block
// rejected before it ran changed nothing, so leaving it out keeps every replay faithful.
type traceBackend struct {
	blocks blockAPI
	// headersOnly serves blocks without their transactions, names the latest committed block by a
	// current-state tag, and serves the committed state after a block, for tracing calls, which read
	// only a block's header and state.
	headersOnly bool
}

func newTraceBackend(backend Backend) *traceBackend {
	return &traceBackend{blocks: blockAPI{backend: backend}}
}

// forCalls returns a copy of b that serves blocks for tracing calls.
func (b *traceBackend) forCalls() *traceBackend {
	calls := *b
	calls.headersOnly = true
	return &calls
}

func (b *traceBackend) HeaderByHash(ctx context.Context, hash common.Hash) (*ethtypes.Header, error) {
	found, err := b.blocks.backend.HeaderByHash(ctx, hash)
	ref, ok := found.Get()
	if err != nil || !ok {
		return nil, translateBlockError(err, utils.None[abevm.EvmHeight]())
	}
	return b.traceHeader(ctx, ref)
}

func (b *traceBackend) HeaderByNumber(ctx context.Context, number ethrpc.BlockNumber) (*ethtypes.Header, error) {
	if number >= 0 && abevm.EvmHeight(number) < firstBlockHeight(b.blocks.backend) {
		return preChainBlock(abevm.EvmHeight(number)).Header(), nil
	}
	height, err := b.traceHeight(ctx, number)
	if err != nil {
		return nil, err
	}
	found, err := b.blocks.fetchHeader(ctx, utils.Some(height))
	ref, ok := found.Get()
	if err != nil || !ok {
		return nil, err
	}
	return b.traceHeader(ctx, ref)
}

// CurrentHeader returns the header of the latest block BlockByNumber serves, or nil when there is none.
func (b *traceBackend) CurrentHeader() *ethtypes.Header {
	header, _ := b.HeaderByNumber(context.Background(), ethrpc.LatestBlockNumber)
	return header
}

// BlockByHash returns the block with hash, or nil when hash is unknown.
func (b *traceBackend) BlockByHash(ctx context.Context, hash common.Hash) (*ethtypes.Block, error) {
	block, _, err := b.BlockWithTraceMetadataByHash(ctx, hash)
	return block, err
}

// BlockByNumber returns the block at number, or nil when there is none.
func (b *traceBackend) BlockByNumber(ctx context.Context, number ethrpc.BlockNumber) (*ethtypes.Block, error) {
	block, _, err := b.BlockWithTraceMetadataByNumber(ctx, number)
	return block, err
}

// BlockWithTraceMetadataByHash returns the block with hash, or nil when hash is unknown.
func (b *traceBackend) BlockWithTraceMetadataByHash(ctx context.Context, hash common.Hash) (*ethtypes.Block, []tracersutils.TraceBlockMetadata, error) {
	if b.headersOnly {
		found, err := b.blocks.backend.HeaderByHash(ctx, hash)
		ref, ok := found.Get()
		if err != nil || !ok {
			return nil, nil, translateBlockError(err, utils.None[abevm.EvmHeight]())
		}
		eth, err := b.ethBlockFromHeader(ctx, ref, nil)
		return eth, nil, err
	}
	found, err := b.blocks.backend.BlockByHash(ctx, hash)
	block, ok := found.Get()
	if err != nil || !ok {
		return nil, nil, translateBlockError(err, utils.None[abevm.EvmHeight]())
	}
	eth, err := b.ethBlock(ctx, block)
	return eth, nil, err
}

// BlockWithTraceMetadataByNumber returns the block at number, or nil when there is none. Head tags
// name the latest block whose receipts are indexed, or for calls the latest committed block;
// earliest names the earliest block the receipt store retains, and a height below the chain's
// first block a block holding only its number.
func (b *traceBackend) BlockWithTraceMetadataByNumber(ctx context.Context, number ethrpc.BlockNumber) (*ethtypes.Block, []tracersutils.TraceBlockMetadata, error) {
	if number >= 0 && abevm.EvmHeight(number) < firstBlockHeight(b.blocks.backend) {
		// The tracer reads the block before the first as the first block's parent; debugAPI
		// resolves a request's 0x0 before it gets here.
		return preChainBlock(abevm.EvmHeight(number)), nil, nil
	}
	height, err := b.traceHeight(ctx, number)
	if err != nil {
		return nil, nil, err
	}
	if b.headersOnly {
		found, err := b.blocks.fetchHeader(ctx, utils.Some(height))
		ref, ok := found.Get()
		if err != nil || !ok {
			return nil, nil, err
		}
		eth, err := b.ethBlockFromHeader(ctx, ref, nil)
		return eth, nil, err
	}
	found, err := b.blocks.fetchBlock(ctx, utils.Some(height))
	block, ok := found.Get()
	if err != nil || !ok {
		return nil, nil, err
	}
	eth, err := b.ethBlock(ctx, block)
	return eth, nil, err
}

// traceHeight returns the height number names for a trace.
func (b *traceBackend) traceHeight(ctx context.Context, number ethrpc.BlockNumber) (abevm.EvmHeight, error) {
	kind, err := classifyBlockNumber(number)
	if err != nil {
		return 0, err
	}
	switch kind {
	case headBlock:
		if b.headersOnly {
			return committedHead(ctx, b.blocks.backend), nil
		}
		_, latest := indexedRange(ctx, b.blocks.backend)
		return latest, nil
	case earliestBlock:
		return earliestRetainedHeight(b.blocks.backend), nil
	}
	return abevm.EvmHeight(number), nil //nolint:gosec // classifyBlockNumber resolved a positive height.
}

// preChainBlock returns block height below the chain's first block, which no store holds: it carries
// only its number and the zero hash the first block names as its parent, which is all a trace reads
// from a parent block.
func preChainBlock(height abevm.EvmHeight) *ethtypes.Block {
	block := ethtypes.NewBlockWithHeader(&ethtypes.Header{Number: new(big.Int).SetUint64(uint64(height)), Difficulty: new(big.Int), BaseFee: new(big.Int)})
	block.OverwriteHash(common.Hash{})
	return block
}

// ethBlock returns the block that go-ethereum's tracer reads.
func (b *traceBackend) ethBlock(ctx context.Context, block *abevm.EvmBlock) (*ethtypes.Block, error) {
	height := block.Height
	earliest, latest := indexedRange(ctx, b.blocks.backend)
	if height > latest {
		return nil, rpcerr.ResourceUnavailable(fmt.Errorf("%w: block %d", errTraceBlockNotIndexed, height))
	}
	if height < earliest {
		return nil, prunedError(errTraceBlockPruned, height, earliest)
	}
	txs := make([]*ethtypes.Transaction, len(block.Txs))
	for i, raw := range block.Txs {
		tx, err := decodeBlockTx(raw, block.Height, i)
		if err != nil {
			return nil, err
		}
		txs[i] = tx
	}
	return b.ethBlockFromHeader(ctx, block.EvmBlockHeader, txs)
}

func (b *traceBackend) traceHeader(ctx context.Context, ref abevm.EvmBlockHeader) (*ethtypes.Header, error) {
	header, err := b.blocks.executionBlockHeader(ctx, ref)
	if err != nil {
		return nil, err
	}
	return &ethtypes.Header{
		ParentHash: header.ParentHash,
		UncleHash:  ethtypes.EmptyUncleHash,
		Number:     new(big.Int).SetUint64(uint64(header.Height)),
		GasLimit:   header.GasLimit,
		GasUsed:    header.GasUsed,
		Bloom:      header.LogsBloom,
		TxHash:     header.TxRoot,
		Time:       header.Timestamp.Unix(),
		Difficulty: new(big.Int),
		BaseFee:    header.BaseFee.ToBig(),
		MixDigest:  header.PrevRandao(),
		// tracedBlockRef reads the block's nanosecond timestamp from Nonce.
		Nonce: ethtypes.EncodeNonce(ref.Timestamp.UnixNano()),
	}, nil
}

func (b *traceBackend) ethBlockFromHeader(ctx context.Context, ref abevm.EvmBlockHeader, txs []*ethtypes.Transaction) (*ethtypes.Block, error) {
	header, err := b.traceHeader(ctx, ref)
	if err != nil {
		return nil, err
	}
	eth := ethtypes.NewBlockWithHeader(header).WithBody(ethtypes.Body{Transactions: txs})
	eth.OverwriteHash(ref.Hash())
	return eth, nil
}

// tracedBlockRef returns the execution context of block, a block ethBlock served.
func tracedBlockRef(block *ethtypes.Block) abevm.EvmBlockHeader {
	header := block.Header()
	return abevm.EvmBlockHeader{
		Height:     abevm.EvmHeight(header.Number.Uint64()),
		Timestamp:  abevm.EvmTimestamp(header.Nonce.Uint64()), //nolint:gosec // traceHeader writes a valid EVM timestamp.
		ParentHash: header.ParentHash,
		BaseFee:    *uint256.MustFromBig(header.BaseFee),
		GasLimit:   header.GasLimit,
		GasUsed:    header.GasUsed,
		LogsBloom:  header.Bloom,
		TxRoot:     header.TxHash,
	}
}

// GetTransaction locates a finalized transaction by its stored receipt. Its index is its position in
// the stored block.
func (b *traceBackend) GetTransaction(ctx context.Context, hash common.Hash) (bool, *ethtypes.Transaction, common.Hash, uint64, uint64, error) {
	stored, found, err := lookupFinalized(ctx, b.blocks.backend, hash, b.blocks.backend.BlockByNumber)
	block, ok := found.Get()
	if err != nil || !ok {
		return false, nil, common.Hash{}, 0, 0, err
	}
	tx, err := blockTx(block, int(stored.TransactionIndex))
	if err != nil {
		return false, nil, common.Hash{}, 0, 0, err
	}
	return true, tx, block.Hash(), stored.BlockNumber, uint64(stored.TransactionIndex), nil
}

// GetCanonicalTransaction returns the finalized transaction with hash, its block hash and number,
// and its index in the stored block.
func (b *traceBackend) GetCanonicalTransaction(hash common.Hash) (bool, *ethtypes.Transaction, common.Hash, uint64, uint64) {
	found, tx, blockHash, blockNumber, index, err := b.GetTransaction(context.Background(), hash)
	if err != nil || !found {
		return false, nil, common.Hash{}, 0, 0
	}
	return true, tx, blockHash, blockNumber, index
}

// TxIndexDone reports true, so an unknown transaction hash reads as not found.
func (b *traceBackend) TxIndexDone() bool {
	return true
}

// StateAtBlock returns the state a traced block's transactions run on, given that block's parent:
// the start of the block after it. For tracing calls it returns the committed state after block
// instead, or the latest committed state when ctx is marked by withLatestState.
func (b *traceBackend) StateAtBlock(ctx context.Context, block *ethtypes.Block, _ vm.SeiStateDB, _ bool, _ bool) (vm.SeiStateDB, tracers.StateReleaseFunc, error) {
	if b.headersOnly {
		return b.committedState(ctx, block)
	}
	return b.blockStartState(ctx, abevm.EvmHeight(block.NumberU64())+1)
}

// blockStartState returns the state the block at height starts from: the committed state after its
// parent with the block's start applied, the genesis alloc and begin blockers included, as the
// block executed against.
func (b *traceBackend) blockStartState(ctx context.Context, height abevm.EvmHeight) (vm.SeiStateDB, tracers.StateReleaseFunc, error) {
	block, err := b.blocks.executionBlockAt(ctx, height)
	if err != nil {
		return nil, nil, err
	}
	stateDB, release, err := b.blocks.backend.EvmStateBeforeTx(ctx, block, nil)
	if err != nil {
		return nil, nil, err
	}
	trackState(ctx, stateDB)
	return stateDB, release, nil
}

// committedState returns the committed state after block, or the latest committed state when ctx is
// marked by withLatestState.
func (b *traceBackend) committedState(ctx context.Context, block *ethtypes.Block) (vm.SeiStateDB, tracers.StateReleaseFunc, error) {
	height := utils.Some(abevm.EvmHeight(block.NumberU64()))
	if readsLatestState(ctx) {
		// The height a latest tag resolved to can be passed by the time the state is read, and a node
		// without state history holds only the newest state.
		height = utils.None[abevm.EvmHeight]()
	}
	stateDB, release, err := b.blocks.backend.EvmStateAt(ctx, height)
	trackState(ctx, stateDB)
	return stateDB, release, err
}

// StateAtTransaction returns the transaction at txIndex of block's stored transactions, and the
// block context and state it executed against. Index 0 of an empty block returns no transaction
// and the state the block started from.
func (b *traceBackend) StateAtTransaction(ctx context.Context, block *ethtypes.Block, txIndex int) (*ethtypes.Transaction, vm.BlockContext, vm.SeiStateDB, tracers.StateReleaseFunc, error) {
	found, err := b.blocks.fetchBlock(ctx, utils.Some(abevm.EvmHeight(block.NumberU64())))
	if err != nil {
		return nil, vm.BlockContext{}, nil, nil, err
	}
	stored, ok := found.Get()
	if !ok {
		return nil, vm.BlockContext{}, nil, nil, fmt.Errorf("block %d not found", block.NumberU64())
	}
	var tx *ethtypes.Transaction
	if txIndex != 0 || len(stored.Txs) != 0 {
		if tx, err = blockTx(stored, txIndex); err != nil {
			return nil, vm.BlockContext{}, nil, nil, err
		}
	}
	ref := tracedBlockRef(block)
	stateDB, release, err := b.blocks.backend.EvmStateBeforeTx(ctx, ref, stored.Txs[:txIndex])
	if err != nil {
		return nil, vm.BlockContext{}, nil, nil, err
	}
	blockCtx, err := b.blocks.backend.EvmBlockContext(ref, stateDB)
	if err != nil {
		release()
		return nil, vm.BlockContext{}, nil, nil, err
	}
	trackState(ctx, stateDB)
	return tx, blockCtx, stateDB, release, nil
}

// GetBlockContext returns the block context block executed at.
func (b *traceBackend) GetBlockContext(_ context.Context, block *ethtypes.Block, statedb vm.StateDB, _ export.ChainContextBackend) (vm.BlockContext, error) {
	return b.blocks.backend.EvmBlockContext(tracedBlockRef(block), statedb)
}

// RPCGasCap is the gas a traced call may use, the same as eth_call's.
func (b *traceBackend) RPCGasCap() uint64 {
	return callGasCap(b.blocks.backend.EvmChainConfig())
}

// ChainConfig returns the chain configuration blocks execute against.
func (b *traceBackend) ChainConfig() *params.ChainConfig {
	return b.blocks.backend.EvmChainConfig()
}

// ChainConfigAtHeight returns ChainConfig: the configuration never changes with height.
func (b *traceBackend) ChainConfigAtHeight(int64) *params.ChainConfig {
	return b.ChainConfig()
}

// GetCustomPrecompiles returns nil: the EVM-only chain registers no custom precompiles.
func (b *traceBackend) GetCustomPrecompiles(int64) map[common.Address]vm.CustomPrecompiledContract {
	return nil
}

// PrepareTx does nothing: a transaction needs no preparation beyond go-ethereum's own.
func (b *traceBackend) PrepareTx(vm.StateDB, *ethtypes.Transaction) error {
	return nil
}

// Engine returns nil; only tracer methods this node does not serve read it.
func (b *traceBackend) Engine() consensus.Engine {
	return nil
}

// ChainDb returns nil; only tracer methods this node does not serve read it.
func (b *traceBackend) ChainDb() ethdb.Database {
	return nil
}

// tracedStates holds every state served to one trace.
type tracedStates struct {
	states []vm.SeiStateDB
}

type tracedStatesKey struct{}

// withTracedStates returns ctx holding a new tracedStates, which StateAtBlock and StateAtTransaction
// add every state they serve under ctx to.
func withTracedStates(ctx context.Context) (context.Context, *tracedStates) {
	states := &tracedStates{}
	return context.WithValue(ctx, tracedStatesKey{}, states), states
}

// trackState adds stateDB to the tracedStates ctx holds, if any.
func trackState(ctx context.Context, stateDB vm.SeiStateDB) {
	if states, ok := ctx.Value(tracedStatesKey{}).(*tracedStates); ok && stateDB != nil {
		states.states = append(states.states, stateDB)
	}
}

// failure returns the first error a held state reports.
func (t *tracedStates) failure() error {
	for _, stateDB := range t.states {
		if err := stateDB.Error(); err != nil {
			return err
		}
	}
	return nil
}

// latestStateKey marks a context whose traced call reads the latest committed state.
type latestStateKey struct{}

// withLatestState returns ctx marked so that StateAtBlock serves the latest committed state.
func withLatestState(ctx context.Context) context.Context {
	return context.WithValue(ctx, latestStateKey{}, true)
}

// readsLatestState reports whether ctx is marked by withLatestState.
func readsLatestState(ctx context.Context) bool {
	latest, _ := ctx.Value(latestStateKey{}).(bool)
	return latest
}

// executed reports whether the transaction a stored receipt belongs to ran in the EVM. A transaction
// the block rejected for a spent nonce stores a receipt that used no gas, while every transaction
// that ran paid at least its intrinsic gas.
func executed(receipt *evmtypes.Receipt) bool {
	return receipt.GasUsed > 0
}

// blockTx decodes the transaction at index of block's stored transactions.
func blockTx(block *abevm.EvmBlock, index int) (*ethtypes.Transaction, error) {
	if index < 0 || index >= len(block.Txs) {
		return nil, fmt.Errorf("%w: %d in block %d of %d transactions", errTraceTxIndex, index, block.Height, len(block.Txs))
	}
	return decodeBlockTx(block.Txs[index], block.Height, index)
}
