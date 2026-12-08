package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	_ "net/http/pprof" // nolint: gosec // securely exposed on separate, optional port
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sei-protocol/sei-chain/giga/apphash/builder"
	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	seiversion "github.com/sei-protocol/sei-chain/sei-cosmos/version"
	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	dbutils "github.com/sei-protocol/sei-chain/sei-db/common/utils"
	seidbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/clickhouse"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv"
	ssarchive "github.com/sei-protocol/sei-chain/sei-db/statesync"
	ablockstore "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/execution"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/producer"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/blocksync"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/consensus"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/eventbus"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/evidence"
	mempoolreactor "github.com/sei-protocol/sei-chain/sei-tendermint/internal/mempool/reactor"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/conn"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/pex"
	sm "github.com/sei-protocol/sei-chain/sei-tendermint/internal/state"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/state/indexer"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/statesync"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/store"
	tmnet "github.com/sei-protocol/sei-chain/sei-tendermint/libs/net"
	tmstrings "github.com/sei-protocol/sei-chain/sei-tendermint/libs/strings"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/privval"
	tmgrpc "github.com/sei-protocol/sei-chain/sei-tendermint/privval/grpc"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/version"
	dbm "github.com/tendermint/tm-db"
	"golang.org/x/time/rate"
)

// ErrGenesisMaxGasInvalid is returned by buildGigaConfig when the genesis
// consensus_params.block.max_gas is missing or non-positive. Producer.MaxGasPerBlock
// must be a positive integer derived from this value; tests assert via errors.Is.
var ErrGenesisMaxGasInvalid = errors.New("genesis consensus_params.block.max_gas must be > 0")

var errDataLakeOnValidator = errors.New("the data lake is not supported in validator mode")

type closer func() error

func makeCloser(cs []closer) closer {
	return func() error {
		errs := make([]string, 0, len(cs))
		for _, cl := range cs {
			if err := cl(); err != nil {
				errs = append(errs, err.Error())
			}
		}
		if len(errs) > 0 {
			return errors.New(strings.Join(errs, "; "))
		}
		return nil
	}
}

func convertCancelCloser(cancel context.CancelFunc) closer {
	return func() error { cancel(); return nil }
}

func combineCloseError(err error, cl closer) error {
	if err == nil {
		return cl()
	}

	clerr := cl()
	if clerr == nil {
		return err
	}

	return fmt.Errorf("error=%q closerError=%q", err.Error(), clerr.Error())
}

func initDBs(
	cfg *config.Config,
	dbProvider config.DBProvider,
) (*store.BlockStore, dbm.DB, closer, error) {

	blockStoreDB, err := dbProvider(&config.DBContext{ID: "blockstore", Config: cfg})
	if err != nil {
		return nil, nil, func() error { return nil }, fmt.Errorf("unable to initialize blockstore: %w", err)
	}
	closers := []closer{}
	blockStore := store.NewBlockStore(blockStoreDB)
	closers = append(closers, blockStoreDB.Close)

	stateDB, err := dbProvider(&config.DBContext{ID: "state", Config: cfg})
	if err != nil {
		return nil, nil, makeCloser(closers), fmt.Errorf("unable to initialize statestore: %w", err)
	}

	closers = append(closers, stateDB.Close)

	return blockStore, stateDB, makeCloser(closers), nil
}

func logNodeStartupInfo(state sm.State, pubKey utils.Option[crypto.PubKey], mode string) {
	// Log the version info.
	logger.Info("Version info",
		"tmVersion", version.TMVersion,
		"block", version.BlockProtocol,
		"p2p", version.P2PProtocol,
		"mode", mode,
	)

	// If the state and software differ in block version, at least log it.
	if state.Version.Consensus.Block != version.BlockProtocol {
		logger.Info("Software and state have different block protocols",
			"software", version.BlockProtocol,
			"state", state.Version.Consensus.Block,
		)
	}

	switch mode {
	case config.ModeFull:
		logger.Info("This node is a fullnode")
	case config.ModeValidator:
		k := pubKey.OrPanic("validator node is missing key")
		addr := k.Address()
		// Log whether this node is a validator or an observer
		if state.Validators.HasAddress(addr) {
			logger.Info("This node is a validator",
				"addr", addr,
				"pubKey", k.Bytes(),
			)
		} else {
			logger.Info("This node is a validator (NOT in the active validator set)",
				"addr", addr,
				"pubKey", k.Bytes(),
			)
		}
	}
}

func onlyValidatorIsUs(state sm.State, pubKey utils.Option[crypto.PubKey]) bool {
	k, ok := pubKey.Get()
	if !ok {
		return false
	}
	if state.Validators.Size() != 1 {
		return false
	}
	addr, _, ok := state.Validators.GetByIndex(0)
	return ok && bytes.Equal(k.Address(), addr)
}

func createEvidenceReactor(
	cfg *config.Config,
	dbProvider config.DBProvider,
	store sm.Store,
	blockStore *store.BlockStore,
	router *p2p.Router,
	eventBus *eventbus.EventBus,
) (*evidence.Reactor, *evidence.Pool, closer, error) {
	evidenceDB, err := dbProvider(&config.DBContext{ID: "evidence", Config: cfg})
	if err != nil {
		return nil, nil, func() error { return nil }, fmt.Errorf("unable to initialize evidence db: %w", err)
	}

	evidencePool := evidence.NewPool(evidenceDB, store, blockStore, eventBus)
	evidenceReactor, err := evidence.NewReactor(router, evidencePool)
	if err != nil {
		return nil, nil, evidenceDB.Close, fmt.Errorf("evidence.NewReactor(): %w", err)
	}
	return evidenceReactor, evidencePool, evidenceDB.Close, nil
}

