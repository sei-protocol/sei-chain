package evmonlyapp

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	evmonlyrpc "github.com/sei-protocol/sei-chain/giga/evmonly/rpc"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	rpccore "github.com/sei-protocol/sei-chain/sei-tendermint/internal/rpc/core"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func TestFinalizeBlockRecordsExecutedTxHashes(t *testing.T) {
	app := newInitializedEVMOnlyTestApp(t)
	require.Zero(t, app.EvmBlockNumber().Load())
	key := newEVMOnlyTestKey()
	first := signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, 0)
	second := signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, 1)
	third := signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, 2)
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 1, first))
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 2, first, second, second, third))
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 3))
	store := app.(*evmOnlyApplication).storage.ReceiptDB()
	require.NoError(t, store.Flush())
	require.Equal(t, uint64(3), abevm.NewProxy(app).EvmBlockNumber().Load())
	hashes, err := store.GetBlockTxHashes(1)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{crypto.Keccak256Hash(first)}, hashes.OrPanic("executed block"))
	hashes, err = store.GetBlockTxHashes(2)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{crypto.Keccak256Hash(second), crypto.Keccak256Hash(third)}, hashes.OrPanic("executed block"))
	hashes, err = store.GetBlockTxHashes(3)
	require.NoError(t, err)
	require.Empty(t, hashes.OrPanic("empty block"))
	hashes, err = store.GetBlockTxHashes(4)
	require.NoError(t, err)
	require.False(t, hashes.IsPresent())
	require.NoError(t, store.SetPruningHeight(3))
	hashes, err = store.GetBlockTxHashes(2)
	require.NoError(t, err)
	require.False(t, hashes.IsPresent())
}

func TestFinalizeBlockRecordsEmptyBlocks(t *testing.T) {
	app := newUndoLogEVMOnlyTestAppAt(t, 5)
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 5))
	store := app.storage.ReceiptDB()
	require.NoError(t, store.Flush())
	hashes, err := store.GetBlockTxHashes(5)
	require.NoError(t, err)
	require.Empty(t, hashes.OrPanic("stored empty block"))
	hashes, err = store.GetBlockTxHashes(4)
	require.NoError(t, err)
	require.False(t, hashes.IsPresent())
	pinner, ok := store.(interface{ SetLatestVersion(version uint64) error })
	require.True(t, ok)
	require.NoError(t, pinner.SetLatestVersion(6))
	hashes, err = store.GetBlockTxHashes(6)
	require.NoError(t, err)
	require.False(t, hashes.IsPresent())
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 6))
	require.NoError(t, store.Flush())
	hashes, err = store.GetBlockTxHashes(6)
	require.NoError(t, err)
	require.Empty(t, hashes.OrPanic("stored empty block"))
}

func TestFinalizeBlockPreservesOrderedTransactions(t *testing.T) {
	for _, workers := range []int{1, 4} {
		for _, ordered := range []bool{false, true} {
			t.Run(fmt.Sprintf("workers=%d/ordered=%t", workers, ordered), func(t *testing.T) {
				execution := gigaconfig.DefaultConfig.Execution
				execution.OCCWorkers = workers
				app := newEVMOnlyTestAppWithExecution(t, nil, execution)
				require.NoError(t, app.InitChain(evmOnlyTestInitChain()))
				raw := make([]abevm.RawTx, 2)
				for i := range raw {
					key := newEVMOnlyTestKey()
					raw[i] = signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, 0)
				}
				slices.SortFunc(raw, func(a, b abevm.RawTx) int {
					return b.Hash().Cmp(a.Hash())
				})
				want := []common.Hash{raw[0].Hash(), raw[1].Hash()}
				if !ordered {
					slices.Reverse(want)
				}
				req := evmOnlyTestBlock(app, 1, raw...)
				req.TxsOrdered = ordered
				finalizeEVMOnlyTestBlock(t, app, req)
				require.NoError(t, app.AwaitCommits())
				require.NoError(t, app.(*evmOnlyApplication).storage.ReceiptDB().Flush())
				hashes, err := app.(*evmOnlyApplication).storage.ReceiptDB().GetBlockTxHashes(1)
				require.NoError(t, err)
				require.Equal(t, want, hashes.OrPanic("executed block"))
			})
		}
	}
}

