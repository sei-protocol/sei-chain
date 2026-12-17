package core

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

type blockTransactionsApp struct {
	abevm.Application
}

func (*blockTransactionsApp) EvmChainID() abevm.ChainID { return 1 }
func (*blockTransactionsApp) LastBlockHeight() int64    { return 2 }
func (*blockTransactionsApp) EvmBlockNumber() utils.AtomicRecv[abevm.EvmHeight] {
	head := utils.NewAtomicSend[abevm.EvmHeight](1)
	return head.Subscribe()
}

type blockReceiptStore struct {
	*evmonly.MemoryReceiptStore
	txHashesErr error
}

func (s *blockReceiptStore) GetBlockHeaderWithTxHashes(ctx context.Context, height abevm.EvmHeight) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	if s.txHashesErr != nil {
		return utils.None[receiptdb.EvmBlockHeaderWithTxHashes](), s.txHashesErr
	}
	return s.MemoryReceiptStore.GetBlockHeaderWithTxHashes(ctx, height)
}

func (s *blockReceiptStore) GetBlockHeaderWithTxHashesByHash(ctx context.Context, hash common.Hash) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	if s.txHashesErr != nil {
		return utils.None[receiptdb.EvmBlockHeaderWithTxHashes](), s.txHashesErr
	}
	return s.MemoryReceiptStore.GetBlockHeaderWithTxHashesByHash(ctx, hash)
}

func TestGigaRPCBackendBlockLookupBeforeFirstBlock(t *testing.T) {
	backend := GigaRPCBackend{Proxy: abevm.NewProxy(broadcastEVMApp{})}
	found, err := backend.HeaderByNumber(t.Context(), utils.None[abevm.EvmHeight]())
	require.NoError(t, err)
	require.False(t, found.IsPresent())

	found, err = backend.HeaderByNumber(t.Context(), utils.Some[abevm.EvmHeight](0))
	require.ErrorIs(t, err, abevm.ErrPruned)
	require.False(t, found.IsPresent())
}

type receiptHeadApp struct {
	abevm.Application
	head utils.AtomicRecv[abevm.EvmHeight]
}

func (a receiptHeadApp) EvmBlockNumber() utils.AtomicRecv[abevm.EvmHeight] { return a.head }

func TestGigaRPCBackendWaitsForIndexedHeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		receipts := evmonly.NewMemoryReceiptStore()
		backend := GigaRPCBackend{Proxy: abevm.NewProxy(receiptHeadApp{head: receipts.Head()}), Receipts: receipts}
		_, err := backend.EvmWaitForHeader(t.Context(), 0)
		require.ErrorIs(t, err, abevm.ErrPruned)

		header := abevm.EvmBlockHeader{Height: 1, GasLimit: 30_000_000, TxRoot: ethtypes.EmptyTxsHash}
		require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			waitCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			canceled := s.Spawn1(func() (error, error) {
				_, err := backend.EvmWaitForHeader(waitCtx, header.Height)
				return err, nil
			})
			synctest.Wait()
			cancel()
			waitErr, err := canceled.Join(ctx)
			require.NoError(t, err)
			require.ErrorIs(t, waitErr, context.Canceled)

			var returned bool
			wait := s.Spawn1(func() (abevm.EvmBlockHeader, error) {
				defer func() { returned = true }()
				return backend.EvmWaitForHeader(ctx, header.Height)
			})
			synctest.Wait()
			require.False(t, returned)
			require.NoError(t, receipts.SetBlock(ctx, header, 0, nil))
			got, err := wait.Join(ctx)
			require.NoError(t, err)
			return utils.TestDiff(header, got)
		}))
	})
}