func loadAutobahnFileConfig(path string) (*config.AutobahnFileConfig, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: path is from operator-controlled config
	if err != nil {
		return nil, err
	}
	var fc config.AutobahnFileConfig
	if err := json.Unmarshal(data, &fc); err != nil {
		return nil, err
	}
	if err := fc.Validate(); err != nil {
		return nil, err
	}
	return &fc, nil
}

// loadAutobahnCommittee reads the autobahn config file and builds the
// committee map (validator pubkey → GigaNodeAddr) used by both router
// modes. Rejects duplicate validator/node keys.
func loadAutobahnCommittee(autobahnConfigFile string) (*config.AutobahnFileConfig, map[atypes.PublicKey]p2p.GigaNodeAddr, error) {
	if autobahnConfigFile == "" {
		return nil, nil, errors.New("autobahn config file path must not be empty")
	}
	fc, err := loadAutobahnFileConfig(autobahnConfigFile)
	if err != nil {
		return nil, nil, fmt.Errorf("loading autobahn config from %q: %w", autobahnConfigFile, err)
	}
	validatorAddrs := map[atypes.PublicKey]p2p.GigaNodeAddr{}
	seenNodeKeys := map[p2p.NodePublicKey]bool{}
	for _, entry := range fc.Validators {
		if _, exists := validatorAddrs[entry.ValidatorKey]; exists {
			return nil, nil, fmt.Errorf("duplicate validator key in autobahn validators: %s", entry.ValidatorKey)
		}
		if seenNodeKeys[entry.NodeKey] {
			return nil, nil, fmt.Errorf("duplicate node key in autobahn validators: %s", entry.NodeKey)
		}
		seenNodeKeys[entry.NodeKey] = true
		validatorAddrs[entry.ValidatorKey] = p2p.GigaNodeAddr{
			Key:  entry.NodeKey,
			Addr: entry.Address,
		}
	}
	return fc, validatorAddrs, nil
}

// errLocalCommitteeAddr is returned when a committee member is configured at a
// loopback, unspecified, or link-local address without allow_local_addrs.
var errLocalCommitteeAddr = errors.New("committee member address is loopback, unspecified, or link-local")

// verifyCommitteeAddrs returns errLocalCommitteeAddr for a committee member other than
// self whose address is local, unless allowLocal is set.
func verifyCommitteeAddrs(allowLocal bool, validatorAddrs map[atypes.PublicKey]p2p.GigaNodeAddr, self utils.Option[atypes.PublicKey]) error {
	if allowLocal {
		return nil
	}
	for validator, addr := range validatorAddrs {
		// self may be local so that a validator can run on the host it advertises.
		if s, ok := self.Get(); ok && s == validator {
			continue
		}
		if config.IsLocalAddr(addr.Addr) {
			return fmt.Errorf("committee member %v at %v: %w", validator, addr.Addr, errLocalCommitteeAddr)
		}
	}
	return nil
}

// buildValidatorGigaConfig assembles a GigaValidatorConfig. Errors if
// self isn't in the committee or the node key doesn't match.
func buildValidatorGigaConfig(
	autobahnConfigFile string,
	nodeKey types.NodeKey,
	validatorKey atypes.SecretKey,
	app *abevm.Proxy,
	genDoc *types.GenesisDoc,
) (*p2p.GigaValidatorConfig, error) {
	fc, validatorAddrs, err := loadAutobahnCommittee(autobahnConfigFile)
	if err != nil {
		return nil, err
	}

	// Verify self is in the validator set.
	selfAddr, ok := validatorAddrs[validatorKey.Public()]
	if !ok {
		return nil, fmt.Errorf("node's own validator key not found in autobahn validators; the node must be a committee member")
	}
	selfNodePub := p2p.NodeSecretKey(nodeKey).Public()
	if selfAddr.Key != selfNodePub {
		return nil, fmt.Errorf("node key mismatch for own validator entry: config has %s, but node key is %s", selfAddr.Key, selfNodePub)
	}
	if err := verifyCommitteeAddrs(fc.AllowLocalAddrs, validatorAddrs, utils.Some(validatorKey.Public())); err != nil {
		return nil, err
	}

	if _, err := genesisMaxGas(genDoc); err != nil {
		return nil, err
	}
	endpoint, ok := fc.EVMRPC.Get()
	if !ok {
		return nil, fmt.Errorf("local validator evmrpc URL is required")
	}
	params := genDoc.GetAutobahn()
	return &p2p.GigaValidatorConfig{
		GigaRouterCommonConfig: p2p.GigaRouterCommonConfig{
			AllowLocalAddrs:    fc.AllowLocalAddrs,
			DialInterval:       time.Duration(fc.DialInterval),
			ValidatorAddrs:     validatorAddrs,
			PersistentStateDir: fc.PersistentStateDir,
			App:                app,

			MaxInboundFullnodePeers: resolveMaxInboundFullnodePeers(fc.MaxInboundFullnodePeers),
		},
		ValidatorKey: validatorKey,
		EVMRPC:       *endpoint.URL,
		ViewTimeout: func(atypes.View) time.Duration {
			return params.GetViewTimeout()
		},
		ProposalTimeout:      params.GetViewTimeout(),
		MinRoadBlockInterval: params.GetMinRoadBlockInterval(),
		Producer: &producer.Config{
			MaxGasWantedPerBlock:    genDoc.ConsensusParams.Block.MaxGasWantedUint64(),
			MaxGasEstimatedPerBlock: genDoc.ConsensusParams.Block.MaxGasUint64(),
			MaxTxsPerBlock:          fc.MaxTxsPerBlock,
			BlockInterval:           params.GetLaneBlockInterval(),
			MaxConcurrentCheckTx:    fc.MaxConcurrentCheckTx,
		},
	}, nil
}

