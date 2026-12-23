package node

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"

	"github.com/stretchr/testify/assert"
	"golang.org/x/time/rate"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	ablockstore "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func makeTestNodeKey(seed []byte) types.NodeKey {
	return types.NodeKey(ed25519.TestSecretKey(seed))
}

func makeTestValidatorKey(seed []byte) atypes.SecretKey {
	return atypes.SecretKeyFromED25519(ed25519.TestSecretKey(seed))
}

func makeValidator(valSeed, nodeSeed []byte, address string) config.AutobahnValidator {
	valKey := atypes.SecretKeyFromED25519(ed25519.TestSecretKey(valSeed))
	nodeKey := atypes.NodeSecretKeyFromED25519(ed25519.TestSecretKey(nodeSeed))
	hp, err := tcp.ParseHostPort(address)
	if err != nil {
		panic(err)
	}
	return config.AutobahnValidator{
		ValidatorKey: valKey.Public(),
		NodeKey:      nodeKey.Public(),
		Address:      hp,
	}
}

func writeAutobahnConfig(t *testing.T, fc *config.AutobahnFileConfig) string {
	t.Helper()
	data, err := json.Marshal(fc)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "autobahn.json")
	require.NoError(t, os.WriteFile(path, data, 0644))
	return path
}

// testEVMChainID is the EVM chain ID that test genesis fixtures set.
const testEVMChainID = 713700

func defaultFileConfig(t testing.TB, validators []config.AutobahnValidator) *config.AutobahnFileConfig {
	return &config.AutobahnFileConfig{
		Validators:         validators,
		EVMRPC:             utils.Some(config.URL{URL: utils.OrPanic1(url.Parse("ws://localhost:8546"))}),
		PersistentStateDir: t.TempDir(),
		DialInterval:       jsonutil.Duration(10 * time.Second),
	}
}

// testGenesisMaxGas is the gas limit baked into the test genesis doc.
const testGenesisMaxGas int64 = 50_000_000

type setupEVMApp struct{ abevm.Application }

func makeTestGigaDeps() (*abevm.Proxy, *types.GenesisDoc) {
	app := abevm.NewProxy(setupEVMApp{})
	genDoc := &types.GenesisDoc{
		ChainID: "test-chain",
		// Nontrivial InitialHeight so any future code that assumes the
		// genesis height is 1 surfaces here.
		InitialHeight: 100,
		ConsensusParams: &types.ConsensusParams{
			Block: types.BlockParams{MaxGas: testGenesisMaxGas},
		},
		Autobahn: utils.Some(types.AutobahnParams{
			EVMChainID: utils.Some(jsonutil.Uint64(testEVMChainID)),
			EVMAlloc:   map[common.Address]types.EVMGenesisAccount{{0xf1}: stakingTestAccount(big.NewInt(1))},
			Validators: []types.AutobahnGenesisValidator{{ValidatorKey: makeTestValidatorKey([]byte("val-seed")).Public()}},
		}),
	}
	return app, genDoc
}

