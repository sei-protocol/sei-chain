package node

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/giga/apphash/vault"
	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	ablockstore "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/statesyncproof"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/evmonlyapp"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// StateSyncProofFixture is the FlatKV row of an epoch registry and a state sync proof file that verifies
// against that registry. Intended for use in tests only.
type StateSyncProofFixture struct {
	// Module, Key and Value are the FlatKV row of the epoch registry.
	Module string
	Key    []byte
	Value  []byte
	// Proof is the state sync proof file of the road of the fixture.
	Proof []byte
	// AppHash is the app hash that the AppQC of Proof signs.
	AppHash [32]byte
}

// GenStateSyncProofFixture returns a StateSyncProofFixture of road height. Its registry holds the genesis epochs
// of a committee that rng generates, with epoch 0 starting at height. Intended for use in tests only.
func GenStateSyncProofFixture(rng utils.Rng, height int64) (StateSyncProofFixture, error) {
	keys := rng.GenSliceN(4, atypes.GenSecretKey)
	weights := make(map[atypes.PublicKey]uint64, len(keys))
	for _, k := range keys {
		weights[k.Public()] = 1
	}
	epochParams := atypes.DefaultEpochParams()
	epochParamsBuilder := epochParams.ToBuilder()
	epochParamsBuilder.EpochLength = 10
	epochParams = utils.OrPanic1(epochParamsBuilder.Build())
	registry, err := atypes.GenesisRegistry(weights, atypes.RoadHeight(height), epochParams) //nolint:gosec // test heights are positive.
	if err != nil {
		return StateSyncProofFixture{}, err
	}
	appHash := [32]byte(utils.GenBytes(rng, 32))
	proof, err := statesyncproof.EncodeWithKeysForTesting(rng, registry.Epochs()[0], keys, appHash[:])
	if err != nil {
		return StateSyncProofFixture{}, err
	}
	module, key, value := evmonlyapp.EpochRegistryRowForTesting(registry)
	return StateSyncProofFixture{Module: module, Key: key, Value: value, Proof: proof, AppHash: appHash}, nil
}

// BuildFullnodeRouterForTesting builds the giga router of the fullnode that conf, giga and genDoc
// configure, as node start does: the state sync start check, the Giga storage and the application,
// and the router with its data state. It returns the BlockDB range and the app height once the
// router is built, and closes what it opened. Intended for use in tests only.
func BuildFullnodeRouterForTesting(
	ctx context.Context,
	conf *config.Config,
	giga gigaconfig.Config,
	genDoc *types.GenesisDoc,
) (_ utils.Option[ablockstore.SuffixRange], _ int64, retErr error) {
	none := utils.None[ablockstore.SuffixRange]()
	app, manager, start, err := makeEVMApplication(ctx, conf, giga, genDoc)
	if err != nil {
		return none, 0, err
	}
	defer func() { retErr = errors.Join(retErr, manager.Close()) }()
	signer := abevm.NewSigner(ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(app.EvmChainID())), 1024, giga.Execution.ParseWorkers)
	// A fullnode router does not read it.
	neverHeld := utils.NewAtomicSend(false)
	_, err = buildGigaRouter(
		ctx, conf, types.GenNodeKey(), utils.None[atypes.SecretKey](), abevm.NewProxy(app), signer, genDoc,
		manager.BlockStore(), manager.AppHashBuilder(), neverHeld.Subscribe(), nil, start,
	)
	if err != nil {
		return none, 0, err
	}
	return manager.BlockStore().Status(), app.LastBlockHeight(), nil
}

// EVMOnlyCursorRowForTesting returns the module, key and value of the cursor row that the
// EVM-only application commits with block height. Intended for use in tests only.
func EVMOnlyCursorRowForTesting(height int64) (string, []byte, []byte) {
	return evmonlyapp.CursorRowForTesting(height)
}

// EVMOnlyChainIDRowForTesting returns the module, key and value of the chain ID row that the
// EVM-only application commits with every block on chain chainID. Intended for use in tests only.
func EVMOnlyChainIDRowForTesting(chainID uint64) (string, []byte, []byte) {
	return evmonlyapp.ChainIDRowForTesting(chainID)
}

// EVMOnlyGenesisAllocRowForTesting returns the module, key and value of the row that records the
// evm_alloc of fc as the one an EVM-only chain started with at initialHeight. Intended for use in
// tests only.
func EVMOnlyGenesisAllocRowForTesting(fc *config.AutobahnFileConfig, initialHeight int64) (string, []byte, []byte) {
	accounts := fc.EVMGenesisAlloc()
	return evmonlyapp.GenesisAllocRowForTesting(evmonlyapp.GenesisAlloc{InitialHeight: initialHeight, Accounts: accounts})
}

// ReadNewestAppHashForTesting returns the newest record of the app-hash vault of layout on a chain
// whose genesis is genDoc and whose EVM chain ID is evmChainID. Intended for use in tests only.
func ReadNewestAppHashForTesting(
	layout AutobahnLayout,
	genDoc *types.GenesisDoc,
	evmChainID uint64,
) (_ *apphash.AppHashData, retErr error) {
	storageConfig, err := buildGigaStorageConfig(
		layout.PersistentStateDir, config.ModeFull, gigaconfig.StorageConfig{}, genDoc, evmChainID)
	if err != nil {
		return nil, err
	}
	cfg := *storageConfig.AppHashBuilderConfig
	cfg.HashVaultConfig.Path = layout.AppHashVaultDir
	hashVault, err := vault.NewStandardHashVault(cfg.HashVaultConfig, cfg.ChainID, cfg.GigaActivationHeight)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, hashVault.Close()) }()
	_, newest, err := hashVault.Bounds()
	if err != nil {
		return nil, err
	}
	it, err := hashVault.Iterator(newest, newest)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, it.Close()) }()
	ok, err := it.Next()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("the app-hash vault holds no record of %d", newest)
	}
	return it.Entry(), nil
}