// buildGigaRouter picks validator-vs-fullnode by cfg.Mode:
// "validator" runs the validator path, any other mode runs as a fullnode.
// Mode is the operator's explicit role declaration, kept separate from
// live committee membership so a newly-joined committee member can finish
// catch-up as a fullnode before the operator flips to mode = "validator".
// A warning is logged if mode and address-book membership disagree so an
// operator misconfiguration is visible at startup.
//
// blockStore backs the returned router for its lifetime. The caller closes it.
// A fullnode finishes the pending restore that start names.
func buildGigaRouter(
	ctx context.Context,
	cfg *config.Config,
	nodeKey types.NodeKey,
	validatorKey utils.Option[atypes.SecretKey],
	app *abevm.Proxy,
	signer *abevm.Signer,
	genDoc *types.GenesisDoc,
	blockStore *ablockstore.Store,
	appHashBuilder builder.AppHashBuilder,
	persistentPeers []p2p.NodeAddress,
	start stateSyncStart,
) (p2p.GigaRouter, error) {
	_, validatorAddrs, err := loadAutobahnCommittee(cfg.AutobahnConfigFile)
	if err != nil {
		return nil, err
	}
	if valKey, ok := validatorKey.Get(); ok {
		_, inAddressBook := validatorAddrs[valKey.Public()]
		switch {
		case cfg.Mode == config.ModeValidator && !inAddressBook:
			logger.Warn("Autobahn: mode is \"validator\" but local validator key is not in the address book", "valKey", valKey.Public())
		case cfg.Mode != config.ModeValidator && inAddressBook:
			logger.Warn("Autobahn: local validator key is in the address book but mode is not \"validator\"; starting as fullnode", "mode", cfg.Mode)
		}
	}
	if cfg.Mode == config.ModeValidator {
		valKey, ok := validatorKey.Get()
		if !ok {
			return nil, fmt.Errorf("autobahn: mode = %q requires a local validator key", cfg.Mode)
		}
		// Remote signers aren't supported on the validator path —
		// autobahn signs in-process. Fullnodes don't sign and aren't
		// penalised for having priv-validator.laddr set.
		if cfg.PrivValidator.ListenAddr != "" {
			return nil, fmt.Errorf("autobahn does not support remote validator signers (priv-validator.laddr is set)")
		}
		valCfg, err := buildValidatorGigaConfig(cfg.AutobahnConfigFile, nodeKey, valKey, app, genDoc)
		if err != nil {
			return nil, fmt.Errorf("buildValidatorGigaConfig: %w", err)
		}
		stateDir, err := resolvePersistentStateDir(cfg.RootDir, valCfg.PersistentStateDir)
		if err != nil {
			return nil, err
		}
		valCfg.PersistentStateDir = stateDir
		valCfg.AppHashBuilder = appHashBuilder
		valCfg.HandshakeTimeout = utils.Some(cfg.P2P.HandshakeTimeout)
		valCfg.PersistentPeerIDs = persistentPeerIDSet(persistentPeers)
		logger.Info("Autobahn: starting as validator", "validators", len(valCfg.ValidatorAddrs))
		dataState, err := p2p.BuildDataState(&valCfg.GigaRouterCommonConfig, blockStore, app, genDoc.GenesisTime)
		if err != nil {
			return nil, err
		}
		giga, err := p2p.NewGigaValidatorRouter(valCfg, p2p.NodeSecretKey(nodeKey), dataState, signer)
		if err != nil {
			return nil, err
		}
		return giga, nil
	}
	fnCfg, err := buildFullnodeGigaConfig(cfg.AutobahnConfigFile, app, genDoc)
	if err != nil {
		return nil, fmt.Errorf("buildFullnodeGigaConfig: %w", err)
	}
	stateDir, err := resolvePersistentStateDir(cfg.RootDir, fnCfg.PersistentStateDir)
	if err != nil {
		return nil, err
	}
	fnCfg.PersistentStateDir = stateDir
	fnCfg.AppHashBuilder = appHashBuilder
	fnCfg.HandshakeTimeout = utils.Some(cfg.P2P.HandshakeTimeout)
	fnCfg.PersistentPeerIDs = persistentPeerIDSet(persistentPeers)
	logger.Info("Autobahn: starting as fullnode", "mode", cfg.Mode, "validators", len(validatorAddrs))
	dataState, err := buildFullnodeDataState(ctx, fnCfg, blockStore, genDoc.InitialHeight, genDoc.GenesisTime, start)
	if err != nil {
		return nil, err
	}
	giga, err := p2p.NewGigaFullnodeRouter(fnCfg, p2p.NodeSecretKey(nodeKey), dataState, signer)
	if err != nil {
		return nil, err
	}
	return giga, nil
}

