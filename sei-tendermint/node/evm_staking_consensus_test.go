package node

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	dbm "github.com/tendermint/tm-db"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	ablockstore "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/version"
)

// stakingNetworkEpochLength is the epoch length of the staking test network.
const stakingNetworkEpochLength atypes.RoadHeight = 30

// stakingNetworkSelfDelegation is each validator's self-delegation at genesis, in SEI.
const stakingNetworkSelfDelegation = 25

// stakingNetworkValidator is one validator of an in-process Autobahn network,
// built from its autobahn config as makeNode builds a validator.
type stakingNetworkValidator struct {
	key      atypes.SecretKey
	operator testAccount
	app      abevm.Application
	router   *p2p.GigaRouterCommon
	blocks   *ablockstore.Store
	// firstRoad is the first road of epoch 0.
	firstRoad atypes.RoadHeight
	// run runs the validator's p2p router, consensus and execution until ctx
	// is done.
	run func(ctx context.Context) error
}

// stakingNetwork is four validators that run consensus over TCP on localhost,
// with gov and staking enabled and every validator self-delegating
// stakingNetworkSelfDelegation SEI.
type stakingNetwork struct {
	validators []*stakingNetworkValidator
	// delegator holds 1000 SEI and no stake at genesis.
	delegator testAccount
	ethSigner ethtypes.Signer
}

// newStakingNetwork writes one autobahn config per validator and builds each
// validator's application, router and executor as makeNode does. Each
// validator's storage closes when the test ends.
func newStakingNetwork(t *testing.T) *stakingNetwork {
	t.Helper()
	return newStakingNetworkWithGovParams(t, gov.DefaultParams())
}

func newStakingNetworkWithGovParams(t *testing.T, govParams gov.Params) *stakingNetwork {
	t.Helper()
	net := &stakingNetwork{delegator: newTestAccount(t, "staking-network-delegator")}
	alloc := map[common.Address]types.EVMGenesisAccount{
		net.delegator.address: stakingTestAccount(sei(1_000)),
	}
	var entries []config.AutobahnValidator
	var nodeKeys []types.NodeKey
	for i := range 4 {
		v := &stakingNetworkValidator{
			key:      atypes.SecretKeyFromED25519(ed25519.TestSecretKey(fmt.Appendf(nil, "staking-network-validator-%d", i))),
			operator: newTestAccount(t, fmt.Sprintf("staking-network-operator-%d", i)),
		}
		nodeKey := makeTestNodeKey(fmt.Appendf(nil, "staking-network-node-%d", i))
		addr := tcp.TestReserveAddr()
		entries = append(entries, config.AutobahnValidator{
			ValidatorKey: v.key.Public(),
			NodeKey:      atypes.NodeSecretKeyFromED25519(ed25519.SecretKey(nodeKey)).Public(),
			Address:      tcp.HostPort{Hostname: addr.Addr().String(), Port: addr.Port()},
			EVMVoter:     utils.Some(common.BigToAddress(big.NewInt(int64(0xc0 + i)))),
			EVMStake: utils.Some(config.EVMGenesisStake{
				Operator:          v.operator.address,
				SelfDelegation:    seiAmount(stakingNetworkSelfDelegation),
				MinSelfDelegation: seiAmount(1),
			}),
		})
		alloc[v.operator.address] = stakingTestAccount(sei(stakingNetworkSelfDelegation + 1))
		net.validators = append(net.validators, v)
		nodeKeys = append(nodeKeys, nodeKey)
	}

	genesisValidators := make([]types.AutobahnGenesisValidator, len(entries))
	for i, entry := range entries {
		genesisValidators[i] = types.AutobahnGenesisValidator{ValidatorKey: entry.ValidatorKey}
	}

	params := types.DefaultConsensusParams()
	params.Block.MaxGas = testGenesisMaxGas
	genDoc := &types.GenesisDoc{
		ChainID:         "staking-network",
		InitialHeight:   1,
		ConsensusParams: params,
		Autobahn: utils.Some(types.AutobahnParams{
			EVMChainID:   utils.Some(jsonutil.Uint64(testEVMChainID)),
			ViewTimeout:  utils.Some(jsonutil.Duration(500 * time.Millisecond)),
			RoadInterval: utils.Some(jsonutil.Duration(50 * time.Millisecond)),
			EpochLength:  utils.Some(jsonutil.Uint64(stakingNetworkEpochLength)),
			EVMAlloc:     alloc,
			Validators:   genesisValidators,
		}),
	}
	require.NoError(t, genDoc.ValidateAndComplete())

	for i, v := range net.validators {
		fc := defaultFileConfig(t, entries)
		fc.DialInterval = jsonutil.Duration(100 * time.Millisecond)
		fc.EVMGovernance = utils.Some(config.EVMGovernance{Params: config.NewEVMGovernanceParams(govParams)})
		fc.EVMStaking = utils.Some(config.EVMStaking{})
		cfg := config.TestConfig().SetRoot(t.TempDir())
		cfg.Mode = config.ModeValidator
		cfg.P2P.ListenAddress = "tcp://" + entries[i].Address.String()
		cfg.AutobahnConfigFile = writeAutobahnConfig(t, fc)
		buildStakingNetworkValidator(t, v, cfg, nodeKeys[i], genDoc)
	}
	net.ethSigner = ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(net.validators[0].app.EvmChainID()))
	return net
}

