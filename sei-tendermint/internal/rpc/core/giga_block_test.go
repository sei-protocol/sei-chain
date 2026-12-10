package core

import (
	"errors"
	"math"
	"testing"
	"time"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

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
	abapp.Application
	hashes    []common.Hash
	err       error
	gotHeight int64
	missing   bool
}

func (*blockTransactionsApp) EvmChainID() abevm.ChainID          { return 1 }
func (*blockTransactionsApp) LastBlockHeight() atypes.RoadHeight { return 2 }
func (*blockTransactionsApp) EvmBlockNumber() utils.AtomicRecv[abevm.EvmHeight] {
	head := utils.NewAtomicSend[abevm.EvmHeight](1)
	return head.Subscribe()
}
func (a *blockTransactionsApp) EvmBlockTxHashes(height abevm.EvmHeight) (utils.Option[[]common.Hash], error) {
	a.gotHeight = int64(height)
	if a.missing || height > a.EvmBlockNumber().Load() {
		return utils.None[[]common.Hash](), nil
	}
	return utils.Some(a.hashes), a.err
}

func TestGigaBlocksUseExecutedTransactions(t *testing.T) {
	rng := utils.TestRng()
	committee, keys := atypes.GenCommittee(rng, 1)
	registry, err := epoch.TestGenesisRegistry(committee, 1, epoch.DefaultEpochLength)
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
	state, err := data.NewState(&data.Config{App: abapp.TestEpochApp(registry), GenesisTimestamp: time.Unix(1, 0)}, blockstore.NewTestStore(t))
	require.NoError(t, err)
	require.NoError(t, state.PushPartialBlock(t.Context(), qc, data.TestBlockMap(blocks)))
	nextQC, nextBlocks := data.TestCommitQCWithPayload(rng, ep, keys, utils.Some(qc.QC()), func() *atypes.Payload { return payload })
	require.NoError(t, state.PushPartialBlock(t.Context(), nextQC, data.TestBlockMap(nextBlocks)))
	app := &blockTransactionsApp{hashes: []common.Hash{crypto.Keccak256Hash(raw[2]), crypto.Keccak256Hash(raw[1])}}
	proxy := abapp.NewProxy(app)
	genDoc := &types.GenesisDoc{ChainID: "executed-block-test", InitialHeight: 1}
	router, err := p2p.NewGigaFullnodeRouter(&p2p.GigaRouterCommonConfig{
		App: proxy, AppHashBuilder: stubAppHashBuilder{}, PersistentStateDir: t.TempDir(), DialInterval: time.Second,
	}, p2p.NodeSecretKey(ed25519.TestSecretKey(utils.GenBytes(rng, 32))), state, newTestSigner(1, 0))
	require.NoError(t, err)
	env := &GigaEnvironment{Proxy: proxy, Router: router.Common(), GenDoc: genDoc}
	require.Equal(t, abevm.EvmHeight(1), env.EvmBlockNumber().Load())
	require.Equal(t, atypes.RoadHeight(2), env.LastBlockHeight())
	for _, height := range []abevm.EvmHeight{math.MaxInt64 + 1, 0} {
		found, err := env.BlockByNumber(t.Context(), utils.Some(height))
		require.ErrorIs(t, err, abevm.ErrPruned)
		require.False(t, found.IsPresent())
	}
	future, err := env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](2))
	require.NoError(t, err)
	require.False(t, future.IsPresent())
	// A finalized road block remains unavailable by hash until its EVM execution is indexed.
	futureHash, err := env.BlockByHash(t.Context(), common.Hash(nextQC.Header().Hash()))
	require.NoError(t, err)
	require.False(t, futureHash.IsPresent())
	for _, height := range []abevm.EvmHeight{0, 2} {
		found, err := router.Common().BlockByNumber(t.Context(), utils.Some(height))
		if height == 0 {
			require.ErrorIs(t, err, abevm.ErrPruned)
		} else {
			require.NoError(t, err)
		}
		require.False(t, found.IsPresent())
	}

	found, err := env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](1))
	require.NoError(t, err)
	byNumber := found.OrPanic("finalized block")
	require.Equal(t, []abevm.RawTx{raw[2], raw[1]}, byNumber.Txs)
	require.Equal(t, int64(1), app.gotHeight)
	require.Equal(t, common.Hash(qc.Header().Hash()), byNumber.Hash)
	require.Equal(t, qc.Header().Timestamp(), byNumber.Timestamp)
	latest, err := env.BlockByNumber(t.Context(), utils.None[abevm.EvmHeight]())
	require.NoError(t, err)
	require.Equal(t, byNumber, latest.OrPanic("latest block"))
	byHash, err := env.BlockByHash(t.Context(), byNumber.Hash)
	require.NoError(t, err)
	require.Equal(t, byNumber, byHash.OrPanic("known block"))

	app.hashes = []common.Hash{}
	empty, err := env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](1))
	require.NoError(t, err)
	require.Empty(t, empty.OrPanic("empty block").Txs)
	app.hashes = []common.Hash{{0xff}}
	_, err = env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](1))
	require.Error(t, err)
	app.missing = true
	missing, err := env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](1))
	require.NoError(t, err)
	require.False(t, missing.IsPresent())
	missing, err = env.BlockByHash(t.Context(), byNumber.Hash)
	require.NoError(t, err)
	require.False(t, missing.IsPresent())
	app.missing = false
	app.err = errors.New("receipt store failure")
	_, err = env.BlockByNumber(t.Context(), utils.Some[abevm.EvmHeight](1))
	require.ErrorIs(t, err, app.err)
	_, err = env.BlockByHash(t.Context(), byNumber.Hash)
	require.ErrorIs(t, err, app.err)
	unknown, err := env.BlockByHash(t.Context(), common.Hash{})
	require.NoError(t, err)
	require.False(t, unknown.IsPresent())
}
