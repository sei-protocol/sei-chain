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
	"github.com/ethereum/go-ethereum/trie"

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
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func TestFinalizationStoresExecutedTransactionHashes(t *testing.T) {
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
	proxy := abevm.NewProxy(app)
	require.Equal(t, abevm.EvmHeight(3), proxy.EvmBlockNumber().Load())
	summary, err := store.GetBlockHeaderWithTxHashes(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{crypto.Keccak256Hash(first)}, summary.OrPanic("executed block").TxHashes)
	summary, err = store.GetBlockHeaderWithTxHashes(t.Context(), 2)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{crypto.Keccak256Hash(second), crypto.Keccak256Hash(third)}, summary.OrPanic("executed block").TxHashes)
	summary, err = store.GetBlockHeaderWithTxHashes(t.Context(), 3)
	require.NoError(t, err)
	require.Empty(t, summary.OrPanic("empty block").TxHashes)
	summary, err = store.GetBlockHeaderWithTxHashes(t.Context(), 4)
	require.NoError(t, err)
	require.False(t, summary.IsPresent())
	require.NoError(t, store.PruneHistory(3))
	summary, err = store.GetBlockHeaderWithTxHashes(t.Context(), 2)
	require.NoError(t, err)
	require.False(t, summary.IsPresent())
}

func TestReceiptStoreDistinguishesMissingFromEmptyBlocks(t *testing.T) {
	app := newUndoLogEVMOnlyTestAppAt(t, 5)
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 5))
	store := app.storage.ReceiptDB()
	require.NoError(t, store.Flush())
	summary, err := store.GetBlockHeaderWithTxHashes(t.Context(), 5)
	require.NoError(t, err)
	require.Empty(t, summary.OrPanic("stored empty block").TxHashes)
	summary, err = store.GetBlockHeaderWithTxHashes(t.Context(), 4)
	require.NoError(t, err)
	require.False(t, summary.IsPresent())
	pinner, ok := store.(receiptdb.VersionPinner)
	require.True(t, ok)
	require.NoError(t, pinner.SetLatestVersion(6))
	summary, err = store.GetBlockHeaderWithTxHashes(t.Context(), 6)
	require.NoError(t, err)
	require.False(t, summary.IsPresent())
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 6))
	require.NoError(t, store.Flush())
	summary, err = store.GetBlockHeaderWithTxHashes(t.Context(), 6)
	require.NoError(t, err)
	require.Empty(t, summary.OrPanic("stored empty block").TxHashes)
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
				store := app.(*evmOnlyApplication).storage.ReceiptDB()
				require.NoError(t, store.Flush())
				summary, err := store.GetBlockHeaderWithTxHashes(t.Context(), 1)
				require.NoError(t, err)
				require.Equal(t, want, summary.OrPanic("executed block").TxHashes)
			})
		}
	}
}