func TestGigaBlocksUseExecutedTransactions(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := atypes.GenCommittee(rng, 1)
	registry, err := epoch.TestGenesisRegistry(committee, 1, atypes.DefaultEpochParams().EpochLength())
	require.NoError(t, err)
	ep, err := registry.Snapshot().Epoch(0)
	require.NoError(t, err)
	var raw [][]byte
	for nonce := range uint64(3) {
		tx := ethtypes.NewTx(&ethtypes.LegacyTx{Nonce: nonce})
		raw = append(raw, utils.OrPanic1(tx.MarshalBinary()))
	}
	payload := utils.OrPanic1((atypes.PayloadBuilder{CreatedAt: time.Unix(1, 0), Txs: raw}).Build())
	qc, blocks := data.TestCommitQCWithPayload(rng, ep, keys, utils.None[*atypes.CommitQC](), func() *atypes.Payload { return payload })
	state, err := data.NewState(&data.Config{App: abevm.TestEpochApp(registry), GenesisTimestamp: time.Unix(1, 0)}, blockstore.NewTestStore(t))
	require.NoError(t, err)
	require.NoError(t, state.PushPartialBlock(t.Context(), qc, data.TestBlockMap(blocks)))
	nextQC, nextBlocks := data.TestCommitQCWithPayload(rng, ep, keys, utils.Some(qc.QC()), func() *atypes.Payload { return payload })
	require.NoError(t, state.PushPartialBlock(t.Context(), nextQC, data.TestBlockMap(nextBlocks)))
	hashes := []common.Hash{crypto.Keccak256Hash(raw[2]), crypto.Keccak256Hash(raw[1])}
	proxy := abevm.NewProxy(&blockTransactionsApp{})
	genDoc := &types.GenesisDoc{ChainID: "executed-block-test", InitialHeight: 1}
	router, err := p2p.NewGigaFullnodeRouter(&p2p.GigaRouterCommonConfig{
		App: proxy, AppHashBuilder: stubAppHashBuilder{}, PersistentStateDir: t.TempDir(), DialInterval: time.Second,
	}, atypes.NodeSecretKeyFromED25519(ed25519.TestSecretKey(utils.GenBytes(rng, 32))), state, newTestSigner(1, 0))
	require.NoError(t, err)
	receipts := &blockReceiptStore{MemoryReceiptStore: evmonly.NewMemoryReceiptStore()}
	backend := GigaRPCBackend{Proxy: proxy, Router: router.Common(), GenDoc: genDoc, Receipts: receipts}
	header := abevm.EvmBlockHeader{Height: 1, GasLimit: 30_000_000, TxRoot: common.Hash{1}, Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(qc.Header().Timestamp()))}
	require.NoError(t, receipts.SetBlock(t.Context(), header, uint64(len(raw[2])+len(raw[1])), []receipttypes.ReceiptRecord{
		{TxHash: hashes[0], Receipt: &evmtypes.Receipt{BlockNumber: 1}},
		{TxHash: hashes[1], Receipt: &evmtypes.Receipt{BlockNumber: 1, TransactionIndex: 1}},
	}))
	require.Equal(t, abevm.EvmHeight(1), backend.EvmBlockNumber().Load())
	invalid, err := backend.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](0))
	require.ErrorIs(t, err, abevm.ErrPruned)
	require.False(t, invalid.IsPresent())
	future, err := backend.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](2))
	require.NoError(t, err)
	require.False(t, future.IsPresent())
	for _, roadHash := range []common.Hash{common.Hash(qc.Header().Hash()), common.Hash(nextQC.Header().Hash())} {
		unknown, err := backend.BlockByHash(t.Context(), roadHash)
		require.NoError(t, err)
		require.False(t, unknown.IsPresent(), "RoadBlock hashes are not EVM block hashes")
	}
	want := &abevm.EvmBlock{EvmBlockHeader: header, Txs: []abevm.RawTx{raw[2], raw[1]}}
	byNumber, err := backend.BlockByNumber(t.Context(), utils.Some(header.Height))
	require.NoError(t, err)
	require.Equal(t, want, byNumber.OrPanic("block by height"))
	latest, err := backend.BlockByNumber(t.Context(), utils.None[abevm.EvmHeight]())
	require.NoError(t, err)
	require.Equal(t, want, latest.OrPanic("latest block"))
	byHash, err := backend.BlockByHash(t.Context(), header.Hash())
	require.NoError(t, err)
	require.Equal(t, want, byHash.OrPanic("block by hash"))

	summary, err := backend.BlockHeaderWithTxHashesByNumber(t.Context(), utils.Some(header.Height))
	require.NoError(t, err)
	require.Equal(t, receiptdb.EvmBlockHeaderWithTxHashes{
		EvmBlockHeader: header, TxHashes: hashes, TxBytes: uint64(len(raw[2]) + len(raw[1])),
	}, summary.OrPanic("indexed block"))
	summaryByHash, err := backend.BlockHeaderWithTxHashesByHash(t.Context(), header.Hash())
	require.NoError(t, err)
	require.Equal(t, summary, summaryByHash)

	receiptErr := errors.New("receipt store failure")
	receipts.txHashesErr = receiptErr
	byHeight, err := backend.HeaderByNumber(t.Context(), utils.Some(header.Height))
	require.NoError(t, err)
	require.Equal(t, header, byHeight.OrPanic("header by height"))
	headerByHash, err := backend.HeaderByHash(t.Context(), header.Hash())
	require.NoError(t, err)
	require.Equal(t, header, headerByHash.OrPanic("header by hash"))
	count, err := backend.BlockTxCountByNumber(t.Context(), utils.Some(header.Height))
	require.NoError(t, err)
	require.Equal(t, uint(2), count.OrPanic("indexed transaction count"))
	countByHash, err := backend.BlockTxCountByHash(t.Context(), header.Hash())
	require.NoError(t, err)
	require.Equal(t, count, countByHash)
	_, err = backend.BlockByNumber(t.Context(), utils.Some(header.Height))
	require.ErrorIs(t, err, receiptErr)
	_, err = backend.BlockByHash(t.Context(), header.Hash())
	require.ErrorIs(t, err, receiptErr)
}

