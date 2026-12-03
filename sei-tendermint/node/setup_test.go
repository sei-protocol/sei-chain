package node

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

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
	return atypes.SecretKeyFromED25519(ed25519.TestSecretKey(seed), atypes.TestSigDomain)
}

func makeValidator(valSeed, nodeSeed []byte, address string) config.AutobahnValidator {
	valKey := atypes.SecretKeyFromED25519(ed25519.TestSecretKey(valSeed), atypes.TestSigDomain)
	nodeKey := p2p.NodeSecretKey(ed25519.TestSecretKey(nodeSeed))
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

// testEVMChainID is the EVM chain ID that defaultFileConfig() sets.
const testEVMChainID = 713700

func defaultFileConfig(t testing.TB, validators []config.AutobahnValidator) *config.AutobahnFileConfig {
	return &config.AutobahnFileConfig{
		Validators:         validators,
		EVMRPC:             utils.Some(config.URL{URL: utils.OrPanic1(url.Parse("ws://localhost:8546"))}),
		MaxTxsPerBlock:     5_000,
		MaxTxsPerSecond:    utils.None[uint64](),
		PersistentStateDir: t.TempDir(),
		DialInterval:       jsonutil.Duration(10 * time.Second),
		EVMChainID:         testEVMChainID,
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
		Autobahn: utils.Some(types.AutobahnParams{}),
	}
	return app, genDoc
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

func TestBuildGigaConfig_BlockDBOverrides(t *testing.T) {
	v1 := makeValidator([]byte("val-seed"), []byte("node-seed"), "localhost:26660")
	fc := defaultFileConfig(t, []config.AutobahnValidator{v1})
	fc.PersistentStateDir = "data/autobahn"
	fc.BlockDB = config.AutobahnBlockDBConfig{
		Retention: utils.Some(jsonutil.Duration(30 * time.Second)),
		GCPeriod:  utils.Some(jsonutil.Duration(5 * time.Second)),
	}
	cfgFile := writeAutobahnConfig(t, fc)
	nodeKey := makeTestNodeKey([]byte("node-seed"))
	valKey := makeTestValidatorKey([]byte("val-seed"))
	txMempool, genDoc := makeTestGigaDeps()

	result, err := buildValidatorGigaConfig(cfgFile, nodeKey, valKey, txMempool, genDoc)
	require.NoError(t, err)
	dir, err := resolvePersistentStateDir(t.TempDir(), result.PersistentStateDir)
	require.NoError(t, err)
	littCfg, err := fc.BlockDB.LittBlockConfig(filepath.Join(dir, "blockdb"))
	require.NoError(t, err)
	require.NotNil(t, littCfg.Litt)
	assert.Equal(t, 30*time.Second, littCfg.RetentionTime)
	assert.Equal(t, 5*time.Second, littCfg.Litt.GCPeriod)
	assert.True(t, littCfg.Litt.Fsync)
}

func TestBuildGigaConfig_BlockDBOmittedKeepsDefaults(t *testing.T) {
	v1 := makeValidator([]byte("val-seed"), []byte("node-seed"), "localhost:26660")
	fc := defaultFileConfig(t, []config.AutobahnValidator{v1})
	fc.PersistentStateDir = "data/autobahn"
	cfgFile := writeAutobahnConfig(t, fc)
	nodeKey := makeTestNodeKey([]byte("node-seed"))
	valKey := makeTestValidatorKey([]byte("val-seed"))
	txMempool, genDoc := makeTestGigaDeps()

	result, err := buildValidatorGigaConfig(cfgFile, nodeKey, valKey, txMempool, genDoc)
	require.NoError(t, err)
	dir, err := resolvePersistentStateDir(t.TempDir(), result.PersistentStateDir)
	require.NoError(t, err)
	littCfg, err := config.AutobahnBlockDBConfig{}.LittBlockConfig(filepath.Join(dir, "blockdb"))
	require.NoError(t, err)
	require.NotNil(t, littCfg.Litt)
	assert.Equal(t, time.Hour, littCfg.RetentionTime)
	assert.True(t, littCfg.Litt.Fsync)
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
		MaxTxsPerBlock:     5_000,
		MaxTxsPerSecond:    utils.Some(uint64(1_000)),
		PersistentStateDir: "/tmp/autobahn-state",
		DialInterval:       jsonutil.Duration(5 * time.Second),
		EVMChainID:         713700,
	}
	cfgFile := writeAutobahnConfig(t, fc)

	nodeKey := makeTestNodeKey([]byte("node1-seed"))
	valKey := makeTestValidatorKey([]byte("val1-seed"))
	txMempool, genDoc := makeTestGigaDeps()
	params := types.AutobahnParams{}
	params.ViewTimeout = utils.Some(jsonutil.Duration(3 * time.Second))
	params.MinRoadBlockInterval = utils.Some(jsonutil.Duration(75 * time.Millisecond))
	params.LaneBlockInterval = utils.Some(jsonutil.Duration(200 * time.Millisecond))
	genDoc.Autobahn = utils.Some(params)

	result, err := buildValidatorGigaConfig(cfgFile, nodeKey, valKey, txMempool, genDoc)
	require.NoError(t, err)
	require.NotNil(t, result)

	assert.Len(t, result.ValidatorAddrs, 3)
	assert.Equal(t, 5*time.Second, result.DialInterval)

	assert.Equal(t, 3*time.Second, result.ViewTimeout(atypes.View{}))
	assert.Equal(t, 3*time.Second, result.ProposalTimeout)
	assert.Equal(t, 75*time.Millisecond, result.MinRoadBlockInterval)
	assert.Equal(t, "/tmp/autobahn-state", result.PersistentStateDir)

	// Verify the validator key is derived from the validator-key seed, not the node key.
	expectedValPub := makeTestValidatorKey([]byte("val1-seed")).Public()
	assert.Equal(t, expectedValPub, result.ValidatorKey.Public())

	// Producer config.
	require.NotNil(t, result.Producer)
	assert.Equal(t, uint64(testGenesisMaxGas), result.Producer.MaxGasEstimatedPerBlock)
	assert.Equal(t, uint64(5_000), result.Producer.MaxTxsPerBlock)
	maxTps, ok := result.Producer.MaxTxsPerSecond.Get()
	require.True(t, ok)
	assert.Equal(t, uint64(1_000), maxTps)
	assert.Equal(t, 200*time.Millisecond, result.Producer.BlockInterval)

}

func TestBuildGigaConfig_DefaultLaneBlockInterval(t *testing.T) {
	v1 := makeValidator([]byte("val-seed"), []byte("node-seed"), "localhost:26660")
	cfgFile := writeAutobahnConfig(t, defaultFileConfig(t, []config.AutobahnValidator{v1}))
	nodeKey := makeTestNodeKey([]byte("node-seed"))
	valKey := makeTestValidatorKey([]byte("val-seed"))
	txMempool, genDoc := makeTestGigaDeps()
	genDoc.Autobahn = utils.None[types.AutobahnParams]()

	result, err := buildValidatorGigaConfig(cfgFile, nodeKey, valKey, txMempool, genDoc)
	require.NoError(t, err)
	assert.Equal(t, 150*time.Millisecond, result.Producer.BlockInterval)
	assert.Equal(t, 200*time.Millisecond, result.MinRoadBlockInterval)
}

func TestBuildGigaConfig_NoneMaxTxsPerSecond(t *testing.T) {
	v1 := makeValidator([]byte("val-seed"), []byte("node-seed"), "localhost:26660")
	fc := defaultFileConfig(t, []config.AutobahnValidator{v1})
	cfgFile := writeAutobahnConfig(t, fc)
	nodeKey := makeTestNodeKey([]byte("node-seed"))
	valKey := makeTestValidatorKey([]byte("val-seed"))
	txMempool, genDoc := makeTestGigaDeps()

	result, err := buildValidatorGigaConfig(cfgFile, nodeKey, valKey, txMempool, genDoc)
	require.NoError(t, err)
	require.NotNil(t, result.Producer)
	assert.False(t, result.Producer.MaxTxsPerSecond.IsPresent())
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

// TestBuildGigaConfig_GenesisMaxGas covers the genesis-sourced
// Producer.MaxGasPerBlock validation.
func TestBuildGigaConfig_GenesisMaxGas(t *testing.T) {
	nodeKey := makeTestNodeKey([]byte("node-seed"))
	valKey := makeTestValidatorKey([]byte("val-seed"))
	v := makeValidator([]byte("val-seed"), []byte("node-seed"), "localhost:26660")
	cfgFile := writeAutobahnConfig(t, defaultFileConfig(t, []config.AutobahnValidator{v}))

	t.Run("nil ConsensusParams", func(t *testing.T) {
		txMempool, genDoc := makeTestGigaDeps()
		genDoc.ConsensusParams = nil
		_, err := buildValidatorGigaConfig(cfgFile, nodeKey, valKey, txMempool, genDoc)
		assert.ErrorIs(t, err, ErrGenesisMaxGasInvalid)
	})

	t.Run("zero MaxGas", func(t *testing.T) {
		txMempool, genDoc := makeTestGigaDeps()
		genDoc.ConsensusParams.Block.MaxGas = 0
		_, err := buildValidatorGigaConfig(cfgFile, nodeKey, valKey, txMempool, genDoc)
		assert.ErrorIs(t, err, ErrGenesisMaxGasInvalid)
	})

	t.Run("negative MaxGas", func(t *testing.T) {
		txMempool, genDoc := makeTestGigaDeps()
		genDoc.ConsensusParams.Block.MaxGas = -1
		_, err := buildValidatorGigaConfig(cfgFile, nodeKey, valKey, txMempool, genDoc)
		assert.ErrorIs(t, err, ErrGenesisMaxGasInvalid)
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
		dataLake := gigaconfig.DataLakeConfig{Enabled: true, BucketURL: "mem://"}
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
	}, gigaconfig.DefaultConfig, genesisAt(1))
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

// TestCreateRouterUsesTheGenesisSigDomain builds a validator router on a chain whose ID is not the
// chain ID of atypes.TestSigDomain. createRouter fails when the validator key and the data state
// hold different signing domains.
func TestCreateRouterUsesTheGenesisSigDomain(t *testing.T) {
	valSeed, nodeSeed := []byte("router-validator"), []byte("router-node")
	validator := makeValidator(valSeed, nodeSeed, "localhost:26660")
	cfg := config.DefaultConfig()
	cfg.RootDir = t.TempDir()
	cfg.Mode = config.ModeValidator
	cfg.AutobahnConfigFile = writeAutobahnConfig(t, defaultFileConfig(t, []config.AutobahnValidator{validator}))
	_, genDoc := makeTestGigaDeps()
	app, manager, start, err := makeEVMApplication(storageContext(t), cfg, gigaconfig.DefaultConfig, genDoc)
	require.NoError(t, err)
	defer func() { require.NoError(t, manager.Close()) }()
	nodeInfo := types.NodeInfo{}

	_, closer, _, err := createRouter(t.Context(), func() *types.NodeInfo { return &nodeInfo },
		makeTestNodeKey(nodeSeed), utils.Some(ed25519.TestSecretKey(valSeed)), cfg,
		utils.Some(abevm.NewProxy(app)), utils.Some(newTestSigner(app.EvmChainID(), 0)), genDoc,
		config.DefaultDBProvider, utils.Some(manager), gigaconfig.StateSyncConfig{}, start)
	defer func() { require.NoError(t, closer()) }()

	require.NoError(t, err)
}

// Every other RouterOptions construction site substitutes rate.Inf, so this
// derivation is the only place the production accept rate is exercised.
func TestP2PRouterOptions_PacingAndBudgetWiring(t *testing.T) {
	ep, err := p2p.ResolveEndpoint("tcp://0000000000000000000000000000000000000000@127.0.0.1:26656")
	require.NoError(t, err)
	_, genDoc := makeTestGigaDeps()

	t.Run("defaults reach the router", func(t *testing.T) {
		cfg := config.DefaultConfig()
		opts, err := p2pRouterOptions(cfg, ep, nil, genDoc)
		require.NoError(t, err)

		require.Equal(t, rate.Every(cfg.P2P.AcceptInterval), opts.MaxAcceptRate)
		require.Equal(t, rate.Every(cfg.P2P.DialInterval), opts.MaxDialRate)
	})

	t.Run("signing domain is the genesis chain ID", func(t *testing.T) {
		opts, err := p2pRouterOptions(config.DefaultConfig(), ep, nil, genDoc)
		require.NoError(t, err)
		require.Equal(t, genDoc.ChainID, opts.SigDomain.ChainID())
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
			_, err := p2pRouterOptions(cfg, ep, nil, genDoc)
			require.Error(t, err)
		})
	}

	t.Run("zero interval disables the limiter", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.P2P.AcceptInterval = 0
		opts, err := p2pRouterOptions(cfg, ep, nil, genDoc)
		require.NoError(t, err)
		require.Equal(t, rate.Inf, opts.MaxAcceptRate)
	})

	t.Run("operator value flows through", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.P2P.AcceptInterval = 250 * time.Millisecond
		opts, err := p2pRouterOptions(cfg, ep, nil, genDoc)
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
			opts, err := p2pRouterOptions(cfg, ep, nil, genDoc)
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