// buildExecutor returns the Autobahn executor that runs the blocks in manager's
// BlockStore on app, with up to maxBlocksInFlight blocks in flight at once.
func buildExecutor(app *abevm.Proxy, signer *abevm.Signer, genDoc *types.GenesisDoc, manager *bootstrap.GigaStorageManager, maxBlocksInFlight int) *execution.Executor {
	return execution.New(&execution.Config{
		GenDoc:            genDoc,
		App:               app,
		Signer:            signer,
		AppHashBuilder:    manager.AppHashBuilder(),
		BlockStore:        manager.BlockStore(),
		MaxBlocksInFlight: maxBlocksInFlight,
	})
}

// resolvePersistentStateDir resolves a relative persistent state dir against the
// node's --home dir (mirrors config.go's rootify) and creates it if absent. An
// empty dir is an error: Autobahn has no in-memory storage mode.
func resolvePersistentStateDir(rootDir, dir string) (string, error) {
	if dir == "" {
		return "", errors.New("autobahn requires persistent_state_dir")
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(rootDir, dir)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("creating persistent state dir %q: %w", dir, err)
	}
	return dir, nil
}

// openAutobahnStorageManager opens the Giga storage set in Autobahn's
// persistent-state directory, laid out for nodeMode unless storage pins a mode,
// with the history archive when archiveConfig enables one and the data lake
// when dataLake enables it. The BlockDB opens with seed. It returns
// errDataLakeOnValidator for a validator with the data lake enabled.
func openAutobahnStorageManager(
	ctx context.Context,
	rootDir string,
	nodeMode string,
	fc *config.AutobahnFileConfig,
	storage gigaconfig.StorageConfig,
	archiveConfig gigaconfig.ArchiveConfig,
	dataLake gigaconfig.DataLakeConfig,
	genDoc *types.GenesisDoc,
	seed utils.Option[ablockstore.Seed],
) (*bootstrap.GigaStorageManager, error) {
	if dataLake.Enabled && nodeMode == config.ModeValidator {
		return nil, errDataLakeOnValidator
	}
	directory, err := resolvePersistentStateDir(rootDir, fc.PersistentStateDir)
	if err != nil {
		return nil, err
	}
	if err := removeStoppedImport(autobahnLayout(directory)); err != nil {
		return nil, err
	}
	storageConfig, err := buildGigaStorageConfig(directory, nodeMode, storage, genDoc, fc.EVMChainID)
	if err != nil {
		return nil, fmt.Errorf("build Autobahn storage config: %w", err)
	}
	blockConfig, err := buildAutobahnBlockDBConfig(dbutils.GetAutobahnBlockDBPath(directory), storage)
	if err != nil {
		return nil, fmt.Errorf("build Autobahn block DB config: %w", err)
	}
	blockConfig.Seed = seed
	storageConfig.BlockDBConfig = &blockConfig
	// SHORT-TERM HACK until the config framework is overhauled: the receipt DB and block DB write cache sizes come
	// from the node's mode and environment variables rather than config.
	// See sei-db/config/write_cache_size_hack.go.
	//nolint:gosec // containerMemoryLimit() is never negative.
	err = storageConfig.ApplyWriteCacheSizeHack(nodeMode == config.ModeValidator, uint64(containerMemoryLimit()))
	if err != nil {
		return nil, fmt.Errorf("apply the write cache size hack: %w", err)
	}
	storageConfig.RunningMarkerPath = filepath.Join(directory, "node_running")
	if archiveConfig.Enabled() {
		storageConfig.ArchiveConfig = &clickhouse.Config{
			Addr:     archiveConfig.ClickHouseAddr,
			Database: archiveConfig.Database,
			User:     archiveConfig.User,
			Password: archiveConfig.Password,
		}
	}
	storageConfig.DataLakeConfig = seidbconfig.NewGigaDataLakeConfig(
		dataLake.Enabled, dataLake.BucketURL, dataLake.StoreBlocks, dataLake.StoreAppQCs)
	return bootstrap.NewGigaStorageManager(ctx, storageConfig)
}

// buildAutobahnBlockDBConfig returns blockstore.DefaultConfig(dir) with the
// [giga.storage] BlockDB overrides applied. Fsync is always forced on.
func buildAutobahnBlockDBConfig(dir string, storage gigaconfig.StorageConfig) (ablockstore.Config, error) {
	cfg, err := ablockstore.DefaultConfig(dir)
	if err != nil {
		return ablockstore.Config{}, fmt.Errorf("blockstore.DefaultConfig: %w", err)
	}
	if storage.BlockDBRetention > 0 {
		cfg.RetentionTime = storage.BlockDBRetention
	}
	if storage.BlockDBGCPeriod > 0 {
		cfg.Litt.GCPeriod = storage.BlockDBGCPeriod
	}
	// NOT SAFE to set false: crash can lose acknowledged BlockDB writes.
	cfg.Litt.Fsync = true
	return *cfg, nil
}

// removeStoppedImport removes the staging dir of a state sync import into layout that stopped
// before its cleanup.
func removeStoppedImport(layout AutobahnLayout) (err error) {
	// A running import holds this lock, so its staging dir stays.
	lock, err := flatkv.LockRoot(layout.FlatKVDir)
	if err != nil {
		return fmt.Errorf("lock the FlatKV root (is a node or a state sync import running on this home?): %w", err)
	}
	defer func() { err = errors.Join(err, lock.Unlock()) }()
	return RemoveImportStaging(layout)
}

