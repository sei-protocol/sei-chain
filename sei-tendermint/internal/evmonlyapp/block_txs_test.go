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

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	evmonlyrpc "github.com/sei-protocol/sei-chain/giga/evmonly/rpc"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/littidx"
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
				hashes, err := app.(*evmOnlyApplication).storage.ReceiptDB().GetBlockTxHashes(1)
				require.NoError(t, err)
				require.Equal(t, want, hashes.OrPanic("executed block"))
			})
		}
	}
}

func TestGigaBlocksReconstructReorderedAndFilteredTransactions(t *testing.T) {
	for _, workers := range []int{1, 4} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			rng := utils.TestRng()
			committee, keys := atypes.GenCommittee(rng, 1)
			validators := abapp.CommitteeWeights{keys[0].Public(): committee.Weight(keys[0].Public())}
			execution := gigaconfig.DefaultConfig.Execution
			execution.OCCWorkers = workers
			app := newEVMOnlyTestAppWithExecution(t, validators, execution)
			require.NoError(t, app.InitChain(evmOnlyTestInitChain()))
			proxy := abapp.NewProxy(app)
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
			}), ethtypes.LatestSignerForChainID(evmOnlyTestChainID.ToBig()), rejectedKey)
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
			response, err := app.FinalizeBlock(t.Context(), abapp.FinalizeBlockReq{
				Height: header.Height(), Time: utils.OrPanic1(abevm.EvmTimestampFromTime(header.Timestamp())), Hash: common.Hash(header.Hash()), Txs: txs,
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
				receipt, err := storage.ReceiptDB().GetReceipt(t.Context(), raw.Hash())
				require.NoError(t, err)
				require.Equal(t, uint32(i), receipt.TransactionIndex) //nolint:gosec // i indexes two transactions.
			}
			_, err = storage.ReceiptDB().GetReceipt(t.Context(), rejectedTx.Hash())
			require.ErrorIs(t, err, receiptdb.ErrNotFound)

			genDoc := &types.GenesisDoc{ChainID: "reordered-block-test", InitialHeight: 1}
			router, err := p2p.NewGigaFullnodeRouter(&p2p.GigaRouterCommonConfig{
				DialInterval:   time.Second,
				App:            proxy,
				AppHashBuilder: storage.AppHashBuilder(), PersistentStateDir: t.TempDir(),
			}, p2p.NodeSecretKey(ed25519.TestSecretKey(utils.GenBytes(rng, 32))), state, signer)
			require.NoError(t, err)
			requested, ok := hashes.Get()
			require.True(t, ok)
			fetched, err := router.Common().EvmTransactions(t.Context(), header.Height(), requested)
			require.NoError(t, err)
			require.Equal(t, []abevm.RawTx{first, second}, fetched)
			requireRPCBlockGasMatchesListedReceipts(t, &rpccore.GigaEnvironment{Proxy: proxy, Router: router.Common(), GenDoc: genDoc},
				storage.ReceiptDB(), response.GasUsed,
				[]common.Hash{abevm.RawTx(first).Hash(), abevm.RawTx(second).Hash()},
				[]common.Hash{abevm.RawTx(afterGap).Hash(), rejectedTx.Hash()})

			finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 2))
			require.NoError(t, app.AwaitCommits())
			require.NoError(t, storage.ReceiptDB().Flush())
			require.NoError(t, storage.ReceiptDB().PruneHistory(2))
			pruned, err := storage.ReceiptDB().GetBlockMetadata(t.Context(), 1)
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
func requireRPCBlockGasMatchesListedReceipts(t *testing.T, env *rpccore.GigaEnvironment, receipts receiptdb.GigaReceiptStore, gasUsed uint64, executed, dropped []common.Hash) {
	t.Helper()
	got, err := fetchBlockOverRPC(t.Context(), env, receipts, dropped)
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
func fetchBlockOverRPC(ctx context.Context, env *rpccore.GigaEnvironment, receipts receiptdb.GigaReceiptStore, dropped []common.Hash) (blockRPCResult, error) {
	server, err := evmonlyrpc.Start(env, receipts, 0, 0, gigaconfig.DefaultConfig.RPC)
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

func TestFinalizeRoadBlockCommitsChunksTogether(t *testing.T) {
	home := t.TempDir()
	cfg, err := seidbconfig.AutobahnStorageConfig(home)
	require.NoError(t, err)
	storage := openEVMOnlyTestStorage(t, cfg)
	app, err := NewEVMOnlyApplication(
		evmOnlyTestChainID, storage, openEVMOnlyTestEpochs(t, storage, nil, 1),
		gigaconfig.DefaultConfig.Execution, utils.None[precompiles.Registry](),
		utils.None[GenesisAlloc](), utils.None[string](),
	)
	require.NoError(t, err)
	closed := false
	defer func() {
		if !closed {
			closeEVMOnlyTestApp(t, app, storage)
		}
	}()
	init := evmOnlyTestInitChain()
	init.GasLimit = 30_000
	require.NoError(t, app.InitChain(init))

	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	first := signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, 0)
	second := signedEVMOnlyTestTxFrom(t, key, evmOnlyTestChainID, 1)
	req := evmOnlyTestBlock(app, 1, second, first)
	req.Time += 123_456_789
	resp, err := app.FinalizeBlock(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, uint64(42_000), resp.GasUsed)
	require.NoError(t, app.AwaitCommits())

	require.Equal(t, int64(1), storage.StateDB().LiveStateDB().Version())
	store := storage.ReceiptDB()
	require.NoError(t, store.Flush())
	require.Equal(t, abevm.EvmHeight(2), store.LatestVersion())
	var parent common.Hash
	for i, raw := range []abevm.RawTx{first, second} {
		h := abevm.EvmHeight(i + 1)
		found, err := store.GetBlockMetadata(t.Context(), h)
		require.NoError(t, err)
		block := found.OrPanic("chunk metadata")
		require.Equal(t, req.Height, block.RoadHeight)
		require.Equal(t, req.Time, block.Timestamp)
		require.Equal(t, init.GasLimit, block.GasLimit)
		require.Equal(t, uint64(21_000), block.GasUsed)
		require.Equal(t, i == 0, block.MoreInRoadBlock)
		require.Equal(t, parent, block.ParentHash)
		parent = block.Hash
		receipt, err := store.GetReceipt(t.Context(), raw.Hash())
		require.NoError(t, err)
		require.Equal(t, uint64(h), receipt.BlockNumber)
		require.Equal(t, uint32(0), receipt.TransactionIndex)
	}
	sender := crypto.PubkeyToAddress(key.PublicKey)
	nonce, err := app.EvmNonceAt(sender, 2)
	require.NoError(t, err)
	require.Equal(t, uint64(2), nonce)

	closed = true
	closeEVMOnlyTestApp(t, app, storage)
	// Model an interrupted next RoadBlock that published its first receipt chunk.
	partial, err := littidx.NewReceiptStore(cfg.ReceiptDBConfig)
	require.NoError(t, err)
	require.NoError(t, partial.SetBlock(t.Context(), receiptdb.BlockMetadata{
		EvmBlockHeader: abevm.EvmBlockHeader{Height: 3, ParentHash: parent, GasLimit: init.GasLimit},
		RoadHeight:     2, Hash: common.Hash{1}, MoreInRoadBlock: true,
	}, nil))
	require.NoError(t, partial.Close())

	storage = openEVMOnlyTestStorageAt(t, home)
	app, err = NewEVMOnlyApplication(
		evmOnlyTestChainID, storage, openEVMOnlyTestEpochs(t, storage, nil, 1),
		gigaconfig.DefaultConfig.Execution, utils.None[precompiles.Registry](),
		utils.None[GenesisAlloc](), utils.None[string](),
	)
	require.NoError(t, err)
	defer closeEVMOnlyTestApp(t, app, storage)
	store = storage.ReceiptDB()
	require.Equal(t, abevm.EvmHeight(2), store.LatestVersion())
	require.Equal(t, atypes.RoadHeight(1), app.LastBlockHeight())
	next := evmOnlyTestBlock(app, 2)
	finalizeEVMOnlyTestBlock(t, app, next)
	require.NoError(t, app.AwaitCommits())
	require.NoError(t, store.Flush())
	require.Equal(t, int64(2), storage.StateDB().LiveStateDB().Version())
	found, err := store.GetBlockMetadata(t.Context(), 3)
	require.NoError(t, err)
	block := found.OrPanic("next road's EVM block")
	require.Equal(t, next.Height, block.RoadHeight)
	require.Equal(t, parent, block.ParentHash)
}