// buildStakingNetworkValidator builds v's application, router and executor
// from cfg as makeNode does. v's storage closes when the test ends.
func buildStakingNetworkValidator(t *testing.T, v *stakingNetworkValidator, cfg *config.Config, nodeKey types.NodeKey, genDoc *types.GenesisDoc) {
	t.Helper()
	app, manager, start, err := makeEVMApplication(storageContext(t), cfg, gigaconfig.DefaultConfig, genDoc)
	require.NoError(t, err)
	proxy := abevm.NewProxy(app)
	signer := abevm.NewSigner(ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(app.EvmChainID())), 1<<10, 0)
	nodeInfo, err := makeNodeInfo(cfg, nodeKey, nil, genDoc, version.Consensus{Block: version.BlockProtocol}, false)
	require.NoError(t, err)
	memDB := func(*config.DBContext) (dbm.DB, error) { return dbm.NewMemDB(), nil }
	router, peerCloser, _, err := createRouter(
		t.Context(), func() *types.NodeInfo { return &nodeInfo }, nodeKey, utils.Some(v.key), cfg,
		utils.Some(proxy), utils.Some(signer), genDoc, memDB, utils.Some(manager), gigaconfig.StateSyncConfig{}, start,
	)
	require.NoError(t, err)
	// As closeGigaStorage does: settle the commits in flight, then close storage.
	t.Cleanup(func() { require.NoError(t, errors.Join(app.AwaitCommits(), manager.Close(), peerCloser())) })
	giga := router.Giga().OrPanic("an Autobahn validator has a giga router")
	executor := buildExecutor(proxy, signer, genDoc, manager, gigaconfig.DefaultConfig.Execution.MaxBlocksInFlight)
	registry, err := app.EpochRegistry()
	require.NoError(t, err)
	first, err := registry.Epoch(0)
	require.NoError(t, err)

	require.Equal(t, utils.OrPanic1(genDoc.GetAutobahn().GetEpochParams()), first.Params())
	v.app, v.router, v.blocks, v.firstRoad = app, giga.Common(), manager.BlockStore(), first.RoadRange().First
	v.run = func(ctx context.Context) error {
		return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			s.SpawnBgNamed("p2p", func() error { return utils.IgnoreCancel(router.Run(ctx)) })
			s.SpawnNamed("giga", func() error { return utils.IgnoreCancel(giga.Run(ctx)) })
			s.SpawnNamed("execution", func() error { return utils.IgnoreCancel(executor.Run(ctx)) })
			return nil
		})
	}
}

// runningValidator is a validator running in a scope.
type runningValidator struct {
	cancel  context.CancelFunc
	stopped scope.JoinHandle[struct{}]
}

// start runs v in s until ctx is done or the returned validator stops.
func (v *stakingNetworkValidator) start(ctx context.Context, s scope.Scope) runningValidator {
	ctx, cancel := context.WithCancel(ctx)
	stopped := s.Spawn1(func() (struct{}, error) { return struct{}{}, v.run(ctx) })
	return runningValidator{cancel: cancel, stopped: stopped}
}

// stop stops the validator and waits until it has.
func (r runningValidator) stop(ctx context.Context) error {
	r.cancel()
	_, err := r.stopped.Join(ctx)
	return err
}

