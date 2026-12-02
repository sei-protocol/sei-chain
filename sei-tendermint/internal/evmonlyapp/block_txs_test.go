package evmonlyapp

import (
	"errors"
	"fmt"
	"math/big"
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
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	rpccore "github.com/sei-protocol/sei-chain/sei-tendermint/internal/rpc/core"
	tmnet "github.com/sei-protocol/sei-chain/sei-tendermint/libs/net"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func TestEvmBlockNumberFollowsReceiptHead(t *testing.T) {
	app := newInitializedEVMOnlyTestApp(t)
	head := abevm.NewProxy(app).EvmBlockNumber()
	require.Equal(t, int64(0), head.Load())
	store := app.(*evmOnlyApplication).storage.ReceiptDB()
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()).WithBlockHeight(1), nil))
	require.NoError(t, store.Flush())
	latest, err := head.Wait(t.Context(), func(height int64) bool { return height >= 1 })
	require.NoError(t, err)
	require.Equal(t, int64(1), latest)
	require.Equal(t, int64(0), app.LastBlockHeight())
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 1))
}

func TestEvmBlockTxHashes(t *testing.T) {
	app := newInitializedEVMOnlyTestApp(t)
	require.Zero(t, app.EvmBlockNumber().Load())
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	first := signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, 0)
	second := signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, 1)
	third := signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, 2)
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 1, first))
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 2, first, second, second, third))
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 3))
	store := app.(*evmOnlyApplication).storage.ReceiptDB()
	require.NoError(t, store.Flush())
	proxy := abevm.NewProxy(app)
	require.Equal(t, int64(3), proxy.EvmBlockNumber().Load())
	hashes, err := proxy.EvmBlockTxHashes(1)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{crypto.Keccak256Hash(first)}, hashes.OrPanic("executed block"))
	hashes, err = proxy.EvmBlockTxHashes(2)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{crypto.Keccak256Hash(second), crypto.Keccak256Hash(third)}, hashes.OrPanic("executed block"))
	hashes, err = proxy.EvmBlockTxHashes(3)
	require.NoError(t, err)
	require.Empty(t, hashes.OrPanic("empty block"))
	hashes, err = proxy.EvmBlockTxHashes(4)
	require.NoError(t, err)
	require.False(t, hashes.IsPresent())
	require.NoError(t, store.PruneHistory(3))
	_, err = proxy.EvmBlockTxHashes(2)
	require.ErrorIs(t, err, abevm.ErrPruned)
	var pruned *abevm.PrunedError
	require.True(t, errors.As(err, &pruned))
	require.Equal(t, int64(2), pruned.Height)
	require.False(t, pruned.Base.IsPresent())
}

func TestEvmBlockTxHashesDistinguishesMissingFromEmpty(t *testing.T) {
	app := newUndoLogEVMOnlyTestAppAt(t, 5)
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 5))
	store := app.storage.ReceiptDB()
	require.NoError(t, store.Flush())
	hashes, err := app.EvmBlockTxHashes(5)
	require.NoError(t, err)
	require.Empty(t, hashes.OrPanic("stored empty block"))
	_, err = app.EvmBlockTxHashes(4)
	require.ErrorIs(t, err, abevm.ErrPruned)
	pinner, ok := store.(receiptdb.VersionPinner)
	require.True(t, ok)
	require.NoError(t, pinner.SetLatestVersion(6))
	_, err = app.EvmBlockTxHashes(6)
	require.ErrorIs(t, err, abevm.ErrPruned)
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 6))
	require.NoError(t, store.Flush())
	hashes, err = app.EvmBlockTxHashes(6)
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
					key, err := crypto.GenerateKey()
					require.NoError(t, err)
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
				hashes, err := app.EvmBlockTxHashes(1)
				require.NoError(t, err)
				require.Equal(t, want, hashes.OrPanic("executed block"))
			})
		}
	}
}

