package core

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/consensus"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/giga/apphash/builder"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/producer"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// stubAppHashBuilder is an app hash builder that never makes an app hash available.
// It implements only ReportBlockHash and GetAppHash, the methods the executor and
// the router call.
type stubAppHashBuilder struct{ builder.AppHashBuilder }

func (stubAppHashBuilder) ReportBlockHash(context.Context, abevm.EvmHeight, [32]byte) error {
	return nil
}
func (stubAppHashBuilder) GetAppHash(ctx context.Context, _ abevm.EvmHeight) (*apphash.AppHashData, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

type broadcastEVMApp struct{ abevm.Application }

func (broadcastEVMApp) LastBlockHeight() int64 { return 0 }
func (broadcastEVMApp) EvmBlockNumber() utils.AtomicRecv[abevm.EvmHeight] {
	head := utils.NewAtomicSend[abevm.EvmHeight](0)
	return head.Subscribe()
}

// EvmNonce is the nonce the producer reports before its mempool is running.
func (broadcastEVMApp) EvmNonce(common.Address) uint64 { return 7 }

func newAutobahnBroadcastBackend(t *testing.T) *GigaRPCBackend {
	t.Helper()
	return newAutobahnBackend(t, true)
}

func newAutobahnFullnodeBackend(t *testing.T) *GigaRPCBackend {
	t.Helper()
	return newAutobahnBackend(t, false)
}

func newAutobahnBackend(t *testing.T, validator bool) *GigaRPCBackend {
	t.Helper()
	return newAutobahnBackendWithApp(t, validator, abevm.NewProxy(broadcastEVMApp{}))
}

func newAutobahnBackendWithApp(t *testing.T, validator bool, app *abevm.Proxy) *GigaRPCBackend {
	t.Helper()
	return newAutobahnBackendWithSigner(t, validator, app, newTestSigner(app.EvmChainID(), 0))
}

func newAutobahnBackendWithSigner(t *testing.T, validator bool, app *abevm.Proxy, signer *abevm.Signer) *GigaRPCBackend {
	t.Helper()
	rng := utils.TestRng()
	committee, keys := atypes.GenCommittee(rng, 1)
	valKey := keys[0]
	nodeKey := atypes.NodeSecretKeyFromED25519(ed25519.TestSecretKey(utils.GenBytes(rng, 32)))
	genDoc := &types.GenesisDoc{
		ChainID:         "rpc-autobahn",
		InitialHeight:   1,
		GenesisTime:     time.Now(),
		ConsensusParams: types.DefaultConsensusParams(),
	}
	require.NoError(t, genDoc.ValidateAndComplete())
	addrs := map[atypes.PublicKey]atypes.ValidatorAddr{
		valKey.Public(): {
			NodeKey:  nodeKey.Public(),
			HostPort: tcp.HostPort{Hostname: "127.0.0.1", Port: 26657},
		},
	}
	blockStore := blockstore.NewTestStore(t)
	t.Cleanup(func() { require.NoError(t, blockStore.Close()) })
	commonCfg := p2p.GigaRouterCommonConfig{
		DialInterval:       time.Second,
		ValidatorAddrs:     addrs,
		PersistentStateDir: t.TempDir(),
		App:                app,
		AppHashBuilder:     stubAppHashBuilder{},
	}
	registry, err := epoch.TestGenesisRegistry(committee, atypes.RoadHeight(genDoc.InitialHeight), atypes.DefaultEpochParams().EpochLength())
	require.NoError(t, err)
	dataState, err := p2p.BuildDataState(&commonCfg, blockStore, abevm.TestEpochApp(registry), genDoc.GenesisTime)
	require.NoError(t, err)
	var giga p2p.GigaRouter
	if validator {
		router, err := p2p.NewGigaValidatorRouter(&p2p.GigaValidatorConfig{
			EVMRPC:                 url.URL{Scheme: "ws", Host: "127.0.0.1:8546"},
			GigaRouterCommonConfig: commonCfg,
			ValidatorKey:           valKey,
			ViewTimeout:            consensus.TestViewTimeout,

			Producer: &producer.Config{},
		}, nodeKey, dataState, signer)
		require.NoError(t, err)
		giga = router
	} else {
		router, err := p2p.NewGigaFullnodeRouter(&commonCfg, nodeKey, dataState, signer)
		require.NoError(t, err)
		giga = router
	}
	return &GigaRPCBackend{
		Proxy:  app,
		GenDoc: genDoc,
		Router: giga.Common(),
	}
}

func (broadcastEVMApp) EvmChainID() abevm.ChainID { return 1 }