// waitForBlock waits until v has executed EVM block height.
func (v *stakingNetworkValidator) waitForBlock(ctx context.Context, height atypes.RoadHeight) error {
	_, err := v.app.EvmBlockNumber().Wait(ctx, func(head int64) bool { return atypes.RoadHeight(head) >= height }) //nolint:gosec // block numbers are non-negative
	return err
}

// commitQC returns the commit QC of road in v's block store, waiting until
// consensus has committed it.
func (v *stakingNetworkValidator) commitQC(ctx context.Context, road atypes.RoadHeight) (*atypes.FullCommitQC, error) {
	block, err := v.blocks.WaitForBlock(ctx, road)
	if err != nil {
		return nil, err
	}
	return block.QC(), nil
}

// committedRoad returns the newest road v's consensus has committed.
func (v *stakingNetworkValidator) committedRoad() (atypes.RoadHeight, error) {
	status, ok := v.blocks.Status().Get()
	if !ok {
		return 0, errors.New("the block store holds no committed road")
	}
	return status.NextBlock - 1, nil
}

// epoch returns epoch index of v's epoch registry, the epochs consensus runs
// on, once v has executed the road that derives it.
func (v *stakingNetworkValidator) epoch(ctx context.Context, index atypes.EpochIndex) (*atypes.Epoch, error) {
	// Epochs 0 and 1 are genesis epochs, and the last road of epoch e-2
	// derives epoch e.
	if index >= 2 {
		if err := v.waitForBlock(ctx, v.firstRoad+atypes.RoadHeight(index-1)*stakingNetworkEpochLength-1); err != nil {
			return nil, err
		}
	}
	registry, err := v.app.EpochRegistry()
	if err != nil {
		return nil, err
	}
	return registry.Epoch(index)
}

// checkCommittee returns an error unless epoch index of v's epoch registry has
// a committee of weights.
func (v *stakingNetworkValidator) checkCommittee(ctx context.Context, index atypes.EpochIndex, weights map[atypes.PublicKey]uint64) error {
	e, err := v.epoch(ctx, index)
	if err != nil {
		return err
	}
	return utils.TestDiff(weights, committeeWeights(e))
}

// stagedOperations returns delegator's staged operations in v's state, waiting
// until it has one.
func (v *stakingNetworkValidator) stagedOperations(ctx context.Context, delegator common.Address) ([]staking.StagedOperation, error) {
	var staged []staking.StagedOperation
	var queryErr error
	// The block that stages it is not known in advance, and committed state
	// trails the receipt head, so each new block reads the state again.
	if _, err := v.app.EvmBlockNumber().Wait(ctx, func(int64) bool {
		staged, queryErr = stagedOperations(ctx, v.app, delegator)
		return queryErr != nil || len(staged) > 0
	}); err != nil {
		return nil, err
	}
	return staged, queryErr
}

// weights returns each validator's key weighted by weight[i].
func (net *stakingNetwork) weights(weight ...uint64) map[atypes.PublicKey]uint64 {
	weights := map[atypes.PublicKey]uint64{}
	for i, v := range net.validators {
		weights[v.key.Public()] = weight[i]
	}
	return weights
}

// committeeWeights returns the voting weight of each member of e's committee.
func committeeWeights(e *atypes.Epoch) map[atypes.PublicKey]uint64 {
	weights := map[atypes.PublicKey]uint64{}
	for lane := range e.Committee().Lanes().All() {
		weights[lane.Validator] = e.Committee().Weight(lane.Validator)
	}
	return weights
}

// withWeights returns e with a committee of weights in place of its own.
func withWeights(e *atypes.Epoch, weights map[atypes.PublicKey]uint64) (*atypes.Epoch, error) {
	committee, err := atypes.NewCommittee(e.Committee().ChainID(), weights)
	if err != nil {
		return nil, err
	}
	return atypes.NewEpoch(e.EpochIndex(), e.RoadRange().First, committee, e.Params()), nil
}