// testArchive is an archive holding blocks, or failing every read with err when it is set. reads counts the
// reads it served.
type testArchive struct {
	archive.ArchivalReader
	blocks []*archive.Block
	logs   []*ethtypes.Log
	err    error
	reads  int
}

func (a *testArchive) BlockByNumber(_ context.Context, number abevm.EvmHeight) (*archive.Block, error) {
	return a.find(func(b *archive.Block) bool { return b.Number == number })
}

func (a *testArchive) BlockByHash(_ context.Context, hash common.Hash) (*archive.Block, error) {
	return a.find(func(b *archive.Block) bool { return b.Hash == hash })
}

// find returns the block that match selects.
func (a *testArchive) find(match func(*archive.Block) bool) (*archive.Block, error) {
	a.reads++
	if a.err != nil {
		return nil, a.err
	}
	for _, b := range a.blocks {
		if match(b) {
			return b, nil
		}
	}
	return nil, archive.ErrNotFound
}

func (a *testArchive) BlockHeader(ctx context.Context, height abevm.EvmHeight) (*archive.Block, error) {
	return a.BlockByNumber(ctx, height)
}

func (a *testArchive) FilterLogs(_ context.Context, from, to uint64, _ filters.FilterCriteria, yield func(*ethtypes.Log) error) error {
	for _, log := range a.logs {
		if log.BlockNumber >= from && log.BlockNumber <= to {
			if err := yield(log); err != nil {
				return err
			}
		}
	}
	return nil
}

