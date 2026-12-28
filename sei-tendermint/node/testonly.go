package node

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/giga/apphash/vault"
	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	ablockstore "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/statesyncproof"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/evmonlyapp"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// StateSyncProofFixture is the FlatKV row of an epoch registry and the parts of a state sync proof file that
// verifies against that registry. Intended for use in tests only.
type StateSyncProofFixture struct {
	// Module, Key and Value are the FlatKV row of the epoch registry.
	Module string
	Key    []byte
	Value  []byte
	// block is the road block of the road of the fixture.
	block *atypes.RoadBlock
	// keys are the secret keys of the committee of the road of the fixture.
	keys []atypes.SecretKey
	// blockHash, budHash, receiptHash and previousAppHash are the inputs, other than the state hash, of the app
	// hash records of the fixture.
	blockHash       [32]byte
	budHash         apphash.BUDHash
	receiptHash     apphash.ReceiptHash
	previousAppHash [32]byte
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
	registry, err := atypes.GenesisRegistry(atypes.TestChainID, weights, atypes.RoadHeight(height), epochParams) //nolint:gosec // test heights are positive.
	if err != nil {
		return StateSyncProofFixture{}, err
	}
	qc, blocks := data.TestCommitQC(rng, registry.Epochs()[0], keys, utils.None[*atypes.CommitQC]())
	hash := func() [32]byte { return [32]byte(utils.GenBytes(rng, 32)) }
	module, key, value := evmonlyapp.EpochRegistryRowForTesting(registry)
	return StateSyncProofFixture{
		Module:          module,
		Key:             key,
		Value:           value,
		block:           atypes.NewRoadBlock(qc, blocks),
		keys:            keys,
		blockHash:       hash(),
		budHash:         hash(),
		receiptHash:     hash(),
		previousAppHash: hash(),
	}, nil
}

// AppHashData returns the app hash record of the road of f on EVM chain evmChainID whose state hash is
// stateHash. Intended for use in tests only.
func (f StateSyncProofFixture) AppHashData(evmChainID uint64, stateHash [32]byte) *apphash.AppHashData {
	return apphash.NewAppHashData(
		evmChainID, uint64(f.block.QC().Height()), f.blockHash, stateHash, f.budHash, f.receiptHash, f.previousAppHash)
}

// Proof returns the state sync proof file of the road of f that carries record, whose app hash the committee
// of f signs. Intended for use in tests only.
func (f StateSyncProofFixture) Proof(record *apphash.AppHashData) ([]byte, error) {
	appHash := record.AppHash()
	appQC := data.TestAppQC(f.keys, atypes.NewAppProposal(atypes.TestChainID, f.block.QC().QC().View(), appHash[:]))
	return statesyncproof.Encode(f.block, appQC, record)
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
	_, err = buildGigaRouter(
		ctx, conf, types.GenNodeKey(), utils.None[atypes.SecretKey](), abevm.NewProxy(app), signer, genDoc,
		manager.BlockStore(), manager.AppHashBuilder(), nil, start,
	)
	if err != nil {
		return none, 0, err
	}
	return manager.BlockStore().Status(), app.LastBlockHeight(), nil
}

// EVMOnlyBlockInfoChangesForTesting returns the block info writes the EVM-only application commits with a block
// that ran at the genesis base fees with gasLimit and used no gas. Intended for use in tests only.
func EVMOnlyBlockInfoChangesForTesting(gasLimit uint64) []gigatypes.MiscChange {
	return evmonlyapp.BlockInfoChangesForTesting(gasLimit)
}

// EVMOnlyChainIDRowForTesting returns the module, key and value of the chain ID row that the
// EVM-only application commits with every block on chain chainID. Intended for use in tests only.
func EVMOnlyChainIDRowForTesting(chainID uint64) (string, []byte, []byte) {
	return evmonlyapp.ChainIDRowForTesting(chainID)
}

// EVMOnlyGenesisAllocRowForTesting returns the module, key and value of the row that records
// alloc as the evm_alloc an EVM-only chain started with at initialHeight. Intended for use in
// tests only.
func EVMOnlyGenesisAllocRowForTesting(alloc map[common.Address]types.EVMGenesisAccount, initialHeight int64) (string, []byte, []byte) {
	accounts := evmGenesisAlloc(alloc)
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