// quorumsHeld returns the names of the committees in others that road's
// commit QC in v's block store holds a quorum of. It returns an error unless
// the QC verifies against its epoch, whose committee must be want.
func (v *stakingNetworkValidator) quorumsHeld(ctx context.Context, road atypes.RoadHeight, want map[atypes.PublicKey]uint64, others map[string]map[atypes.PublicKey]uint64) ([]string, error) {
	qc, err := v.commitQC(ctx, road)
	if err != nil {
		return nil, err
	}
	parent, err := v.commitQC(ctx, road-1)
	if err != nil {
		return nil, err
	}
	e, err := v.epoch(ctx, qc.QC().View().EpochIndex)
	if err != nil {
		return nil, err
	}
	if err := utils.TestDiff(want, committeeWeights(e)); err != nil {
		return nil, fmt.Errorf("its epoch's committee: %w", err)
	}
	if err := qc.Verify(e, utils.Some(parent.QC())); err != nil {
		return nil, fmt.Errorf("does not verify against its epoch: %w", err)
	}
	var held []string
	for name, weights := range others {
		other, err := withWeights(e, weights)
		if err != nil {
			return nil, err
		}
		if qc.Verify(other, utils.Some(parent.QC())) == nil {
			held = append(held, name)
		}
	}
	return held, nil
}

func TestEVMOnlyStakingDelegationChangesTheCommitteeConsensusRunsOn(t *testing.T) {
	net := newStakingNetwork(t)
	a := net.validators[0]
	delegation := signedStakingTx(t, net.ethSigner, net.delegator, 0, sei(300), staking.DelegateMethod, a.operator.address)
	configured := net.weights(1, 1, 1, 1)
	genesis := net.weights(25, 25, 25, 25)
	delegated := net.weights(325, 25, 25, 25)

	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		running := make([]runningValidator, len(net.validators))
		for i, v := range net.validators {
			running[i] = v.start(ctx, s)
		}

		if err := a.checkCommittee(ctx, 0, configured); err != nil {
			return fmt.Errorf("consensus starts on the configured validators at unit weight: %w", err)
		}
		if err := a.checkCommittee(ctx, 2, genesis); err != nil {
			return fmt.Errorf("from epoch 2, consensus runs on the genesis stakes: %w", err)
		}
		second, err := a.epoch(ctx, 2)
		if err != nil {
			return err
		}
		if _, err := a.commitQC(ctx, second.RoadRange().First); err != nil {
			return err
		}

		// The delegator stakes 300 SEI with A through A's router, while consensus runs.
		if _, err := a.router.InsertTx(ctx, delegation); err != nil {
			return err
		}
		staged, err := a.stagedOperations(ctx, net.delegator.address)
		if err != nil {
			return err
		}
		// An operation staged for epoch e takes effect at e's end, and the end of
		// epoch e-1 derives epoch e+1's committee from a snapshot that counts it.
		effective := atypes.EpochIndex(staged[0].Epoch + 1)
		if err := a.checkCommittee(ctx, effective-1, genesis); err != nil {
			return fmt.Errorf("epoch %d is derived without the delegation: %w", effective-1, err)
		}
		for i, v := range net.validators {
			if err := v.checkCommittee(ctx, effective, delegated); err != nil {
				return fmt.Errorf("validator %d derives epoch %d with the delegation: %w", i, effective, err)
			}
		}
		delegatedEpoch, err := a.epoch(ctx, effective)
		if err != nil {
			return err
		}
		if _, err := a.commitQC(ctx, delegatedEpoch.RoadRange().First); err != nil {
			return err
		}
		// AppQCs are applied in road order, so A cannot leave the delegated epoch until
		// the genesis committee has certified the last road before it.
		if _, err := a.router.TestData().AppQC(ctx, delegatedEpoch.RoadRange().First-1); err != nil {
			return err
		}

		// Under the delegated weights A alone holds a commit quorum, so consensus
		// keeps committing once the others stop, until it has certified two
		// epochs of roads that hold no quorum of the genesis or configured
		// committees.
		for _, v := range running[1:] {
			if err := v.stop(ctx); err != nil {
				return err
			}
		}
		last, err := a.committedRoad()
		if err != nil {
			return err
		}
		others := map[string]map[atypes.PublicKey]uint64{"genesis stakes": genesis, "configured validators": configured}
		var alone atypes.RoadHeight
		for road := last + 1; alone < 2*stakingNetworkEpochLength; road++ {
			held, err := a.quorumsHeld(ctx, road, delegated, others)
			if err != nil {
				return fmt.Errorf("road %d: %w", road, err)
			}
			// The others vote on a road once they hold the previous road's commit
			// QC, so the roads A commits right after the stop can still carry
			// votes they cast before it.
			if len(held) > 0 {
				alone = 0
			} else {
				alone++
			}
		}
		return running[0].stop(ctx)
	}))
}