func TestGigaBlocksThisNodeNoLongerHoldsAreReadFromTheArchive(t *testing.T) {
	tx := ethtypes.NewTx(&ethtypes.DynamicFeeTx{Nonce: 7, Gas: 21_000})
	raw := utils.OrPanic1(tx.MarshalBinary())
	log := &ethtypes.Log{BlockNumber: 1, Address: common.Address{1}, Topics: []common.Hash{{2}}}
	app := &blockTransactionsApp{}
	header := abevm.EvmBlockHeader{
		Height: 1, ParentHash: common.Hash{0xa0}, Timestamp: 1_700_000_000_123_456_789,
		GasLimit: 30_000_000, GasUsed: 21_000, BaseFee: *uint256.NewInt(7),
		LogsBloom: ethtypes.CreateBloom(&ethtypes.Receipt{Logs: []*ethtypes.Log{log}}),
		TxRoot:    ethtypes.DeriveSha(ethtypes.Transactions{tx}, trie.NewStackTrie(nil)),
	}
	archived := &archive.Block{
		Number: header.Height, Hash: header.Hash(), ParentHash: header.ParentHash, UnixNano: header.Timestamp,
		GasLimit: header.GasLimit, GasUsed: header.GasUsed, BaseFee: header.BaseFee.ToBig(), Txs: [][]byte{raw},
	}
	ahead := &archive.Block{Number: 2, Hash: common.Hash{0xa2}, BaseFee: new(big.Int)}
	history := &testArchive{blocks: []*archive.Block{archived, ahead}, logs: []*ethtypes.Log{log}}
	backend := GigaRPCBackend{Proxy: abevm.NewProxy(app), Archive: history}
	want := &abevm.EvmBlock{EvmBlockHeader: header, Txs: []abevm.RawTx{raw}}
	byNumber, err := backend.BlockByNumber(t.Context(), utils.Some(header.Height))
	require.NoError(t, err)
	require.Equal(t, want, byNumber.OrPanic("archived block by number"))
	byHash, err := backend.BlockByHash(t.Context(), header.Hash())
	require.NoError(t, err)
	require.Equal(t, want, byHash.OrPanic("archived block by hash"))
	headerByHash, err := backend.HeaderByHash(t.Context(), header.Hash())
	require.NoError(t, err)
	require.Equal(t, header, headerByHash.OrPanic("archived header by hash"))
	reads := history.reads
	summary, err := backend.BlockHeaderWithTxHashesByNumber(t.Context(), utils.Some(header.Height))
	require.NoError(t, err)
	require.Equal(t, receiptdb.EvmBlockHeaderWithTxHashes{
		EvmBlockHeader: header, TxHashes: []common.Hash{tx.Hash()}, TxBytes: uint64(len(raw)),
	}, summary.OrPanic("archived block summary"))
	require.Equal(t, reads+1, history.reads, "the archived block provides the header and transaction hashes in one read")
	summaryByHash, err := backend.BlockHeaderWithTxHashesByHash(t.Context(), header.Hash())
	require.NoError(t, err)
	require.Equal(t, summary, summaryByHash)
	require.Equal(t, reads+2, history.reads)
	count, err := backend.BlockTxCountByNumber(t.Context(), utils.Some(header.Height))
	require.NoError(t, err)
	require.Equal(t, uint(1), count.OrPanic("archived transaction count"))
	require.Equal(t, reads+3, history.reads)
	countByHash, err := backend.BlockTxCountByHash(t.Context(), header.Hash())
	require.NoError(t, err)
	require.Equal(t, count, countByHash)
	require.Equal(t, reads+4, history.reads)

	legacyHash := common.Hash{0xee}
	archived.Hash = legacyHash
	unknown, err := backend.BlockByHash(t.Context(), legacyHash)
	require.NoError(t, err)
	require.False(t, unknown.IsPresent())
	aboveHead, err := backend.BlockByHash(t.Context(), ahead.Hash)
	require.NoError(t, err)
	require.False(t, aboveHead.IsPresent())

	history.blocks = nil
	latest := utils.None[abevm.EvmHeight]()
	_, err = backend.BlockByNumber(t.Context(), latest)
	require.ErrorIs(t, err, abevm.ErrPruned)
	pruned, ok := errors.AsType[*abapp.PrunedError](err)
	require.True(t, ok)
	require.Equal(t, header.Height, pruned.Height)
	_, err = backend.BlockTxCountByNumber(t.Context(), latest)
	pruned, ok = errors.AsType[*abapp.PrunedError](err)
	require.True(t, ok)
	require.Equal(t, header.Height, pruned.Height)
	_, err = backend.BlockHeaderWithTxHashesByNumber(t.Context(), latest)
	pruned, ok = errors.AsType[*abapp.PrunedError](err)
	require.True(t, ok)
	require.Equal(t, header.Height, pruned.Height)
	history.err = errors.New("archive unreachable")
	_, err = backend.BlockByNumber(t.Context(), utils.Some(header.Height))
	require.ErrorIs(t, err, history.err)
	_, err = backend.BlockByHash(t.Context(), header.Hash())
	require.ErrorIs(t, err, history.err)
}
