package node

import (
	"encoding/binary"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	commonerrors "github.com/sei-protocol/sei-chain/sei-db/common/errors"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func TestGenesisEpochUsesAutobahnEpochLength(t *testing.T) {
	params := types.AutobahnParams{}
	params.EpochLength = utils.Some(jsonutil.Uint64(3))
	genDoc := &types.GenesisDoc{InitialHeight: 7, GenesisTime: time.Unix(1, 0), Autobahn: utils.Some(params)}
	firstRoad, err := genesisFirstRoad(genDoc)
	require.NoError(t, err)
	require.Equal(t, atypes.RoadHeight(7), firstRoad)
	require.Equal(t, atypes.RoadHeight(3), utils.OrPanic1(genDoc.GetAutobahn().GetEpochParams()).EpochLength())
}

func genesisAt(initialHeight int64, validators ...atypes.PublicKey) *types.GenesisDoc {
	if len(validators) == 0 {
		validators = []atypes.PublicKey{makeTestValidatorKey([]byte("genesis-validator")).Public()}
	}
	genesisValidators := make([]types.AutobahnGenesisValidator, len(validators))
	for i, key := range validators {
		genesisValidators[i] = types.AutobahnGenesisValidator{ValidatorKey: key}
	}
	return &types.GenesisDoc{
		InitialHeight: initialHeight,
		Autobahn: utils.Some(types.AutobahnParams{
			EVMChainID: utils.Some(jsonutil.Uint64(testEVMChainID)),
			EVMAlloc:   map[common.Address]types.EVMGenesisAccount{{0xf1}: stakingTestAccount(big.NewInt(1))},
			Validators: genesisValidators,
		}),
	}
}

func TestBuildGigaStorageConfigStartsTheBuilderAtTheGenesisHeight(t *testing.T) {
	got, err := buildGigaStorageConfig(
		t.TempDir(), config.ModeValidator, gigaconfig.DefaultConfig.Storage, genesisAt(5), testEVMChainID)
	require.NoError(t, err)
	require.Equal(t, uint64(5), got.AppHashBuilderConfig.GigaActivationHeight)
	require.Equal(t, uint64(testEVMChainID), got.AppHashBuilderConfig.ChainID)

	_, err = buildGigaStorageConfig(
		t.TempDir(), config.ModeValidator, gigaconfig.DefaultConfig.Storage, genesisAt(0), testEVMChainID)
	require.Error(t, err)
}

func TestMakeEVMApplicationFullModeOpensStateStore(t *testing.T) {
	validator := makeValidator([]byte("full-validator"), []byte("full-node"), "localhost:26660")
	autobahnConfigFile := writeAutobahnConfig(t, defaultFileConfig(t, []config.AutobahnValidator{validator}))

	_, manager, _, err := makeEVMApplication(storageContext(t), &config.Config{
		BaseConfig:         config.BaseConfig{Mode: config.ModeFull},
		AutobahnConfigFile: autobahnConfigFile,
	}, gigaconfig.DefaultConfig, genesisAt(1))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })
	require.NotNil(t, manager.StateDB().HistoricalStateDB())
}

func TestMakeEVMApplicationReceiptsOffOpensNoReceiptStore(t *testing.T) {
	validator := makeValidator([]byte("receipts-validator"), []byte("receipts-node"), "localhost:26660")
	autobahnConfigFile := writeAutobahnConfig(t, defaultFileConfig(t, []config.AutobahnValidator{validator}))
	giga := gigaconfig.DefaultConfig
	giga.Storage.Receipts = false

	_, manager, _, err := makeEVMApplication(storageContext(t), &config.Config{
		BaseConfig:         config.BaseConfig{Mode: config.ModeValidator},
		AutobahnConfigFile: autobahnConfigFile,
	}, giga, genesisAt(1))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })
	require.Nil(t, manager.ReceiptDB())
}