func TestLoadAutobahnFileConfig_IgnoresRemovedKeys(t *testing.T) {
	v1 := makeValidator([]byte("val-seed"), []byte("node-seed"), "localhost:26660")
	fc := defaultFileConfig(t, []config.AutobahnValidator{v1})
	want, err := loadAutobahnFileConfig(writeAutobahnConfig(t, fc))
	require.NoError(t, err)

	var fields map[string]any
	require.NoError(t, json.Unmarshal(utils.OrPanic1(json.Marshal(fc)), &fields))
	fields["enable_evm_proxy"] = true
	fields["max_txs_per_block"] = 5_000
	path := filepath.Join(t.TempDir(), "autobahn.json")
	require.NoError(t, os.WriteFile(path, utils.OrPanic1(json.Marshal(fields)), 0644))

	got, err := loadAutobahnFileConfig(path)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestLoadAutobahnFileConfig_RejectsMovedGenesisKeys(t *testing.T) {
	v1 := makeValidator([]byte("val-seed"), []byte("node-seed"), "localhost:26660")
	base := defaultFileConfig(t, []config.AutobahnValidator{v1})
	baseBytes := utils.OrPanic1(json.Marshal(base))

	cases := []struct {
		name   string
		mutate func(map[string]any)
		want   string
	}{
		{
			name:   "evm_governance",
			mutate: func(m map[string]any) { m["evm_governance"] = map[string]any{} },
			want:   "evm_governance moved to genesis.json",
		},
		{
			name:   "evm_staking",
			mutate: func(m map[string]any) { m["evm_staking"] = map[string]any{} },
			want:   "evm_staking moved to genesis.json",
		},
		{
			name:   "evm_distribution",
			mutate: func(m map[string]any) { m["evm_distribution"] = map[string]any{} },
			want:   "evm_distribution moved to genesis.json",
		},
		{
			name: "validator evm_voter",
			mutate: func(m map[string]any) {
				m["validators"].([]any)[0].(map[string]any)["evm_voter"] = "0x0000000000000000000000000000000000000001"
			},
			want: "validators[0].evm_voter moved to genesis.json",
		},
		{
			name: "validator evm_stake",
			mutate: func(m map[string]any) {
				m["validators"].([]any)[0].(map[string]any)["evm_stake"] = map[string]any{}
			},
			want: "validators[0].evm_stake moved to genesis.json",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var fields map[string]any
			require.NoError(t, json.Unmarshal(baseBytes, &fields))
			tc.mutate(fields)
			path := filepath.Join(t.TempDir(), "autobahn.json")
			require.NoError(t, os.WriteFile(path, utils.OrPanic1(json.Marshal(fields)), 0600))

			_, err := loadAutobahnFileConfig(path)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestMakeEVMApplication_RejectsUnmigratedAutobahnJSON(t *testing.T) {
	v1 := makeValidator([]byte("val-seed"), []byte("node-seed"), "localhost:26660")
	base := defaultFileConfig(t, []config.AutobahnValidator{v1})
	var fields map[string]any
	require.NoError(t, json.Unmarshal(utils.OrPanic1(json.Marshal(base)), &fields))
	fields["evm_governance"] = map[string]any{}
	fields["validators"].([]any)[0].(map[string]any)["evm_voter"] = "0x0000000000000000000000000000000000000001"
	path := filepath.Join(t.TempDir(), "autobahn.json")
	require.NoError(t, os.WriteFile(path, utils.OrPanic1(json.Marshal(fields)), 0600))

	_, genDoc := makeTestGigaDeps()
	_, _, _, err := makeEVMApplication(storageContext(t), &config.Config{
		BaseConfig:         config.BaseConfig{Mode: config.ModeValidator, RootDir: t.TempDir()},
		AutobahnConfigFile: path,
	}, gigaconfig.DefaultConfig, genDoc)
	require.ErrorContains(t, err, "evm_governance moved to genesis.json")
}

func TestBuildGigaConfig_MissingPersistentStateDir(t *testing.T) {
	v1 := makeValidator([]byte("val-seed"), []byte("node-seed"), "localhost:26660")
	fc := defaultFileConfig(t, []config.AutobahnValidator{v1})
	fc.PersistentStateDir = ""
	cfgFile := writeAutobahnConfig(t, fc)
	nodeKey := makeTestNodeKey([]byte("node-seed"))
	valKey := makeTestValidatorKey([]byte("val-seed"))
	txMempool, genDoc := makeTestGigaDeps()

	_, err := buildValidatorGigaConfig(cfgFile, nodeKey, valKey, txMempool, genDoc)
	require.ErrorContains(t, err, "persistent_state_dir must not be empty")
}

func TestBuildGigaConfig_EmptyPathErrors(t *testing.T) {
	nodeKey := makeTestNodeKey([]byte("test-node-key"))
	valKey := makeTestValidatorKey([]byte("val-seed"))
	txMempool, genDoc := makeTestGigaDeps()
	_, err := buildValidatorGigaConfig("", nodeKey, valKey, txMempool, genDoc)
	assert.Error(t, err, "empty path should error")
}

func TestBuildGigaConfig_EnabledWithValidators(t *testing.T) {
	// val1 uses same seed as node1 for simplicity; val2/val3 have separate seeds.
	v1 := makeValidator([]byte("val1-seed"), []byte("node1-seed"), "localhost:26660")
	v2 := makeValidator([]byte("val2-seed"), []byte("node2-seed"), "peer1.example.com:26661")
	v3 := makeValidator([]byte("val3-seed"), []byte("node3-seed"), "peer2.example.com:26662")

	fc := &config.AutobahnFileConfig{
		Validators:         []config.AutobahnValidator{v1, v2, v3},
		EVMRPC:             utils.Some(config.URL{URL: utils.OrPanic1(url.Parse("ws://localhost:8546"))}),
		PersistentStateDir: "/tmp/autobahn-state",
		DialInterval:       jsonutil.Duration(5 * time.Second),
	}
	cfgFile := writeAutobahnConfig(t, fc)

	nodeKey := makeTestNodeKey([]byte("node1-seed"))
	valKey := makeTestValidatorKey([]byte("val1-seed"))
	txMempool, genDoc := makeTestGigaDeps()
	params := types.AutobahnParams{}
	params.ViewTimeout = utils.Some(jsonutil.Duration(3 * time.Second))
	genDoc.Autobahn = utils.Some(params)

	result, err := buildValidatorGigaConfig(cfgFile, nodeKey, valKey, txMempool, genDoc)
	require.NoError(t, err)
	require.NotNil(t, result)

	assert.Len(t, result.ValidatorAddrs, 3)
	assert.Equal(t, 5*time.Second, result.DialInterval)

	ep := atypes.NewEpoch(0, 0, utils.OrPanic1(atypes.NewCommittee(atypes.TestChainID, map[atypes.PublicKey]uint64{result.ValidatorKey.Public(): 1})), utils.OrPanic1(params.GetEpochParams()))
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		require.NoError(t, result.ViewTimeout(t.Context(), atypes.ViewSpec{ConsensusSpec: atypes.ConsensusSpec{Epoch: ep}}))
		require.Equal(t, 3*time.Second, time.Since(start))
	})
	nextParams := ep.Params()
	nextParamsBuilder := nextParams.ToBuilder()
	nextParamsBuilder.ViewTimeout = 5 * time.Second
	nextParams = utils.OrPanic1(nextParamsBuilder.Build())
	next := atypes.NewEpoch(1, 0, ep.Committee(), nextParams)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		require.NoError(t, result.ViewTimeout(t.Context(), atypes.ViewSpec{ConsensusSpec: atypes.ConsensusSpec{Epoch: next}}))
		require.Equal(t, 5*time.Second, time.Since(start))
	})
	assert.Equal(t, "/tmp/autobahn-state", result.PersistentStateDir)

	// Verify the validator key is derived from the validator-key seed, not the node key.
	expectedValPub := makeTestValidatorKey([]byte("val1-seed")).Public()
	assert.Equal(t, expectedValPub, result.ValidatorKey.Public())

	// Producer config.
	require.NotNil(t, result.Producer)
}

