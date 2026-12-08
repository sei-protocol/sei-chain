package p2p

import (
	"math/big"
	"net/url"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	ethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/producer"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

type gigaEvmTestFixture struct {
	Proxy  *abevm.Proxy
	Router *GigaRouterCommon
	common *GigaRouterCommon
	// keys are the secret keys of the committee validators.
	keys []atypes.SecretKey
}

type evmStateApp struct{ abevm.Application }

func (a evmStateApp) EvmChainID() uint64 { return 1 }

func (a evmStateApp) LastBlockHeight() int64                       { return 17 }
func (a evmStateApp) EvmNonce(common.Address) uint64               { return 3 }
func (a evmStateApp) EvmCommittedNonce(addr common.Address) uint64 { return a.EvmNonce(addr) }

func signedEVMStateTestTx(t *testing.T, gas uint64) *ethtypes.Transaction {
	t.Helper()
	return signEVMStateTestTx(t, ethtypes.NewTx(&ethtypes.LegacyTx{Nonce: 3, Gas: gas}), ethtypes.LatestSignerForChainID(big.NewInt(1)))
}

func signEVMStateTestTx(t *testing.T, tx *ethtypes.Transaction, signer ethtypes.Signer) *ethtypes.Transaction {
	t.Helper()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	signed, err := ethtypes.SignTx(tx, signer, key)
	require.NoError(t, err)
	return signed
}

// senderCacheApp records the cached sender delivered to admission.
type senderCacheApp struct {
	evmStateApp
	sender   utils.Option[common.Address]
	checkErr utils.Option[error]
}

func (a *senderCacheApp) CheckTx(tx abevm.EvmTx) (abevm.CheckTxResp, error) {
	a.sender = utils.Some(tx.Sender())
	if err, ok := a.checkErr.Get(); ok {
		return abevm.CheckTxResp{}, err
	}
	return abevm.CheckTxResp{CommittedNonce: a.EvmNonce(tx.Sender())}, nil
}

type broadcastEVMApp struct{ abevm.Application }

func (broadcastEVMApp) LastBlockHeight() int64 { return 0 }

// EvmNonce is the nonce the producer reports before its mempool is running.
func (broadcastEVMApp) EvmNonce(common.Address) uint64 { return 7 }

func newAutobahnBroadcastEnv(t *testing.T, rng utils.Rng) *gigaEvmTestFixture {
	t.Helper()
	return newAutobahnEnv(t, rng, true)
}

func newAutobahnFullnodeEnv(t *testing.T, rng utils.Rng) *gigaEvmTestFixture {
	t.Helper()
	return newAutobahnEnv(t, rng, false)
}

func newAutobahnEnv(t *testing.T, rng utils.Rng, validator bool) *gigaEvmTestFixture {
	t.Helper()
	return newAutobahnEnvWithApp(t, rng, validator, abevm.NewProxy(broadcastEVMApp{}))
}

func newAutobahnEnvWithApp(t *testing.T, rng utils.Rng, validator bool, app *abevm.Proxy) *gigaEvmTestFixture {
	t.Helper()
	return newAutobahnEnvWithSigner(t, rng, validator, app, newTestSigner(app.EvmChainID(), 0))
}

func newAutobahnProxyEnv(t *testing.T, rng utils.Rng, validator bool, client *ethrpc.Client) *gigaEvmTestFixture {
	t.Helper()
	app := abevm.NewProxy(broadcastEVMApp{})
	env := newAutobahnEnvWithApp(t, rng, validator, app)
	env.setEvmProxy(client)
	return env
}

// setEvmProxy registers client as the EVM RPC client of every committee member.
func (env *gigaEvmTestFixture) setEvmProxy(client *ethrpc.Client) {
	committee := env.common.data.Anchor().Load().NextHeightEpoch().Committee()
	for proxies := range env.common.proxies.Lock() {
		for lane := range committee.Lanes().All() {
			proxies[lane.Validator] = newLaneClient(lane.Validator, client)
		}
	}
}

func newAutobahnEnvWithSigner(t *testing.T, rng utils.Rng, validator bool, app *abevm.Proxy, signer *abevm.Signer) *gigaEvmTestFixture {
	t.Helper()
	return newAutobahnEnvWithCommittee(t, rng, validator, app, signer, 1)
}

// newAutobahnEnvWithCommittee returns a router fixture over a genesis committee
// of n validators. A validator router runs as the first of them.
func newAutobahnEnvWithCommittee(t *testing.T, rng utils.Rng, validator bool, app *abevm.Proxy, signer *abevm.Signer, n int) *gigaEvmTestFixture {
	t.Helper()
	committee, keys := atypes.GenCommittee(rng, n)
	valKey := keys[0]
	nodeKey := NodeSecretKey(ed25519.TestSecretKey(utils.GenBytes(rng, 32)))
	genDoc := &types.GenesisDoc{
		ChainID:         "rpc-autobahn",
		InitialHeight:   1,
		GenesisTime:     time.Now(),
		ConsensusParams: types.DefaultConsensusParams(),
	}
	require.NoError(t, genDoc.ValidateAndComplete())
	addrs := map[atypes.PublicKey]GigaNodeAddr{
		valKey.Public(): {
			Key:      nodeKey.Public(),
			HostPort: tcp.HostPort{Hostname: "127.0.0.1", Port: 26657},
		},
	}
	for _, key := range keys[1:] {
		addrs[key.Public()] = GigaNodeAddr{
			Key:      makeKey(rng).Public(),
			HostPort: tcp.HostPort{Hostname: "127.0.0.1", Port: 26657},
		}
	}
	blockStore := blockstore.NewTestStore(t)
	t.Cleanup(func() { require.NoError(t, blockStore.Close()) })
	commonCfg := GigaRouterCommonConfig{
		DialInterval:       time.Second,
		ValidatorAddrs:     addrs,
		PersistentStateDir: t.TempDir(),
		App:                app,
		AppHashBuilder:     newManualAppHashBuilder(),
	}
	registry, err := epoch.TestGenesisRegistry(committee, atypes.RoadHeight(genDoc.InitialHeight), epoch.DefaultEpochLength)
	require.NoError(t, err)
	dataState, err := BuildDataState(&commonCfg, blockStore, abevm.TestEpochApp(registry), genDoc.GenesisTime)
	require.NoError(t, err)
	var giga GigaRouter
	var common *GigaRouterCommon
	if validator {
		router, err := NewGigaValidatorRouter(&GigaValidatorConfig{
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
		t.Cleanup(func() { require.NoError(t, router.consensus.Close()) })
		require.True(t, router.mempool.IsPresent(), "validator GigaRouter must expose a mempool so a regression would wait, not take the fullnode shortcut")
		giga = router
		common = router.GigaRouterCommon
	} else {
		router, err := NewGigaFullnodeRouter(&commonCfg, nodeKey, dataState, signer)
		require.NoError(t, err)
		require.False(t, router.mempool.IsPresent())
		giga = router
		common = router.GigaRouterCommon
	}
	return &gigaEvmTestFixture{Proxy: app, Router: giga.Common(), common: common, keys: keys}
}

func (broadcastEVMApp) EvmChainID() uint64 { return 1 }