func TestMakeEVMApplicationEVMOnlyUsesExecutionConfig(t *testing.T) {
	validator := makeValidator([]byte("exec-validator"), []byte("exec-node"), "localhost:26660")
	autobahnConfigFile := writeAutobahnConfig(t, defaultFileConfig(t, []config.AutobahnValidator{validator}))
	giga := gigaconfig.DefaultConfig
	giga.Execution.MinGasPrice = 2_000_000_000

	app, manager, _, err := makeEVMApplication(storageContext(t), &config.Config{
		AutobahnConfigFile: autobahnConfigFile,
	}, giga, genesisAt(1))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })

	require.Equal(t, 0, app.EvmMinGasPrice().Cmp(big.NewInt(2_000_000_000)))
}

func TestMakeEVMApplicationEVMOnlyUsesConfiguredChainID(t *testing.T) {
	validator := makeValidator([]byte("chain-id-validator"), []byte("chain-id-node"), "localhost:26660")
	fc := defaultFileConfig(t, []config.AutobahnValidator{validator})
	genDoc := &types.GenesisDoc{
		InitialHeight: 1,
		Autobahn: utils.Some(types.AutobahnParams{
			EVMChainID: utils.Some(jsonutil.Uint64(713701)),
			EVMAlloc:   map[common.Address]types.EVMGenesisAccount{{0xf1}: stakingTestAccount(big.NewInt(1))},
			Validators: []types.AutobahnGenesisValidator{{ValidatorKey: validator.ValidatorKey}},
		}),
	}

	app, manager, _, err := makeEVMApplication(storageContext(t), &config.Config{
		AutobahnConfigFile: writeAutobahnConfig(t, fc),
	}, gigaconfig.DefaultConfig, genDoc)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })

	require.Equal(t, uint64(713701), app.EvmChainID())

	_, _, _, err = makeEVMApplication(storageContext(t), &config.Config{
		AutobahnConfigFile: writeAutobahnConfig(t, fc),
	}, gigaconfig.DefaultConfig, &types.GenesisDoc{InitialHeight: 1})
	require.Error(t, err)
}

func TestMakeEVMApplicationRequiresGenesisEVMAlloc(t *testing.T) {
	validator := makeValidator([]byte("alloc-validator"), []byte("alloc-node"), "localhost:26660")
	autobahnConfigFile := writeAutobahnConfig(t, defaultFileConfig(t, []config.AutobahnValidator{validator}))

	_, _, _, err := makeEVMApplication(storageContext(t), &config.Config{
		AutobahnConfigFile: autobahnConfigFile,
	}, gigaconfig.DefaultConfig, &types.GenesisDoc{
		InitialHeight: 1,
		Autobahn: utils.Some(types.AutobahnParams{
			EVMChainID: utils.Some(jsonutil.Uint64(testEVMChainID)),
			Validators: []types.AutobahnGenesisValidator{{ValidatorKey: validator.ValidatorKey}},
		}),
	})
	require.ErrorContains(t, err, "sets no evm_alloc")
}

func TestMakeEVMApplicationRequiresGenesisValidators(t *testing.T) {
	addressBookVal := makeValidator([]byte("addressbook-validator"), []byte("addressbook-node"), "localhost:26660")
	genesisKey := makeTestValidatorKey([]byte("genesis-only-validator")).Public()
	autobahnConfigFile := writeAutobahnConfig(t, defaultFileConfig(t, []config.AutobahnValidator{addressBookVal}))

	_, _, _, err := makeEVMApplication(storageContext(t), &config.Config{
		AutobahnConfigFile: autobahnConfigFile,
	}, gigaconfig.DefaultConfig, &types.GenesisDoc{
		InitialHeight: 1,
		Autobahn: utils.Some(types.AutobahnParams{
			EVMChainID: utils.Some(jsonutil.Uint64(testEVMChainID)),
			EVMAlloc:   map[common.Address]types.EVMGenesisAccount{{0xf1}: stakingTestAccount(big.NewInt(1))},
		}),
	})
	require.ErrorContains(t, err, "sets no validators")

	app, manager, _, err := makeEVMApplication(storageContext(t), &config.Config{
		AutobahnConfigFile: autobahnConfigFile,
	}, gigaconfig.DefaultConfig, genesisAt(1, genesisKey))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })
	registry, err := app.EpochRegistry()
	require.NoError(t, err)
	committee := registry.Epochs()[0].Committee()
	require.Equal(t, uint64(1), committee.Weight(genesisKey))
	require.Equal(t, uint64(0), committee.Weight(addressBookVal.ValidatorKey))
}