func TestBuildGigaConfig_DefaultEpochTiming(t *testing.T) {
	v1 := makeValidator([]byte("val-seed"), []byte("node-seed"), "localhost:26660")
	cfgFile := writeAutobahnConfig(t, defaultFileConfig(t, []config.AutobahnValidator{v1}))
	nodeKey := makeTestNodeKey([]byte("node-seed"))
	valKey := makeTestValidatorKey([]byte("val-seed"))
	txMempool, genDoc := makeTestGigaDeps()
	genDoc.Autobahn = utils.None[types.AutobahnParams]()

	result, err := buildValidatorGigaConfig(cfgFile, nodeKey, valKey, txMempool, genDoc)
	require.NoError(t, err)
	require.NotNil(t, result)
}

func TestBuildGigaConfig_InvalidConfigFile(t *testing.T) {
	nodeKey := makeTestNodeKey([]byte("node-seed"))
	valKey := makeTestValidatorKey([]byte("val-seed"))
	txMempool, genDoc := makeTestGigaDeps()

	t.Run("missing file", func(t *testing.T) {
		_, err := buildValidatorGigaConfig("/nonexistent/autobahn.json", nodeKey, valKey, txMempool, genDoc)
		assert.Error(t, err)
	})

	t.Run("invalid json", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "bad.json")
		require.NoError(t, os.WriteFile(path, []byte("not json"), 0644))
		_, err := buildValidatorGigaConfig(path, nodeKey, valKey, txMempool, genDoc)
		assert.Error(t, err)
	})

	t.Run("empty validators", func(t *testing.T) {
		fc := defaultFileConfig(t, []config.AutobahnValidator{})
		cfgFile := writeAutobahnConfig(t, fc)
		_, err := buildValidatorGigaConfig(cfgFile, nodeKey, valKey, txMempool, genDoc)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "validators must not be empty")
	})
}