// buildGigaStorageConfig returns the store configs for directory with the [giga.storage]
// settings applied over the Autobahn defaults. The builder's first block is
// genDoc.InitialHeight.
func buildGigaStorageConfig(
	directory string,
	nodeMode string,
	storage gigaconfig.StorageConfig,
	genDoc *types.GenesisDoc,
	// The EVM chain ID that every app hash commits to.
	evmChainID uint64,
) (*seidbconfig.GigaStorageConfig, error) {
	storageConfig, err := seidbconfig.AutobahnStorageConfig(directory)
	if err != nil {
		return nil, err
	}
	storageConfig.AppHashBuilderConfig.ChainID = evmChainID
	activationHeight, err := gigaActivationHeight(genDoc)
	if err != nil {
		return nil, err
	}
	storageConfig.AppHashBuilderConfig.GigaActivationHeight = activationHeight
	storageConfig.PruningConfig.RollbackWindow = storage.RollbackWindow
	storageConfig.PruningConfig.LookbackWindow = storage.LookbackWindow
	storageConfig.PruningConfig.PruneInterval = storage.PruneInterval
	storageConfig.CheckpointConfig.TimeInterval = storage.CheckpointTimeInterval
	storageConfig.CheckpointConfig.BlockInterval = storage.CheckpointBlockInterval
	if resolveGigaStorageMode(nodeMode, storage.Mode) == gigaconfig.StorageModeFull {
		storageConfig.WithFullNodeMode()
	}
	storageConfig.ReceiptDBConfig.Enable = storage.Receipts
	if seidVersion := seiversion.Version; seidVersion != "" {
		storageConfig.AppHashBuilderConfig.HashLogConfig.Version = seidVersion
	}
	return storageConfig, nil
}

// gigaActivationHeight returns the first block that has an app hash on the chain that genDoc
// starts, which is its initial height.
func gigaActivationHeight(genDoc *types.GenesisDoc) (uint64, error) {
	initialHeight := int64(0)
	if genDoc != nil {
		initialHeight = genDoc.InitialHeight
	}
	if initialHeight < 1 {
		return 0, fmt.Errorf("initial height = %d, want >= 1", initialHeight)
	}
	//nolint:gosec // G115: InitialHeight is at least 1.
	return uint64(initialHeight), nil
}

// resolveGigaStorageMode returns the storage mode a node runs: the pinned one when set,
// otherwise the one matching its node mode.
func resolveGigaStorageMode(nodeMode string, pinned string) string {
	if pinned != gigaconfig.StorageModeAuto {
		return pinned
	}
	if nodeMode == config.ModeFull {
		return gigaconfig.StorageModeFull
	}
	return gigaconfig.StorageModeValidator
}

// persistentPeerIDSet returns the node IDs in peers.
func persistentPeerIDSet(peers []p2p.NodeAddress) map[types.NodeID]struct{} {
	ids := make(map[types.NodeID]struct{}, len(peers))
	for _, peer := range peers {
		ids[peer.NodeID] = struct{}{}
	}
	return ids
}

// resolveMaxInboundFullnodePeers: None ⇒ default, Some(0) ⇒ reject every
// inbound fullnode that is neither a persistent nor a block-sync peer, Some(n) ⇒ n. The default
// lives in the config package so giga_router doesn't carry an operator-facing knob.
func resolveMaxInboundFullnodePeers(o utils.Option[uint64]) int {
	if v, ok := o.Get(); ok {
		return int(v) //nolint:gosec // bounded by maxInboundFullnodePeers in giga_router_common
	}
	return config.DefaultMaxInboundFullnodePeers
}

// genesisMaxGas returns consensus_params.block.max_gas as uint64. Errors
// when missing or <= 0 (CometBFT uses -1 for "unlimited" which neither
// path supports).
func genesisMaxGas(genDoc *types.GenesisDoc) (uint64, error) {
	if genDoc.ConsensusParams == nil || genDoc.ConsensusParams.Block.MaxGas <= 0 {
		return 0, fmt.Errorf("%w (got %v)", ErrGenesisMaxGasInvalid, genDoc.ConsensusParams)
	}
	return uint64(genDoc.ConsensusParams.Block.MaxGas), nil //nolint:gosec // validated > 0 above
}

// buildFullnodeGigaConfig assembles the common config for a fullnode
// GigaRouter. No consensus/producer/mempool — fullnodes pull blocks rather
// than producing them and forward every EVM tx to the lane of its sender.
func buildFullnodeGigaConfig(
	autobahnConfigFile string,
	app *abevm.Proxy,
	genDoc *types.GenesisDoc,
) (*p2p.GigaRouterCommonConfig, error) {
	fc, validatorAddrs, err := loadAutobahnCommittee(autobahnConfigFile)
	if err != nil {
		return nil, err
	}
	if err := verifyCommitteeAddrs(fc.AllowLocalAddrs, validatorAddrs, utils.None[atypes.PublicKey]()); err != nil {
		return nil, err
	}
	// Validate the block gas budget before constructing the router.
	if _, err := genesisMaxGas(genDoc); err != nil {
		return nil, err
	}
	return &p2p.GigaRouterCommonConfig{
		AllowLocalAddrs:    fc.AllowLocalAddrs,
		DialInterval:       time.Duration(fc.DialInterval),
		ValidatorAddrs:     validatorAddrs,
		PersistentStateDir: fc.PersistentStateDir,
		App:                app,

		MaxInboundFullnodePeers: resolveMaxInboundFullnodePeers(fc.MaxInboundFullnodePeers),
	}, nil
}