func TestEvmBlockTxHashesWithoutReceipts(t *testing.T) {
	config, err := seidbconfig.AutobahnStorageConfig(t.TempDir())
	require.NoError(t, err)
	config.ReceiptDBConfig.Enable = false
	app := newEVMOnlyTestAppWithStorage(t, nil, gigaconfig.DefaultConfig.Execution, config)
	_, err = app.EvmBlockTxHashes(1)
	require.ErrorIs(t, err, receiptdb.ErrNotConfigured)
	require.NoError(t, app.InitChain(evmOnlyTestInitChain()))
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 1))
	require.Equal(t, int64(1), app.LastBlockHeight())
	require.Zero(t, app.EvmBlockNumber().Load())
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

			key, err := crypto.GenerateKey()
			require.NoError(t, err)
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
			laneBlock := atypes.NewLaneBlock(lane, atypes.LaneRangeOpt(utils.None[*atypes.CommitQC](), lane).Next(), atypes.LaneBlockHeaderHash{}, payload)
			laneQC := data.TestLaneQC(ep.EpochIndex(), keys, laneBlock.Header())
			view := atypes.ViewSpec{ConsensusSpec: atypes.ConsensusSpec{Epoch: ep, GenesisTimestamp: time.Unix(1, 0)}}
			proposal, err := atypes.NewProposal(keys[0], view, view.NextTimestamp(), map[atypes.LaneID]*atypes.LaneQC{lane: laneQC})
			require.NoError(t, err)
			prepareQC := atypes.BuildPrepareQC(keys, proposal.Proposal().Msg())
			commitQC := atypes.NewCommitQC([]*atypes.Signed[*atypes.CommitVote]{keys[0].Sign(atypes.NewCommitVote(prepareQC))})
			qc := atypes.NewFullCommitQC(commitQC, []*atypes.LaneBlockHeader{laneBlock.Header()})
			require.NoError(t, qc.Verify(ep, utils.None[*atypes.CommitQC]()))
			blockStore := blockstore.NewTestStore(t)
			defer func() { require.NoError(t, blockStore.Close()) }()
			state, err := data.NewState(&data.Config{App: proxy, GenesisTimestamp: time.Unix(1, 0)}, blockStore)
			require.NoError(t, err)
			require.NoError(t, state.PushPartialBlock(t.Context(), qc, data.TestBlockMap([]*atypes.LaneBlock{laneBlock})))
			header := qc.Header()
			road, err := state.RoadBlock(t.Context(), header.Height())
			require.NoError(t, err)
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
			hashes, err := proxy.EvmBlockTxHashes(1)
			require.NoError(t, err)
			require.Equal(t, []common.Hash{abevm.RawTx(first).Hash(), abevm.RawTx(second).Hash()}, hashes.OrPanic("executed block"))
			for i, raw := range []abevm.RawTx{first, second} {
				receipt, err := storage.ReceiptDB().GetReceipt(sdk.Context{}.WithContext(t.Context()).WithBlockHeight(1), raw.Hash())
				require.NoError(t, err)
				require.Equal(t, uint32(i), receipt.TransactionIndex) //nolint:gosec // i indexes two transactions.
			}
			_, err = storage.ReceiptDB().GetReceipt(sdk.Context{}.WithContext(t.Context()).WithBlockHeight(1), rejectedTx.Hash())
			require.ErrorIs(t, err, receiptdb.ErrNotFound)

			genDoc := &types.GenesisDoc{ChainID: "reordered-block-test", InitialHeight: 1}
			router, err := p2p.NewGigaFullnodeRouter(&p2p.GigaRouterCommonConfig{
				App: proxy, GenDoc: genDoc,
				AppHashBuilder: storage.AppHashBuilder(), PersistentStateDir: t.TempDir(),
			}, p2p.NodeSecretKey(ed25519.TestSecretKey(utils.GenBytes(rng, 32))), state, signer)
			require.NoError(t, err)
			found, err := router.Common().BlockByNumber(t.Context(), utils.Some(utils.Clamp[int64](header.Height())))
			require.NoError(t, err)
			byNumber := found.OrPanic("finalized block")
			require.Equal(t, []abevm.RawTx{first, second}, byNumber.Txs)
			require.Equal(t, common.Hash(header.Hash()), byNumber.Hash)
			byHash, err := router.Common().BlockByHash(t.Context(), byNumber.Hash)
			require.NoError(t, err)
			require.Equal(t, byNumber, byHash.OrPanic("executed block"))
			requireRPCBlockGasMatchesListedReceipts(t, &rpccore.GigaEnvironment{Proxy: proxy, Router: router.Common(), GenDoc: genDoc},
				storage.ReceiptDB(), response.GasUsed,
				[]common.Hash{abevm.RawTx(first).Hash(), abevm.RawTx(second).Hash()},
				[]common.Hash{abevm.RawTx(afterGap).Hash(), rejectedTx.Hash()})

			finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 2))
			require.NoError(t, app.AwaitCommits())
			require.NoError(t, storage.ReceiptDB().Flush())
			require.NoError(t, storage.ReceiptDB().PruneHistory(2))
			pruned, err := router.Common().BlockByNumber(t.Context(), utils.Some(utils.Clamp[int64](header.Height())))
			require.ErrorIs(t, err, abevm.ErrPruned)
			require.False(t, pruned.IsPresent())
		})
	}
}

