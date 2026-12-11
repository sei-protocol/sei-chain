package core

import (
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

type blockTransactionsApp struct{ abapp.Application }

func (*blockTransactionsApp) EvmChainID() abevm.ChainID { return 1 }

func TestGigaEnvironmentFetchesTransactionsByRoadHeightAndHash(t *testing.T) {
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
	app := &blockTransactionsApp{}
	proxy := abapp.NewProxy(app)
	genDoc := &types.GenesisDoc{ChainID: "executed-block-test", InitialHeight: 1}
	router, err := p2p.NewGigaFullnodeRouter(&p2p.GigaRouterCommonConfig{
		App: proxy, AppHashBuilder: stubAppHashBuilder{}, PersistentStateDir: t.TempDir(), DialInterval: time.Second,
	}, p2p.NodeSecretKey(ed25519.TestSecretKey(utils.GenBytes(rng, 32))), state, newTestSigner(1, 0))
	require.NoError(t, err)
	env := &GigaEnvironment{Proxy: proxy, Router: router.Common(), GenDoc: genDoc}
	hashes := []common.Hash{crypto.Keccak256Hash(raw[2]), crypto.Keccak256Hash(raw[1])}
	fetched, err := env.EvmTransactions(t.Context(), nextQC.Height(), hashes)
	require.NoError(t, err)
	require.Equal(t, []abevm.RawTx{raw[2], raw[1]}, fetched)
	empty, err := env.EvmTransactions(t.Context(), math.MaxUint64, nil)
	require.NoError(t, err)
	require.Empty(t, empty)
	_, err = env.EvmTransactions(t.Context(), qc.Height(), []common.Hash{{0xff}})
	require.Error(t, err)
}