func TestBuildGigaConfig_DuplicateValidatorKey(t *testing.T) {
	v1 := makeValidator([]byte("val-seed"), []byte("node1"), "localhost:26660")
	v1dup := makeValidator([]byte("val-seed"), []byte("node2"), "localhost:26661")
	fc := defaultFileConfig(t, []config.AutobahnValidator{v1, v1dup})
	data, _ := json.Marshal(fc)
	path := filepath.Join(t.TempDir(), "autobahn.json")
	os.WriteFile(path, data, 0644)
	nodeKey := makeTestNodeKey([]byte("node1"))
	valKey := makeTestValidatorKey([]byte("val-seed"))
	txMempool, genDoc := makeTestGigaDeps()

	_, err := buildValidatorGigaConfig(path, nodeKey, valKey, txMempool, genDoc)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "duplicate validator key")
}

func TestBuildGigaConfig_DuplicateNodeKey(t *testing.T) {
	v1 := makeValidator([]byte("val1"), []byte("same-node"), "localhost:26660")
	v2 := makeValidator([]byte("val2"), []byte("same-node"), "localhost:26661")
	fc := defaultFileConfig(t, []config.AutobahnValidator{v1, v2})
	data, _ := json.Marshal(fc)
	path := filepath.Join(t.TempDir(), "autobahn.json")
	os.WriteFile(path, data, 0644)
	nodeKey := makeTestNodeKey([]byte("same-node"))
	valKey := makeTestValidatorKey([]byte("val1"))
	txMempool, genDoc := makeTestGigaDeps()

	_, err := buildValidatorGigaConfig(path, nodeKey, valKey, txMempool, genDoc)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "duplicate node key")
}

func TestBuildGigaConfig_SelfNotInValidators(t *testing.T) {
	v1 := makeValidator([]byte("other-val"), []byte("other-node"), "localhost:26660")
	cfgFile := writeAutobahnConfig(t, defaultFileConfig(t, []config.AutobahnValidator{v1}))
	nodeKey := makeTestNodeKey([]byte("my-node"))
	valKey := makeTestValidatorKey([]byte("my-val"))
	txMempool, genDoc := makeTestGigaDeps()

	_, err := buildValidatorGigaConfig(cfgFile, nodeKey, valKey, txMempool, genDoc)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "validator key not found")
}

func TestBuildGigaConfig_NodeKeyMismatch(t *testing.T) {
	// Validator entry has the right val key but wrong node key.
	v1 := makeValidator([]byte("my-val"), []byte("wrong-node"), "localhost:26660")
	cfgFile := writeAutobahnConfig(t, defaultFileConfig(t, []config.AutobahnValidator{v1}))
	nodeKey := makeTestNodeKey([]byte("my-node"))
	valKey := makeTestValidatorKey([]byte("my-val"))
	txMempool, genDoc := makeTestGigaDeps()

	_, err := buildValidatorGigaConfig(cfgFile, nodeKey, valKey, txMempool, genDoc)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "node key mismatch")
}

func TestMakeCloser_NoErrorsReturnsNil(t *testing.T) {
	cl := makeCloser([]closer{
		func() error { return nil },
		func() error { return nil },
	})
	require.NoError(t, cl())
}

func TestResolvePersistentStateDir_EmptyErrors(t *testing.T) {
	_, err := resolvePersistentStateDir(t.TempDir(), "")
	require.ErrorContains(t, err, "requires persistent_state_dir")
}

func TestResolvePersistentStateDir_RootifiesAndCreates(t *testing.T) {
	root := t.TempDir()
	dir, err := resolvePersistentStateDir(root, "data/autobahn")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "data/autobahn"), dir)
	require.DirExists(t, dir)
}

func TestValidateNodeSetupConfigRejectsAutobahnSeed(t *testing.T) {
	err := validateNodeSetupConfig(&config.Config{
		BaseConfig: config.BaseConfig{
			Mode: config.ModeSeed,
		},
		AutobahnConfigFile: "/tmp/autobahn.json",
	})

	require.ErrorIs(t, err, errAutobahnSeed)
}