func TestFinalizeBlockWithoutReceipts(t *testing.T) {
	config, err := seidbconfig.AutobahnStorageConfig(t.TempDir())
	require.NoError(t, err)
	config.ReceiptDBConfig.Enable = false
	app := newEVMOnlyTestAppWithStorage(t, nil, gigaconfig.DefaultConfig.Execution, config)
	require.Nil(t, app.(*evmOnlyApplication).storage.ChainReader())
	require.NoError(t, app.InitChain(evmOnlyTestInitChain()))
	require.Zero(t, app.EvmBlockNumber().Load())
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 1))
	require.Equal(t, int64(1), app.LastBlockHeight())
	require.Equal(t, uint64(1), app.EvmBlockNumber().Load())
}

func TestGigaBlocksReconstructReorderedAndFilteredTransactions(t *testing.T) {
	for _, workers := range []int{1, 4} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			rng := utils.TestRng()
			committee, keys := atypes.GenCommittee(rng, 1)
			validators := abevm.CommitteeWeights{keys[0].Public(): committee.Weight(keys[0].Public())}
			execution := gigaconfig.DefaultConfig.Execution
			execution.OCCWorkers = workers
			app := newEVMOnlyTestAppWithExecution(t, validators, execution)
			require.NoError(t, app.InitChain(evmOnlyTestInitChain()))
			proxy := abevm.NewProxy(app)
			storage := app.(*evmOnlyApplication).storage
			registry, err := app.EpochRegistry()
			require.NoError(t, err)
			ep, err := registry.Epoch(0)
			require.NoError(t, err)

			key := newEVMOnlyTestKey()
			first := signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, 0)
			second := signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, 1)
			afterGap := signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, 3)
			rejectedKey, err := crypto.GenerateKey()
			require.NoError(t, err)
			recipient := common.Address{1}
			rejectedTx, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{
				GasPrice: big.NewInt(2 * evmOnlyMinGasPrice), Gas: 21_000,
				To: &recipient, Value: new(big.Int).Lsh(big.NewInt(1), 255),
			}), ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(evmOnlyTestChainID)), rejectedKey)
			require.NoError(t, err)
			rejectedRaw, err := rejectedTx.MarshalBinary()
			require.NoError(t, err)
			payload, err := (atypes.PayloadBuilder{
				CreatedAt: time.Unix(1, 0), Txs: [][]byte{second, first, first, afterGap, rejectedRaw},
			}).Build()
			require.NoError(t, err)
			lane := ep.Committee().Lanes().At(0)
			laneBlock := atypes.NewLaneBlock(atypes.TestChainID, lane, atypes.LaneRangeOpt(utils.None[*atypes.CommitQC](), lane).Next(), atypes.LaneBlockHeaderHash{}, payload)
			laneQC := data.TestLaneQC(ep.EpochIndex(), keys, laneBlock.Header())
			view := atypes.ViewSpec{ConsensusSpec: atypes.ConsensusSpec{Epoch: ep, GenesisTimestamp: time.Unix(1, 0)}}
			proposal, err := atypes.NewProposal(keys[0], view, view.NextTimestamp(), map[atypes.LaneID]*atypes.LaneQC{lane: laneQC})
			require.NoError(t, err)
			prepareQC := atypes.BuildPrepareQC(keys, proposal.Proposal().Msg())
			commitQC := atypes.NewCommitQC([]*atypes.Signed[*atypes.CommitVote]{keys[0].Sign(atypes.NewCommitVote(prepareQC))})
			qc := atypes.NewFullCommitQC(commitQC, []*atypes.LaneBlockHeader{laneBlock.Header()})
			require.NoError(t, qc.Verify(ep, utils.None[*atypes.CommitQC]()))
			road := atypes.NewRoadBlock(qc, []*atypes.LaneBlock{laneBlock})
			require.NoError(t, storage.BlockStore().WriteBlock(t.Context(), road))
			header := road.Header()
			signer := newTestSigner(evmOnlyTestChainID, 0)
			raw := make([]abevm.RawTx, len(road.Txs()))
			for i, tx := range road.Txs() {
				raw[i] = tx
			}
			txs, err := signer.ParseTxs(raw)
			require.NoError(t, err)
			response, err := app.FinalizeBlock(t.Context(), abevm.FinalizeBlockReq{
				Height: header.Height(), Time: header.Timestamp(), Hash: common.Hash(header.Hash()), Txs: txs,
			})
			require.NoError(t, err)
			require.Equal(t, uint64(42_000), response.GasUsed)
			require.NoError(t, app.AwaitCommits())
			require.NoError(t, storage.ReceiptDB().Flush())
			require.Equal(t, uint64(2), app.EvmNonce(crypto.PubkeyToAddress(key.PublicKey)))
			hashes, err := storage.ReceiptDB().GetBlockTxHashes(1)
			require.NoError(t, err)
			require.Equal(t, []common.Hash{abevm.RawTx(first).Hash(), abevm.RawTx(second).Hash()}, hashes.OrPanic("executed block"))
			for i, raw := range []abevm.RawTx{first, second} {
				receipt, err := storage.ReceiptDB().GetReceipt(sdk.Context{}.WithContext(t.Context()).WithBlockHeight(1), raw.Hash())
				require.NoError(t, err)
				//nolint:gosec // i indexes two transactions.
				require.Equal(t, uint32(i), receipt.OrPanic("executed receipt").TransactionIndex)
			}
			receiptCtx := sdk.Context{}.WithContext(t.Context()).WithBlockHeight(1)
			rejected, err := storage.ReceiptDB().GetReceipt(receiptCtx, rejectedTx.Hash())
			require.NoError(t, err)
			require.False(t, rejected.IsPresent())

			genDoc := &types.GenesisDoc{ChainID: "reordered-block-test", InitialHeight: 1}
			chain := storage.ChainReader()
			found, err := chain.BlockByNumber(t.Context(), utils.Some(utils.Clamp[int64](header.Height())))
			require.NoError(t, err)
			byNumber := found.OrPanic("finalized block")
			require.Equal(t, []abevm.RawTx{first, second}, byNumber.Txs)
			require.Equal(t, common.Hash(header.Hash()), byNumber.Hash)
			byHash, err := chain.BlockByHash(t.Context(), byNumber.Hash)
			require.NoError(t, err)
			require.Equal(t, byNumber, byHash.OrPanic("executed block"))
			requireRPCBlockGasMatchesListedReceipts(t,
				&rpccore.GigaEnvironment{Proxy: proxy, ChainReader: chain, GenDoc: genDoc},
				response.GasUsed,
				[]common.Hash{abevm.RawTx(first).Hash(), abevm.RawTx(second).Hash()},
				[]common.Hash{abevm.RawTx(afterGap).Hash(), rejectedTx.Hash()})

			finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 2))
			require.NoError(t, app.AwaitCommits())
			require.NoError(t, storage.ReceiptDB().Flush())
			require.NoError(t, storage.ReceiptDB().SetPruningHeight(2))
			pruned, err := chain.BlockByNumber(t.Context(), utils.Some(utils.Clamp[int64](header.Height())))
			require.ErrorIs(t, err, abevm.ErrPruned)
			require.False(t, pruned.IsPresent())
		})
	}
}