// pacingRate returns the rate limit for a configured pacing interval.
func pacingRate(key string, interval time.Duration) (rate.Limit, error) {
	// rate.Every maps every non-positive interval to rate.Inf. A configured 0 means
	// "disable the limiter" and is honoured; a negative value is a typo that would
	// silently disable pacing instead. ValidateBasic rejects it wherever it runs,
	// but an already-deployed config never reaches ValidateBasic, so refuse it here
	// too rather than letting the two paths disagree about the same input.
	if interval < 0 {
		return 0, fmt.Errorf("p2p %v must not be negative, got %v", key, interval)
	}
	return rate.Every(interval), nil
}

// p2pRouterOptions returns the router's connection budget and pacing, derived
// from the p2p config.
func p2pRouterOptions(cfg *config.Config, ep p2p.Endpoint, privatePeerIDs []types.NodeID) (*p2p.RouterOptions, error) {
	// MaxConnections defaults to 64
	maxConns := 64
	if cfg.P2P.MaxConnections > 0 {
		maxConns = utils.Clamp[int](cfg.P2P.MaxConnections)
	}
	// MaxOutbound defaults to 20, unless MaxConnections<40,
	// then it defaults to half of the maxConnections.
	maxOutbound := min(20, (maxConns+1)/2)
	if m := cfg.P2P.MaxOutboundConnections; m != nil {
		maxOutbound = min(maxConns, utils.Clamp[int](*m))
	}
	// MaxInbound is simply MaxConnections - MaxOutbound,
	// because now we have totally separate inbound and outbound connection pools.
	// TODO(gprusak): eventually we should migrate configs to specify
	// MaxInbound and MaxOutbound explicitly, rather than doing the computation above.
	maxInbound := maxConns - maxOutbound
	connection := conn.DefaultMConnConfig()
	connection.FlushThrottle = cfg.P2P.FlushThrottleTimeout
	connection.SendRate = cfg.P2P.SendRate
	connection.RecvRate = cfg.P2P.RecvRate
	connection.MaxPacketMsgPayloadSize = cfg.P2P.MaxPacketMsgPayloadSize
	dialRate, err := pacingRate("dial-interval", cfg.P2P.DialInterval)
	if err != nil {
		return nil, err
	}
	acceptRate, err := pacingRate("accept-interval", cfg.P2P.AcceptInterval)
	if err != nil {
		return nil, err
	}
	return &p2p.RouterOptions{
		Endpoint:                      ep,
		MaxIncomingConnectionAttempts: utils.Some(cfg.P2P.MaxIncomingConnectionAttempts),
		MaxDialRate:                   dialRate,
		MaxAcceptRate:                 acceptRate,
		HandshakeTimeout:              utils.Some(cfg.P2P.HandshakeTimeout),
		DialTimeout:                   utils.Some(cfg.P2P.DialTimeout),
		PexOnHandshake:                cfg.P2P.PexReactor,
		PrivatePeers:                  privatePeerIDs,
		MaxInbound:                    utils.Some(maxInbound),
		MaxOutbound:                   utils.Some(maxOutbound),
		MaxConcurrentAccepts:          utils.Some(maxInbound),
		Connection:                    connection,
	}, nil
}

