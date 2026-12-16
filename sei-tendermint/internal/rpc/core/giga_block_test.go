package core

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

type blockTransactionsApp struct {
	abevm.Application
	hashes    []common.Hash
	err       error
	gotHeight int64
	missing   bool
}

func (*blockTransactionsApp) EvmChainID() uint64     { return 1 }
func (*blockTransactionsApp) LastBlockHeight() int64 { return 2 }
func (*blockTransactionsApp) EvmBlockNumber() utils.AtomicRecv[abevm.EvmHeight] {
	head := utils.NewAtomicSend[abevm.EvmHeight](1)
	return head.Subscribe()
}
func (a *blockTransactionsApp) EvmBlockTxHashes(height abevm.EvmHeight) (utils.Option[[]common.Hash], error) {
	a.gotHeight = utils.Clamp[int64](height)
	if a.missing || height > a.EvmBlockNumber().Load() {
		return utils.None[[]common.Hash](), nil
	}
	return utils.Some(a.hashes), a.err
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
	app := &blockTransactionsApp{hashes: []common.Hash{crypto.Keccak256Hash(raw[2]), crypto.Keccak256Hash(raw[1])}}
	proxy := abevm.NewProxy(app)
	genDoc := &types.GenesisDoc{ChainID: "executed-block-test", InitialHeight: 1}
	router, err := p2p.NewGigaFullnodeRouter(&p2p.GigaRouterCommonConfig{
		App: proxy, AppHashBuilder: stubAppHashBuilder{}, PersistentStateDir: t.TempDir(), DialInterval: time.Second,
	}, atypes.NodeSecretKeyFromED25519(ed25519.TestSecretKey(utils.GenBytes(rng, 32))), state, newTestSigner(1, 0))
	require.NoError(t, err)
	env := &GigaEnvironment{Proxy: proxy, Router: router.Common(), GenDoc: genDoc}
	require.Equal(t, abevm.EvmHeight(1), env.EvmBlockNumber().Load())
	require.Equal(t, int64(2), env.LastBlockHeight())
	invalid, err := env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](0), true)
	require.ErrorIs(t, err, abevm.ErrPruned)
	require.False(t, invalid.IsPresent())
	future, err := env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](2), true)
	require.NoError(t, err)
	require.False(t, future.IsPresent())
	// A finalized road block remains unavailable by hash until its EVM execution is indexed.
	futureHash, err := env.BlockByHash(t.Context(), common.Hash(nextQC.Header().Hash()), true)
	require.NoError(t, err)
	require.False(t, futureHash.IsPresent())
	for _, height := range []int64{0, 2} {
		found, err := router.Common().BlockByNumber(t.Context(), utils.Some(abevm.EvmHeight(height)), true)
		if height == 0 {
			require.ErrorIs(t, err, abevm.ErrPruned)
		} else {
			require.NoError(t, err)
		}
		require.False(t, found.IsPresent())
	}

	found, err := env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](1), true)
	require.NoError(t, err)
	byNumber := found.OrPanic("finalized block")
	require.Equal(t, []abevm.RawTx{raw[2], raw[1]}, byNumber.Txs)
	require.Equal(t, int64(1), app.gotHeight)
	require.Equal(t, common.Hash(qc.Header().Hash()), byNumber.Hash)
	require.Equal(t, qc.Header().Timestamp().UTC(), byNumber.Timestamp.ToTime())
	latest, err := env.BlockByNumber(t.Context(), utils.None[abevm.EvmHeight](), true)
	require.NoError(t, err)
	require.Equal(t, byNumber, latest.OrPanic("latest block"))
	byHash, err := env.BlockByHash(t.Context(), byNumber.Hash, true)
	require.NoError(t, err)
	require.Equal(t, byNumber, byHash.OrPanic("known block"))

	app.hashes = []common.Hash{}
	empty, err := env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](1), true)
	require.NoError(t, err)
	require.Empty(t, empty.OrPanic("empty block").Txs)
	app.hashes = []common.Hash{{0xff}}
	_, err = env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](1), true)
	require.Error(t, err)
	app.missing = true
	missing, err := env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](1), true)
	require.NoError(t, err)
	require.False(t, missing.IsPresent())
	missing, err = env.BlockByHash(t.Context(), byNumber.Hash, true)
	require.NoError(t, err)
	require.False(t, missing.IsPresent())
	app.missing = false
	app.err = errors.New("receipt store failure")
	_, err = env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](1), true)
	require.ErrorIs(t, err, app.err)
	_, err = env.BlockByHash(t.Context(), byNumber.Hash, true)
	require.ErrorIs(t, err, app.err)
	unknown, err := env.BlockByHash(t.Context(), common.Hash{}, true)
	require.NoError(t, err)
	require.False(t, unknown.IsPresent())
}