// rpcTx is a transaction or block entry as the JSON-RPC serves it.
type rpcTx struct {
	Hash             common.Hash    `json:"hash"`
	TransactionIndex hexutil.Uint64 `json:"transactionIndex"`
}

// rpcReceipt is a receipt as the JSON-RPC serves it.
type rpcReceipt struct {
	GasUsed          hexutil.Uint64 `json:"gasUsed"`
	TransactionIndex hexutil.Uint64 `json:"transactionIndex"`
}

// blockRPCResult is what the EVM-only JSON-RPC serves for block 1 and its transactions.
type blockRPCResult struct {
	block struct {
		GasUsed      hexutil.Uint64 `json:"gasUsed"`
		Transactions []rpcTx        `json:"transactions"`
	}
	receipts        []rpcReceipt
	byHash, atIndex []rpcTx
	count           hexutil.Uint
	blockReceipts   []rpcReceipt
	dropped         []map[string]any
}

// requireRPCBlockGasMatchesListedReceipts serves env's block 1 over the EVM-only JSON-RPC and
// requires it to list executed in order, with a header gasUsed of gasUsed that equals the sum of
// the listed transactions' receipts, each at its receipt's index, and dropped to be null by hash.
func requireRPCBlockGasMatchesListedReceipts(t *testing.T, env *rpccore.GigaEnvironment, gasUsed uint64, executed, dropped []common.Hash) {
	t.Helper()
	got, err := fetchBlockOverRPC(t.Context(), env, dropped)
	require.NoError(t, err)

	require.Len(t, got.block.Transactions, len(executed))
	var listedGas uint64
	for i, listed := range got.block.Transactions {
		require.Equal(t, executed[i], listed.Hash)
		require.Equal(t, hexutil.Uint64(i), listed.TransactionIndex)
		require.Equal(t, hexutil.Uint64(i), got.receipts[i].TransactionIndex)
		listedGas += uint64(got.receipts[i].GasUsed)
		require.Equal(t, listed.Hash, got.byHash[i].Hash)
		require.Equal(t, listed.Hash, got.atIndex[i].Hash)
	}
	require.Equal(t, gasUsed, listedGas)
	require.Equal(t, hexutil.Uint64(listedGas), got.block.GasUsed)
	require.Equal(t, hexutil.Uint(len(executed)), got.count)
	require.Len(t, got.blockReceipts, len(executed))
	var receiptsGas uint64
	for _, receipt := range got.blockReceipts {
		receiptsGas += uint64(receipt.GasUsed)
	}
	require.Equal(t, listedGas, receiptsGas)
	for _, missing := range got.dropped {
		require.Nil(t, missing)
	}
}