func createRouter(
	ctx context.Context,
	nodeInfoProducer func() *types.NodeInfo,
	nodeKey types.NodeKey,
	validatorKey utils.Option[atypes.SecretKey],
	cfg *config.Config,
	app utils.Option[*abevm.Proxy],
	signer utils.Option[*abevm.Signer],
	genDoc *types.GenesisDoc,
	dbProvider config.DBProvider,
	storageManager utils.Option[*bootstrap.GigaStorageManager],
	stateSync gigaconfig.StateSyncConfig,
	start stateSyncStart,
) (*p2p.Router, closer, utils.Option[*ablockstore.Store], error) {
	closer := func() error { return nil }
	noneDB := utils.None[*ablockstore.Store]()
	ep, err := p2p.ResolveEndpoint(nodeKey.ID().AddressString(cfg.P2P.ListenAddress))
	if err != nil {
		return nil, closer, noneDB, err
	}
	var privatePeerIDs []types.NodeID
	for _, id := range tmstrings.SplitAndTrimEmpty(cfg.P2P.PrivatePeerIDs, ",", " ") {
		privatePeerIDs = append(privatePeerIDs, types.NodeID(id))
	}

	options, err := p2pRouterOptions(cfg, ep, privatePeerIDs)
	if err != nil {
		return nil, closer, noneDB, err
	}
	if addr := cfg.P2P.ExternalAddress; addr != "" {
		nodeAddr, err := p2p.ParseNodeAddress(nodeKey.ID().AddressString(addr))
		if err != nil {
			return nil, closer, noneDB, fmt.Errorf("couldn't parse ExternalAddress %q: %w", cfg.P2P.ExternalAddress, err)
		}
		options.SelfAddress = utils.Some(nodeAddr)
	}

	for _, p := range tmstrings.SplitAndTrimEmpty(cfg.P2P.PersistentPeers, ",", " ") {
		address, err := p2p.ParseNodeAddress(p)
		if err != nil {
			return nil, closer, noneDB, fmt.Errorf("invalid peer address %q: %w", p, err)
		}
		options.PersistentPeers = append(options.PersistentPeers, address)
	}

	for _, p := range tmstrings.SplitAndTrimEmpty(cfg.P2P.BootstrapPeers, ",", " ") {
		address, err := p2p.ParseNodeAddress(p)
		if err != nil {
			return nil, closer, noneDB, fmt.Errorf("invalid peer address %q: %w", p, err)
		}
		options.BootstrapPeers = append(options.BootstrapPeers, address)
	}

	for _, p := range tmstrings.SplitAndTrimEmpty(cfg.P2P.BlockSyncPeers, ",", " ") {
		address, err := p2p.ParseNodeAddress(p)
		if err != nil {
			return nil, closer, noneDB, fmt.Errorf("invalid peer address %q: %w", p, err)
		}
		options.PersistentPeers = append(options.PersistentPeers, address)
		options.BlockSyncPeers = append(options.BlockSyncPeers, address.NodeID)
	}

	for _, p := range tmstrings.SplitAndTrimEmpty(cfg.P2P.UnconditionalPeerIDs, ",", " ") {
		options.UnconditionalPeers = append(options.UnconditionalPeers, types.NodeID(p))
	}
	// Wire up Autobahn if enabled. Role dispatch (validator vs fullnode)
	// happens inside buildGigaRouter based on cfg.Mode.
	// startStateSyncExport is nil unless this is an Autobahn node with [giga.state_sync] enabled.
	var startStateSyncExport func() error
	if cfg.AutobahnConfigFile != "" {
		logger.Info("Autobahn config enabled", "config_file", cfg.AutobahnConfigFile, "mode", cfg.Mode)
		proxyApp, ok := app.Get()
		if !ok {
			return nil, closer, noneDB, fmt.Errorf("autobahn requires an EVM application")
		}
		manager, ok := storageManager.Get()
		if !ok {
			return nil, closer, noneDB, fmt.Errorf("autobahn requires a storage manager")
		}
		giga, err := buildGigaRouter(
			ctx, cfg, nodeKey, validatorKey, proxyApp, signer.OrPanic("Autobahn requires a transaction signer"), genDoc,
			manager.BlockStore(), manager.AppHashBuilder(),
			options.PersistentPeers,
			start,
		)
		if err != nil {
			return nil, closer, noneDB, err
		}
		options.Giga = utils.Some(giga)
		if stateSync.Enabled {
			upload, err := stateSyncUpload(cfg.Mode, stateSync, genDoc.ChainID, string(nodeKey.ID()))
			if err != nil {
				return nil, closer, noneDB, err
			}
			startStateSyncExport = func() error {
				return startStateSyncExportOf(manager, upload)
			}
		}
	}

	peerDB, err := dbProvider(&config.DBContext{ID: "peerstore", Config: cfg})
	if err != nil {
		return nil, closer, noneDB, fmt.Errorf("unable to initialize peer store: %w", err)
	}
	closer = peerDB.Close
	router, err := p2p.NewRouter(
		p2p.NodeSecretKey(nodeKey),
		nodeInfoProducer,
		peerDB,
		options,
	)
	if err != nil {
		return nil, closer, noneDB, fmt.Errorf("p2p.NewRouter(): %w", err)
	}
	// After the last step that can fail, so a failed createRouter leaves no export running.
	if startStateSyncExport != nil {
		if err := startStateSyncExport(); err != nil {
			return nil, closer, noneDB, err
		}
	}
	return router, closer, noneDB, nil
}

// stateSyncUpload returns the state sync snapshot upload of node nodeID of chain chainID, or None
// when stateSync does not enable it. It returns an error when mode is the validator mode.
func stateSyncUpload(
	mode string,
	stateSync gigaconfig.StateSyncConfig,
	chainID string,
	nodeID string,
) (utils.Option[bootstrap.StateSyncUploadConfig], error) {
	none := utils.None[bootstrap.StateSyncUploadConfig]()
	if !stateSync.SnapshotUpload {
		return none, nil
	}
	if mode == config.ModeValidator {
		return none, fmt.Errorf("%s: a validator does not upload state sync snapshots", gigaconfig.FlagStateSyncSnapshotUpload)
	}
	store, err := ssarchive.NewS3Store(context.Background(), stateSync.SnapshotBucket, stateSync.SnapshotRegion)
	if err != nil {
		return none, fmt.Errorf("state sync snapshot store: %w", err)
	}
	return utils.Some(bootstrap.StateSyncUploadConfig{
		Store:    store,
		ChainID:  chainID,
		NodeID:   nodeID,
		Interval: stateSync.SnapshotUploadInterval,
	}), nil
}

// startStateSyncExportOf starts the state sync proof export of manager, and the snapshot upload
// when upload is present.
func startStateSyncExportOf(
	manager *bootstrap.GigaStorageManager,
	upload utils.Option[bootstrap.StateSyncUploadConfig],
) error {
	if err := manager.StartStateSyncProofExport(); err != nil {
		return fmt.Errorf("start state sync proof export: %w", err)
	}
	if cfg, ok := upload.Get(); ok {
		if err := manager.StartStateSyncUpload(cfg); err != nil {
			return fmt.Errorf("start state sync snapshot upload: %w", err)
		}
	}
	return nil
}