func TestOpenAutobahnStorageManagerRefusesTheDataLakeOnlyOnAValidator(t *testing.T) {
	open := func(t *testing.T, nodeMode string) (*bootstrap.GigaStorageManager, error) {
		dataLake := gigaconfig.DefaultConfig.DataLake
		dataLake.Enabled = true
		dataLake.BucketURL = "mem://"
		return openAutobahnStorageManager(storageContext(t), t.TempDir(), nodeMode, defaultFileConfig(t, nil),
			gigaconfig.DefaultConfig.Storage, gigaconfig.DefaultConfig.Archive, dataLake, genesisAt(1),
			utils.None[ablockstore.Seed]())
	}
	t.Run("validator", func(t *testing.T) {
		_, err := open(t, config.ModeValidator)
		require.ErrorIs(t, err, errDataLakeOnValidator)
	})
	t.Run("full", func(t *testing.T) {
		manager, err := open(t, config.ModeFull)
		require.NoError(t, err)
		require.NoError(t, manager.Close())
	})
}

func TestMakeEVMApplicationAutobahnUsesEVMOnly(t *testing.T) {
	validator := makeValidator([]byte("autobahn-validator"), []byte("autobahn-node"), "localhost:26660")
	autobahnConfigFile := writeAutobahnConfig(t, defaultFileConfig(t, []config.AutobahnValidator{validator}))

	app, manager, _, err := makeEVMApplication(storageContext(t), &config.Config{
		AutobahnConfigFile: autobahnConfigFile,
	}, gigaconfig.DefaultConfig, genesisAt(1, validator.ValidatorKey))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })
	require.NotNil(t, manager.BlockStore())
	require.NotNil(t, manager.StateDB())
	require.Nil(t, manager.StateDB().HistoricalStateDB())
	require.NotNil(t, manager.ReceiptDB())
	registry, err := app.EpochRegistry()
	require.NoError(t, err)
	committee := registry.Epochs()[0].Committee()
	require.Equal(t, 1, committee.Lanes().Len())
	require.Equal(t, uint64(1), committee.Weight(validator.ValidatorKey))
}

// TestCreateRouterTakesTheChainIDFromEVMChainID builds the Giga router of each role from a
// genesis document whose evm_chain_id is not the chain ID of the test fixtures.
func TestCreateRouterTakesTheChainIDFromEVMChainID(t *testing.T) {
	for _, mode := range []string{config.ModeValidator, config.ModeFull} {
		t.Run(mode, func(t *testing.T) {
			valSeed, nodeSeed := []byte("router-validator"), []byte("router-node")
			fc := defaultFileConfig(t, []config.AutobahnValidator{makeValidator(valSeed, nodeSeed, "localhost:26660")})
			cfg := config.DefaultConfig()
			cfg.RootDir = t.TempDir()
			cfg.Mode = mode
			cfg.AutobahnConfigFile = writeAutobahnConfig(t, fc)
			_, genDoc := makeTestGigaDeps()
			params := genDoc.GetAutobahn()
			params.EVMChainID = utils.Some(jsonutil.Uint64(atypes.OtherTestChainID))
			params.Validators = []types.AutobahnGenesisValidator{{ValidatorKey: makeTestValidatorKey(valSeed).Public()}}
			genDoc.Autobahn = utils.Some(params)
			app, manager, start, err := makeEVMApplication(storageContext(t), cfg, gigaconfig.DefaultConfig, genDoc)
			require.NoError(t, err)
			defer func() { require.NoError(t, manager.Close()) }()
			nodeInfo := types.NodeInfo{}

			router, closer, _, err := createRouter(t.Context(), func() *types.NodeInfo { return &nodeInfo },
				makeTestNodeKey(nodeSeed), utils.Some(makeTestValidatorKey(valSeed)), cfg,
				utils.Some(abevm.NewProxy(app)), utils.Some(newTestSigner(app.EvmChainID(), 0)), genDoc,
				config.DefaultDBProvider, utils.Some(manager), gigaconfig.StateSyncConfig{}, start)
			defer func() { require.NoError(t, closer()) }()
			require.NoError(t, err)

			giga := router.Giga().OrPanic("an Autobahn node has a giga router")
			require.Equal(t, atypes.OtherTestChainID, giga.Common().TestHandshakeChainID())
		})
	}
}

