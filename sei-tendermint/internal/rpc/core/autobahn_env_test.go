package core

import (
	"context"
	"net/url"
	"testing"
	"time"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/apphash"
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

type stubAppHashBuilder struct{}

func (stubAppHashBuilder) ReportBlockHash(context.Context, abevm.RoadHeight, common.Hash) error {
	return nil
}
func (stubAppHashBuilder) ReportStateHash(context.Context, abevm.RoadHeight, [32]byte, map[string][]byte) error {
	return nil
}
func (stubAppHashBuilder) ReportBUDHash(context.Context, abevm.RoadHeight, [32]byte) error {
	return nil
}
func (stubAppHashBuilder) ReportReceiptHash(context.Context, abevm.RoadHeight, apphash.ReceiptHash) error {
	return nil
}
func (stubAppHashBuilder) SetupComplete(context.Context, abevm.RoadHeight) error { return nil }
func (stubAppHashBuilder) GetAppHash(ctx context.Context, _ abevm.RoadHeight) (*apphash.AppHashData, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (stubAppHashBuilder) Flush(context.Context) error { return nil }
func (stubAppHashBuilder) Bounds() (abevm.RoadHeight, abevm.RoadHeight, bool, error) {
	return 0, 0, false, nil
}
func (stubAppHashBuilder) Close() error { return nil }

type broadcastEVMApp struct{ abapp.Application }

func (broadcastEVMApp) LastBlockHeight() atypes.RoadHeight { return 0 }
func (broadcastEVMApp) EvmBlockNumber() utils.AtomicRecv[abevm.EvmHeight] {
	head := utils.NewAtomicSend[abevm.EvmHeight](0)
	return head.Subscribe()
}

// EvmNonce is the nonce the producer reports before its mempool is running.
func (broadcastEVMApp) EvmNonce(common.Address) uint64 { return 7 }

func newAutobahnBroadcastEnv(t *testing.T) *GigaEnvironment {
	t.Helper()
	return newAutobahnEnv(t, true)
}

func newAutobahnFullnodeEnv(t *testing.T) *GigaEnvironment {
	t.Helper()
	return newAutobahnEnv(t, false)
}

func newAutobahnEnv(t *testing.T, validator bool) *GigaEnvironment {
	t.Helper()
	return newAutobahnEnvWithApp(t, validator, abapp.NewProxy(broadcastEVMApp{}))
}

func newAutobahnEnvWithApp(t *testing.T, validator bool, app *abapp.Proxy) *GigaEnvironment {
	t.Helper()
	return newAutobahnEnvWithSigner(t, validator, app, newTestSigner(app.EvmChainID(), 0))
}

func newAutobahnEnvWithSigner(t *testing.T, validator bool, app *abapp.Proxy, signer *abevm.Signer) *GigaEnvironment {
	t.Helper()
	rng := utils.TestRng()
	committee, keys := atypes.GenCommittee(rng, 1)
	valKey := keys[0]
	nodeKey := p2p.NodeSecretKey(ed25519.TestSecretKey(utils.GenBytes(rng, 32)))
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
	registry, err := epoch.TestGenesisRegistry(committee, atypes.RoadHeight(genDoc.InitialHeight), epoch.DefaultEpochLength)
	require.NoError(t, err)
	dataState, err := p2p.BuildDataState(&commonCfg, blockStore, abapp.TestEpochApp(registry), genDoc.GenesisTime)
	require.NoError(t, err)
	var giga p2p.GigaRouter
	if validator {
		router, err := p2p.NewGigaValidatorRouter(&p2p.GigaValidatorConfig{
			EVMRPC:                 url.URL{Scheme: "ws", Host: "127.0.0.1:8546"},
			GigaRouterCommonConfig: commonCfg,
			ValidatorKey:           valKey,
			ViewTimeout:            func(atypes.View) time.Duration { return time.Hour },
			ProposalTimeout:        time.Hour,
			MinRoadBlockInterval:   50 * time.Millisecond,
			Producer: &producer.Config{
				MaxGasWantedPerBlock:    1,
				MaxGasEstimatedPerBlock: 1,
				MaxTxsPerBlock:          1,
				BlockInterval:           time.Second,
			},
		}, nodeKey, dataState, signer)
		require.NoError(t, err)
		giga = router
	} else {
		router, err := p2p.NewGigaFullnodeRouter(&commonCfg, nodeKey, dataState, signer)
		require.NoError(t, err)
		giga = router
	}
	return &GigaEnvironment{
		Proxy:  app,
		GenDoc: genDoc,
		Router: giga.Common(),
	}
}

func (broadcastEVMApp) EvmChainID() abevm.ChainID { return 1 }