func makeNodeInfo(
	cfg *config.Config,
	nodeKey types.NodeKey,
	eventSinks []indexer.EventSink,
	genDoc *types.GenesisDoc,
	versionInfo version.Consensus,
	mempoolP2PEnabled bool,
) (types.NodeInfo, error) {

	txIndexerStatus := "off"

	if indexer.IndexingEnabled(eventSinks) {
		txIndexerStatus = "on"
	}

	channels := []byte{
		byte(blocksync.BlockSyncChannel),
		byte(consensus.StateChannel),
		byte(consensus.DataChannel),
		byte(consensus.VoteChannel),
		byte(consensus.VoteSetBitsChannel),
	}
	if mempoolP2PEnabled {
		channels = append(channels, byte(mempoolreactor.MempoolChannel))
	}
	channels = append(channels,
		byte(evidence.EvidenceChannel),
		byte(statesync.SnapshotChannel),
		byte(statesync.ChunkChannel),
		byte(statesync.LightBlockChannel),
		byte(statesync.ParamsChannel),
	)

	nodeInfo := types.NodeInfo{
		ProtocolVersion: types.ProtocolVersion{
			P2P:   version.P2PProtocol, // global
			Block: versionInfo.Block,
			App:   versionInfo.App,
		},
		NodeID:   nodeKey.ID(),
		Network:  genDoc.ChainID,
		Version:  version.TMVersion,
		Channels: channels,
		Moniker:  cfg.Moniker,
		Other: types.NodeInfoOther{
			TxIndex:    txIndexerStatus,
			RPCAddress: cfg.RPC.ListenAddress,
		},
	}

	if cfg.P2P.PexReactor {
		nodeInfo.Channels = append(nodeInfo.Channels, pex.PexChannel)
	}

	nodeInfo.ListenAddr = cfg.P2P.ExternalAddress
	if nodeInfo.ListenAddr == "" {
		nodeInfo.ListenAddr = cfg.P2P.ListenAddress
	}

	return nodeInfo, nodeInfo.Validate()
}

func makeSeedNodeInfo(
	cfg *config.Config,
	nodeKey types.NodeKey,
	genDoc *types.GenesisDoc,
	state sm.State,
) (types.NodeInfo, error) {
	nodeInfo := types.NodeInfo{
		ProtocolVersion: types.ProtocolVersion{
			P2P:   version.P2PProtocol, // global
			Block: state.Version.Consensus.Block,
			App:   state.Version.Consensus.App,
		},
		NodeID:  nodeKey.ID(),
		Network: genDoc.ChainID,
		Version: version.TMVersion,
		Channels: []byte{
			pex.PexChannel,
		},
		Moniker: cfg.Moniker,
		Other: types.NodeInfoOther{
			TxIndex:    "off",
			RPCAddress: cfg.RPC.ListenAddress,
		},
	}

	nodeInfo.ListenAddr = cfg.P2P.ExternalAddress
	if nodeInfo.ListenAddr == "" {
		nodeInfo.ListenAddr = cfg.P2P.ListenAddress
	}

	return nodeInfo, nodeInfo.Validate()
}

func createAndStartPrivValidatorSocketClient(
	ctx context.Context,
	listenAddr, chainID string,
) (types.PrivValidator, error) {

	pve, err := privval.NewSignerListener(listenAddr)
	if err != nil {
		return nil, fmt.Errorf("starting validator listener: %w", err)
	}

	pvsc, err := privval.NewSignerClient(ctx, pve, chainID)
	if err != nil {
		return nil, fmt.Errorf("starting validator client: %w", err)
	}

	// try to get a pubkey from private validate first time
	_, err = pvsc.GetPubKey(ctx)
	if err != nil {
		return nil, fmt.Errorf("can't get pubkey: %w", err)
	}

	const (
		timeout = 100 * time.Millisecond
		maxTime = 5 * time.Second
		retries = int(maxTime / timeout)
	)
	pvscWithRetries := privval.NewRetrySignerClient(pvsc, retries, timeout)

	return pvscWithRetries, nil
}

func createAndStartPrivValidatorGRPCClient(
	ctx context.Context,
	cfg *config.Config,
	chainID string,
) (types.PrivValidator, error) {
	pvsc, err := tmgrpc.DialRemoteSigner(
		ctx,
		cfg.PrivValidator,
		chainID,
		cfg.Instrumentation.Prometheus,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to start private validator: %w", err)
	}

	// try to get a pubkey from private validate first time
	_, err = pvsc.GetPubKey(ctx)
	if err != nil {
		return nil, fmt.Errorf("can't get pubkey: %w", err)
	}

	return pvsc, nil
}

func createPrivval(ctx context.Context, conf *config.Config, genDoc *types.GenesisDoc, defaultPV *privval.FilePV) (types.PrivValidator, error) {
	if conf.PrivValidator.ListenAddr != "" {
		protocol, _ := tmnet.ProtocolAndAddress(conf.PrivValidator.ListenAddr)
		// FIXME: we should return un-started services and
		// then start them later.
		switch protocol {
		case "grpc":
			privValidator, err := createAndStartPrivValidatorGRPCClient(ctx, conf, genDoc.ChainID)
			if err != nil {
				return nil, fmt.Errorf("error with private validator grpc client: %w", err)
			}
			return privValidator, nil
		default:
			privValidator, err := createAndStartPrivValidatorSocketClient(
				ctx,
				conf.PrivValidator.ListenAddr,
				genDoc.ChainID,
			)
			if err != nil {
				return nil, fmt.Errorf("error with private validator socket client: %w", err)

			}
			return privValidator, nil
		}
	}

	return defaultPV, nil
}