// testArchive is an archive holding blocks, or failing every read with err when it is set. reads counts the
// reads it served.
type testArchive struct {
	archive.ArchivalReader
	blocks []*archive.Block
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

// newArchiveTestEnv returns an environment over app and history whose node holds road block 1, which carries
// raw, and that block's hash.
func newArchiveTestEnv(t *testing.T, app abevm.Application, raw []byte, history archive.ArchivalReader) (*GigaEnvironment, common.Hash) {
	t.Helper()
	rng := utils.TestRng()
	committee, keys := atypes.GenCommittee(rng, 1)
	registry, err := epoch.TestGenesisRegistry(committee, 1, atypes.DefaultEpochParams().EpochLength())
	require.NoError(t, err)
	ep, err := registry.Snapshot().Epoch(0)
	require.NoError(t, err)
	payload := utils.OrPanic1((atypes.PayloadBuilder{CreatedAt: time.Unix(1, 0), Txs: [][]byte{raw}}).Build())
	qc, blocks := data.TestCommitQCWithPayload(rng, ep, keys, utils.None[*atypes.CommitQC](), func() *atypes.Payload { return payload })
	state, err := data.NewState(&data.Config{App: abevm.TestEpochApp(registry), GenesisTimestamp: time.Unix(1, 0)}, blockstore.NewTestStore(t))
	require.NoError(t, err)
	require.NoError(t, state.PushPartialBlock(t.Context(), qc, data.TestBlockMap(blocks)))
	proxy := abevm.NewProxy(app)
	router, err := p2p.NewGigaFullnodeRouter(&p2p.GigaRouterCommonConfig{
		App: proxy, AppHashBuilder: stubAppHashBuilder{}, PersistentStateDir: t.TempDir(), DialInterval: time.Second,
	}, atypes.NodeSecretKeyFromED25519(ed25519.TestSecretKey(utils.GenBytes(rng, 32))), state, newTestSigner(1, 0))
	require.NoError(t, err)
	env := &GigaEnvironment{
		Proxy:   proxy,
		Router:  router.Common(),
		GenDoc:  &types.GenesisDoc{ChainID: "archive-block-test", InitialHeight: 1},
		Archive: history,
	}
	return env, common.Hash(qc.Header().Hash())
}

func TestGigaBlocksThisNodeNoLongerHoldsAreReadFromTheArchive(t *testing.T) {
	raw := utils.OrPanic1(ethtypes.NewTx(&ethtypes.LegacyTx{Nonce: 7}).MarshalBinary())
	// The node has executed block 1 and no block after it.
	app := &blockTransactionsApp{hashes: []common.Hash{crypto.Keccak256Hash(raw)}}
	history := &testArchive{}
	env, hash := newArchiveTestEnv(t, app, raw, history)
	archived := &archive.Block{Number: 1, Hash: hash, ParentHash: common.Hash{0xa0}, UnixNano: 1_700_000_000_123_456_789,
		GasUsed: 21_000, BaseFee: big.NewInt(7), Txs: [][]byte{raw}}
	// The archive holds block 2 as well, as it does when a restarted node executes again blocks it holds.
	ahead := &archive.Block{Number: 2, Hash: common.Hash{0xa2}, BaseFee: new(big.Int)}
	history.blocks = []*archive.Block{archived, ahead}

	held, err := env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](1), true)
	require.NoError(t, err)
	require.Equal(t, hash, held.OrPanic("held block").Hash)
	future, err := env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](2), true)
	require.NoError(t, err)
	require.False(t, future.IsPresent())
	_, err = env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](0), true)
	require.ErrorIs(t, err, abevm.ErrPruned)
	require.Zero(t, history.reads, "held, future and non-positive heights are not read from the archive")

	// The node no longer holds block 1.
	app.err = &abevm.PrunedError{Height: 1}
	want := &abevm.EvmBlock{
		EvmBlockHeader: abevm.EvmBlockHeader{
			ParentHash: archived.ParentHash,
			Height:     1,
			Timestamp:  utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(0, 1_700_000_000_123_456_789))),
		},
		Hash:     hash,
		TxHashes: []common.Hash{abevm.RawTx(raw).Hash()},
		Txs:      []abevm.RawTx{raw},
	}
	byNumber, err := env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](1), true)
	require.NoError(t, err)
	require.Equal(t, want, byNumber.OrPanic("archived block by number"))
	byHash, err := env.BlockByHash(t.Context(), hash, true)
	require.NoError(t, err)
	require.Equal(t, want, byHash.OrPanic("archived block by hash"))

	unknown, err := env.BlockByHash(t.Context(), common.Hash{0xee}, true)
	require.NoError(t, err)
	require.False(t, unknown.IsPresent(), "a hash neither holds")
	aboveHead, err := env.BlockByHash(t.Context(), ahead.Hash, true)
	require.NoError(t, err)
	require.False(t, aboveHead.IsPresent(), "an archived block above the node's committed head")

	history.blocks = nil
	_, err = env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](1), true)
	require.ErrorIs(t, err, abevm.ErrPruned, "a block neither holds")
	_, err = env.BlockByHash(t.Context(), hash, true)
	require.ErrorIs(t, err, abevm.ErrPruned, "a block by hash neither holds")

	history.err = errors.New("archive unreachable")
	_, err = env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](1), true)
	require.ErrorIs(t, err, history.err)
	require.False(t, errors.Is(err, abevm.ErrPruned), "a failed archive read is not reported as pruned")
	_, err = env.BlockByHash(t.Context(), common.Hash{0xee}, true)
	require.ErrorIs(t, err, history.err)
}