// fetchBlockOverRPC starts the EVM-only JSON-RPC on env and queries block 1, its listed
// transactions, and each of dropped by hash.
func fetchBlockOverRPC(ctx context.Context, env *rpccore.GigaEnvironment, dropped []common.Hash) (blockRPCResult, error) {
	server, err := evmonlyrpc.Start(env, 0, 0, gigaconfig.DefaultConfig.RPC)
	if err != nil {
		return blockRPCResult{}, err
	}
	return scope.Run1(ctx, func(ctx context.Context, s scope.Scope) (blockRPCResult, error) {
		s.SpawnBg(func() error {
			if err := server.Serve(ctx); !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		})
		defer server.Stop()
		client, err := ethrpc.DialHTTP(fmt.Sprintf("http://127.0.0.1:%d", server.Addr().(*net.TCPAddr).Port))
		if err != nil {
			return blockRPCResult{}, err
		}
		defer client.Close()

		var got blockRPCResult
		if err := client.CallContext(ctx, &got.block, "eth_getBlockByNumber", "0x1", true); err != nil {
			return got, err
		}
		n := len(got.block.Transactions)
		got.receipts = make([]rpcReceipt, n)
		got.byHash = make([]rpcTx, n)
		got.atIndex = make([]rpcTx, n)
		for i, listed := range got.block.Transactions {
			if err := client.CallContext(ctx, &got.receipts[i], "eth_getTransactionReceipt", listed.Hash); err != nil {
				return got, err
			}
			if err := client.CallContext(ctx, &got.byHash[i], "eth_getTransactionByHash", listed.Hash); err != nil {
				return got, err
			}
			if err := client.CallContext(ctx, &got.atIndex[i], "eth_getTransactionByBlockNumberAndIndex", "0x1", hexutil.Uint(i)); err != nil {
				return got, err
			}
		}
		if err := client.CallContext(ctx, &got.count, "eth_getBlockTransactionCountByNumber", "0x1"); err != nil {
			return got, err
		}
		if err := client.CallContext(ctx, &got.blockReceipts, "eth_getBlockReceipts", "0x1"); err != nil {
			return got, err
		}
		got.dropped = make([]map[string]any, len(dropped))
		for i, hash := range dropped {
			if err := client.CallContext(ctx, &got.dropped[i], "eth_getTransactionByHash", hash); err != nil {
				return got, err
			}
		}
		return got, nil
	})
}