// requireRPCBlockGasMatchesListedReceipts serves env's block 1 over the EVM-only JSON-RPC and
// requires it to list executed in order, with a header gasUsed of gasUsed that equals the sum of
// the listed transactions' receipts, each at its receipt's index, and dropped to be null by hash.
func requireRPCBlockGasMatchesListedReceipts(t *testing.T, env *rpccore.GigaEnvironment, receipts receiptdb.ReceiptStore, gasUsed uint64, executed, dropped []common.Hash) {
	t.Helper()
	port, err := tmnet.GetFreePort()
	require.NoError(t, err)
	wsPort, err := tmnet.GetFreePort()
	require.NoError(t, err)
	server, err := evmonlyrpc.Start(env, receipts, port, wsPort, gigaconfig.DefaultConfig.RPC)
	require.NoError(t, err)
	go func() { _ = server.Serve(t.Context()) }()
	defer server.Stop()
	client, err := ethrpc.DialHTTP(fmt.Sprintf("http://127.0.0.1:%d", port))
	require.NoError(t, err)
	defer client.Close()

	var block struct {
		GasUsed      hexutil.Uint64 `json:"gasUsed"`
		Transactions []struct {
			Hash             common.Hash    `json:"hash"`
			TransactionIndex hexutil.Uint64 `json:"transactionIndex"`
		} `json:"transactions"`
	}
	require.NoError(t, client.CallContext(t.Context(), &block, "eth_getBlockByNumber", "0x1", true))
	require.Len(t, block.Transactions, len(executed))
	var listedGas uint64
	for i, listed := range block.Transactions {
		require.Equal(t, executed[i], listed.Hash)
		require.Equal(t, hexutil.Uint64(i), listed.TransactionIndex)
		var receipt struct {
			GasUsed          hexutil.Uint64 `json:"gasUsed"`
			TransactionIndex hexutil.Uint64 `json:"transactionIndex"`
		}
		require.NoError(t, client.CallContext(t.Context(), &receipt, "eth_getTransactionReceipt", listed.Hash))
		require.Equal(t, hexutil.Uint64(i), receipt.TransactionIndex)
		listedGas += uint64(receipt.GasUsed)
		var byHash, atIndex struct {
			Hash common.Hash `json:"hash"`
		}
		require.NoError(t, client.CallContext(t.Context(), &byHash, "eth_getTransactionByHash", listed.Hash))
		require.Equal(t, listed.Hash, byHash.Hash)
		require.NoError(t, client.CallContext(t.Context(), &atIndex, "eth_getTransactionByBlockNumberAndIndex", "0x1", hexutil.Uint(i)))
		require.Equal(t, listed.Hash, atIndex.Hash)
	}
	require.Equal(t, gasUsed, listedGas)
	require.Equal(t, hexutil.Uint64(listedGas), block.GasUsed)

	var count hexutil.Uint
	require.NoError(t, client.CallContext(t.Context(), &count, "eth_getBlockTransactionCountByNumber", "0x1"))
	require.Equal(t, hexutil.Uint(len(executed)), count)
	var blockReceipts []struct {
		GasUsed hexutil.Uint64 `json:"gasUsed"`
	}
	require.NoError(t, client.CallContext(t.Context(), &blockReceipts, "eth_getBlockReceipts", "0x1"))
	require.Len(t, blockReceipts, len(executed))
	var receiptsGas uint64
	for _, receipt := range blockReceipts {
		receiptsGas += uint64(receipt.GasUsed)
	}
	require.Equal(t, listedGas, receiptsGas)
	for _, hash := range dropped {
		var missing map[string]any
		require.NoError(t, client.CallContext(t.Context(), &missing, "eth_getTransactionByHash", hash))
		require.Nil(t, missing)
	}
}