func TestFinalizationWithoutReceipts(t *testing.T) {
	config, err := seidbconfig.AutobahnStorageConfig(t.TempDir())
	require.NoError(t, err)
	config.ReceiptDBConfig.Enable = false
	app := newEVMOnlyTestAppWithStorage(t, nil, gigaconfig.DefaultConfig.Execution, config)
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
			signer := newTestSigner(abevm.ChainID(evmOnlyTestChainID), 0)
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
			summary, err := storage.ReceiptDB().GetBlockHeaderWithTxHashes(t.Context(), 1)
			require.NoError(t, err)
			require.Equal(t, []common.Hash{abevm.RawTx(first).Hash(), abevm.RawTx(second).Hash()}, summary.OrPanic("executed block").TxHashes)
			for i, raw := range []abevm.RawTx{first, second} {
				receipt, err := storage.ReceiptDB().GetReceipt(sdk.Context{}.WithContext(t.Context()).WithBlockHeight(1).Context(), raw.Hash())
				require.NoError(t, err)
				require.Equal(t, uint32(i), receipt.TransactionIndex) //nolint:gosec // i indexes two transactions.
			}
			_, err = storage.ReceiptDB().GetReceipt(sdk.Context{}.WithContext(t.Context()).WithBlockHeight(1).Context(), rejectedTx.Hash())
			require.ErrorIs(t, err, receiptdb.ErrNotFound)

			genDoc := &types.GenesisDoc{ChainID: "reordered-block-test", InitialHeight: 1}
			router, err := p2p.NewGigaFullnodeRouter(&p2p.GigaRouterCommonConfig{
				DialInterval:   time.Second,
				App:            proxy,
				AppHashBuilder: storage.AppHashBuilder(), PersistentStateDir: t.TempDir(),
			}, atypes.NodeSecretKeyFromED25519(ed25519.TestSecretKey(utils.GenBytes(rng, 32))), state, signer)
			require.NoError(t, err)
			backend := rpccore.GigaRPCBackend{Proxy: proxy, Router: router.Common(), GenDoc: genDoc, Receipts: storage.ReceiptDB()}
			height := abevm.EvmHeight(header.Height())
			found, err := backend.BlockByNumber(t.Context(), utils.Some(height))
			require.NoError(t, err)
			byNumber := found.OrPanic("finalized block")
			require.Equal(t, []abevm.RawTx{first, second}, byNumber.Txs)
			require.Equal(t, height, byNumber.Height)
			require.Equal(t, response.GasUsed, byNumber.GasUsed)
			legacy, err := backend.BlockByHash(t.Context(), common.Hash(header.Hash()))
			require.NoError(t, err)
			require.False(t, legacy.IsPresent())
			headerOnly, err := backend.HeaderByNumber(t.Context(), utils.Some(height))
			require.NoError(t, err)
			require.Equal(t, byNumber.EvmBlockHeader, headerOnly.OrPanic("finalized header"))
			byHash, err := backend.BlockByHash(t.Context(), byNumber.Hash())
			require.NoError(t, err)
			require.Equal(t, byNumber, byHash.OrPanic("executed block"))
			finalizedTxs := make(ethtypes.Transactions, len(byNumber.Txs))
			for i, raw := range []abevm.RawTx{first, second} {
				var tx ethtypes.Transaction
				require.NoError(t, tx.UnmarshalBinary(raw))
				finalizedTxs[i] = &tx
			}
			txRoot := ethtypes.DeriveSha(finalizedTxs, trie.NewStackTrie(nil))
			require.Equal(t, txRoot, byNumber.TxRoot)
			requireRPCBlockGasMatchesListedReceipts(t,
				backend,
				response.GasUsed,
				txRoot,
				[]common.Hash{abevm.RawTx(first).Hash(), abevm.RawTx(second).Hash()},
				[]common.Hash{abevm.RawTx(afterGap).Hash(), rejectedTx.Hash()})

			finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 2))
			require.NoError(t, app.AwaitCommits())
			require.NoError(t, storage.ReceiptDB().Flush())
			empty, err := backend.HeaderByNumber(t.Context(), utils.Some[abevm.EvmHeight](2))
			require.NoError(t, err)
			require.Equal(t, ethtypes.EmptyTxsHash, empty.OrPanic("empty block header").TxRoot)
			require.NoError(t, storage.ReceiptDB().PruneHistory(2))
			pruned, err := backend.BlockByNumber(t.Context(), utils.Some(height))
			require.ErrorIs(t, err, abevm.ErrPruned)
			require.False(t, pruned.IsPresent())
			pruned, err = backend.BlockByHash(t.Context(), byNumber.Hash())
			require.NoError(t, err)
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
		TxRoot       common.Hash    `json:"transactionsRoot"`
		Hash         common.Hash    `json:"hash"`
		Size         hexutil.Uint64 `json:"size"`
		Transactions []rpcTx        `json:"transactions"`
	}
	hashOnly struct {
		Size         hexutil.Uint64 `json:"size"`
		Transactions []common.Hash  `json:"transactions"`
	}
	countByHash     hexutil.Uint
	receipts        []rpcReceipt
	byHash, atIndex []rpcTx
	count           hexutil.Uint
	blockReceipts   []rpcReceipt
	dropped         []map[string]any
}

// requireRPCBlockGasMatchesListedReceipts serves block 1 over the EVM-only JSON-RPC and
// requires it to list executed in order, with a header gasUsed of gasUsed that equals the sum of
// the listed transactions' receipts, each at its receipt's index, and dropped to be null by hash.
func requireRPCBlockGasMatchesListedReceipts(t *testing.T, backend evmonlyrpc.Backend, gasUsed uint64, txRoot common.Hash, executed, dropped []common.Hash) {
	t.Helper()
	got, err := fetchBlockOverRPC(t.Context(), backend, dropped)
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
	require.Equal(t, txRoot, got.block.TxRoot)
	require.Equal(t, hexutil.Uint(len(executed)), got.count)
	require.Equal(t, got.count, got.countByHash)
	require.Equal(t, executed, got.hashOnly.Transactions)
	require.Equal(t, got.block.Size, got.hashOnly.Size)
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

// fetchBlockOverRPC starts the EVM-only JSON-RPC and queries block 1, its listed
// transactions, and each of dropped by hash.
func fetchBlockOverRPC(ctx context.Context, backend evmonlyrpc.Backend, dropped []common.Hash) (blockRPCResult, error) {
	server, err := evmonlyrpc.Start(backend, 0, 0, gigaconfig.DefaultConfig.RPC)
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
		if err := client.CallContext(ctx, &got.hashOnly, "eth_getBlockByHash", got.block.Hash, false); err != nil {
			return got, err
		}
		if err := client.CallContext(ctx, &got.countByHash, "eth_getBlockTransactionCountByHash", got.block.Hash); err != nil {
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