// Every other RouterOptions construction site substitutes rate.Inf, so this
// derivation is the only place the production accept rate is exercised.
func TestP2PRouterOptions_PacingAndBudgetWiring(t *testing.T) {
	ep, err := p2p.ResolveEndpoint("tcp://0000000000000000000000000000000000000000@127.0.0.1:26656")
	require.NoError(t, err)

	t.Run("defaults reach the router", func(t *testing.T) {
		cfg := config.DefaultConfig()
		opts, err := p2pRouterOptions(cfg, ep, nil)
		require.NoError(t, err)

		require.Equal(t, rate.Every(cfg.P2P.AcceptInterval), opts.MaxAcceptRate)
		require.Equal(t, rate.Every(cfg.P2P.DialInterval), opts.MaxDialRate)
	})

	// A negative value never reaches ValidateBasic on an already-deployed node, and
	// rate.Every would read it as "disable". Refuse it rather than start unpaced.
	for _, key := range []string{"accept-interval", "dial-interval"} {
		t.Run("negative "+key+" refuses to build options", func(t *testing.T) {
			cfg := config.DefaultConfig()
			switch key {
			case "accept-interval":
				cfg.P2P.AcceptInterval = -1 * time.Second
			case "dial-interval":
				cfg.P2P.DialInterval = -1 * time.Second
			}
			_, err := p2pRouterOptions(cfg, ep, nil)
			require.Error(t, err)
		})
	}

	t.Run("zero interval disables the limiter", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.P2P.AcceptInterval = 0
		opts, err := p2pRouterOptions(cfg, ep, nil)
		require.NoError(t, err)
		require.Equal(t, rate.Inf, opts.MaxAcceptRate)
	})

	t.Run("operator value flows through", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.P2P.AcceptInterval = 250 * time.Millisecond
		opts, err := p2pRouterOptions(cfg, ep, nil)
		require.NoError(t, err)
		require.Equal(t, rate.Every(250*time.Millisecond), opts.MaxAcceptRate)
	})

	// Non-default totals, so the assertions track the derivation rather than
	// restating DefaultP2PConfig. 50 exercises the flat 20-outbound reservation;
	// 30 exercises the min(20, (maxConns+1)/2) branch, which nothing else reaches.
	for _, tc := range []struct {
		maxConns, wantInbound, wantOutbound int
	}{
		{maxConns: 50, wantInbound: 30, wantOutbound: 20},
		{maxConns: 30, wantInbound: 15, wantOutbound: 15},
	} {
		t.Run(fmt.Sprintf("budget derives from max-connections=%d", tc.maxConns), func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.P2P.MaxConnections = uint(tc.maxConns)
			opts, err := p2pRouterOptions(cfg, ep, nil)
			require.NoError(t, err)

			require.Equal(t, utils.Some(tc.wantInbound), opts.MaxInbound)
			require.Equal(t, utils.Some(tc.wantOutbound), opts.MaxOutbound)
			// MaxConcurrentAccepts tracks the inbound pool, not max-connections.
			require.Equal(t, utils.Some(tc.wantInbound), opts.MaxConcurrentAccepts)
		})
	}
}

func (setupEVMApp) EvmChainID() uint64 { return 1 }

func TestBuildGigaConfigLocalEVMRPC(t *testing.T) {
	validator := makeValidator([]byte("local-rpc-validator"), []byte("local-rpc-node"), "localhost:26660")
	fc := defaultFileConfig(t, []config.AutobahnValidator{validator})
	fc.EVMRPC = utils.None[config.URL]()
	cfgFile := writeAutobahnConfig(t, fc)
	app, genDoc := makeTestGigaDeps()
	fullnodeCfg, err := buildFullnodeGigaConfig(cfgFile, app, genDoc)
	require.NoError(t, err)
	require.False(t, fullnodeCfg.AllowLocalAddrs)
	_, err = buildValidatorGigaConfig(cfgFile, makeTestNodeKey([]byte("local-rpc-node")),
		makeTestValidatorKey([]byte("local-rpc-validator")), app, genDoc)
	require.Error(t, err)

	endpoint := config.URL{URL: utils.OrPanic1(url.Parse("wss://local.example:8546"))}
	fc.EVMRPC = utils.Some(endpoint)
	cfgFile = writeAutobahnConfig(t, fc)
	cfg, err := buildValidatorGigaConfig(cfgFile, makeTestNodeKey([]byte("local-rpc-node")),
		makeTestValidatorKey([]byte("local-rpc-validator")), app, genDoc)
	require.NoError(t, err)
	require.Equal(t, endpoint.String(), cfg.EVMRPC.String())
	require.False(t, cfg.AllowLocalAddrs)
}

// storageContext returns the context a test opens Giga storage under. Closing the storage needs its components still
// running, and t.Context() is cancelled before the cleanup that closes it runs.
func storageContext(t *testing.T) context.Context {
	return context.WithoutCancel(t.Context())
}