func TestMakeEVMApplicationRemovesTheStagingDirOfAStoppedImport(t *testing.T) {
	psd := t.TempDir()
	layout := autobahnLayout(psd)
	require.NoError(t, os.MkdirAll(filepath.Join(layout.ImportStagingDir, "download"), 0o750))

	_, manager, _, err := makeEVMApplication(storageContext(t), layoutConfig(t, psd), gigaconfig.DefaultConfig, genesisAt(1))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })

	_, err = os.Stat(layout.ImportStagingDir)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestRemoveStoppedImportKeepsTheStagingDirOfARunningImport(t *testing.T) {
	layout := autobahnLayout(t.TempDir())
	require.NoError(t, os.MkdirAll(layout.ImportStagingDir, 0o750))
	lock, err := flatkv.LockRoot(layout.FlatKVDir)
	require.NoError(t, err)
	defer func() { require.NoError(t, lock.Unlock()) }()

	require.ErrorIs(t, removeStoppedImport(layout), commonerrors.ErrFileLockUnavailable)

	_, err = os.Stat(layout.ImportStagingDir)
	require.NoError(t, err)
}

// The builder's first block is the genesis height. A chain that starts above 1
// still publishes the app hash of that first block.
func TestFirstAppHashFollowsTheGenesisHeight(t *testing.T) {
	const initialHeight int64 = 5
	validator := makeValidator([]byte("activation-validator"), []byte("activation-node"), "localhost:26660")
	autobahnConfigFile := writeAutobahnConfig(t, defaultFileConfig(t, []config.AutobahnValidator{validator}))

	app, manager, _, err := makeEVMApplication(storageContext(t), &config.Config{
		BaseConfig:         config.BaseConfig{Mode: config.ModeValidator},
		AutobahnConfigFile: autobahnConfigFile,
	}, gigaconfig.DefaultConfig, genesisAt(initialHeight))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close()) })

	err = app.InitChain(abevm.InitConfig{
		InitialHeight: atypes.RoadHeight(initialHeight),
		GasLimit:      30_000_000})
	require.NoError(t, err)

	var blockHash [32]byte
	binary.BigEndian.PutUint64(blockHash[:], uint64(initialHeight))
	require.NoError(t, manager.AppHashBuilder().ReportBlockHash(t.Context(), uint64(initialHeight), blockHash))
	_, err = app.FinalizeBlock(t.Context(), abevm.FinalizeBlockReq{
		Hash:   common.BytesToHash(blockHash[:]),
		Height: atypes.RoadHeight(initialHeight),
		Time:   time.Unix(1_700_000_000+initialHeight, 0)})
	require.NoError(t, err)
	got, err := manager.AppHashBuilder().GetAppHash(t.Context(), uint64(initialHeight))
	require.NoError(t, err)
	require.Equal(t, uint64(initialHeight), got.BlockHeight())
}

func TestStateSyncUpload(t *testing.T) {
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
	t.Setenv("AWS_PROFILE", "")
	uploading := gigaconfig.StateSyncConfig{
		Enabled:                true,
		SnapshotBucket:         "sei-snapshots",
		SnapshotRegion:         "eu-central-1",
		SnapshotUpload:         true,
		SnapshotUploadInterval: time.Hour,
	}

	reading := uploading
	reading.SnapshotUpload = false
	upload, err := stateSyncUpload(config.ModeFull, reading, "chain-a", "node-a")
	require.NoError(t, err)
	require.False(t, upload.IsPresent(), "a bucket without snapshot_upload uploads no snapshot")

	upload, err = stateSyncUpload(config.ModeFull, uploading, "chain-a", "node-a")
	require.NoError(t, err)
	got, ok := upload.Get()
	require.True(t, ok)
	require.Equal(t, "chain-a", got.ChainID)
	require.Equal(t, "node-a", got.NodeID)
	require.Equal(t, time.Hour, got.Interval)

	_, err = stateSyncUpload(config.ModeValidator, uploading, "chain-a", "node-a")
	require.Error(t, err)
}
