package node

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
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

// stakingNetworkTimeout bounds each wait on the staking test network.
const stakingNetworkTimeout = 2 * time.Minute

// stakingNetworkValidator is one validator of an in-process Autobahn network,
// built from its autobahn config as makeNode builds a validator.
type stakingNetworkValidator struct {
	key      atypes.SecretKey
	operator testAccount
	app      abevm.Application
	router   *p2p.GigaRouterCommon
	blocks   *ablockstore.Store
	// stop stops the validator and closes its storage. It returns the first
	// error the validator failed with.
	stop func() error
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

// startStakingNetwork writes one autobahn config per validator, builds each
// validator's application, router and executor as makeNode does, and runs
// them until the test ends.
func startStakingNetwork(t *testing.T) *stakingNetwork {
	t.Helper()
	net := &stakingNetwork{delegator: newTestAccount(t, "staking-network-delegator")}
	alloc := map[common.Address]config.EVMGenesisAccount{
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
			NodeKey:      p2p.NodeSecretKey(nodeKey).Public(),
			Address:      tcp.HostPort{Hostname: addr.Addr().String(), Port: addr.Port()},
			EVMVoter:     utils.Some(common.BigToAddress(big.NewInt(int64(0xc0 + i)))),
			EVMStake: utils.Some(config.EVMGenesisStake{
				Operator:          v.operator.address,
				SelfDelegation:    sei(stakingNetworkSelfDelegation),
				MinSelfDelegation: sei(1),
			}),
		})
		alloc[v.operator.address] = stakingTestAccount(sei(stakingNetworkSelfDelegation + 1))
		net.validators = append(net.validators, v)
		nodeKeys = append(nodeKeys, nodeKey)
	}

	params := types.DefaultConsensusParams()
	params.Block.MaxGas = testGenesisMaxGas
	genDoc := &types.GenesisDoc{
		ChainID:         "staking-network",
		InitialHeight:   1,
		ConsensusParams: params,
		Autobahn: utils.Some(types.AutobahnParams{
			ViewTimeout:       500 * time.Millisecond,
			EpochLength:       stakingNetworkEpochLength,
			LaneBlockInterval: 50 * time.Millisecond,
		}),
	}
	require.NoError(t, genDoc.ValidateAndComplete())

	for i, v := range net.validators {
		fc := defaultFileConfig(t, entries)
		fc.AllowEmptyBlocks = true
		fc.DialInterval = utils.Duration(100 * time.Millisecond)
		fc.EnableEvmProxy = utils.Some(false)
		fc.EVMGovernance = utils.Some(config.EVMGovernance{Params: config.NewEVMGovernanceParams(gov.DefaultParams())})
		fc.EVMStaking = utils.Some(config.EVMStaking{})
		fc.EVMAlloc = utils.Some(alloc)
		cfg := config.TestConfig().SetRoot(t.TempDir())
		cfg.Mode = config.ModeValidator
		cfg.P2P.ListenAddress = "tcp://" + entries[i].Address.String()
		cfg.AutobahnConfigFile = writeAutobahnConfig(t, fc)
		startStakingNetworkValidator(t, v, cfg, nodeKeys[i], genDoc)
	}
	net.ethSigner = ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(net.validators[0].app.EvmChainID()))
	return net
}

// startStakingNetworkValidator builds v's application, router and executor
// from cfg as makeNode does, and runs them until v stops.
func startStakingNetworkValidator(t *testing.T, v *stakingNetworkValidator, cfg *config.Config, nodeKey types.NodeKey, genDoc *types.GenesisDoc) {
	t.Helper()
	app, manager, start, err := makeEVMApplication(storageContext(t), cfg, gigaconfig.DefaultConfig, genDoc)
	require.NoError(t, err)
	proxy := abevm.NewProxy(app)
	signer := abevm.NewSigner(ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(app.EvmChainID())), 1<<10, 0)
	nodeInfo, err := makeNodeInfo(cfg, nodeKey, nil, genDoc, version.Consensus{Block: version.BlockProtocol}, false)
	require.NoError(t, err)
	memDB := func(*config.DBContext) (dbm.DB, error) { return dbm.NewMemDB(), nil }
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	router, peerCloser, _, err := createRouter(
		ctx, func() *types.NodeInfo { return &nodeInfo }, nodeKey, utils.Some(v.key), cfg,
		utils.Some(proxy), utils.Some(signer), genDoc, memDB, utils.Some(manager), gigaconfig.StateSyncConfig{}, start,
	)
	require.NoError(t, err)
	giga := router.Giga().OrPanic("an Autobahn validator has a giga router")
	executor := buildExecutor(proxy, signer, genDoc, manager, gigaconfig.DefaultConfig.Execution.MaxBlocksInFlight)

	done := make(chan error, 1)
	go func() {
		done <- scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
			s.SpawnBgNamed("p2p", func() error { return utils.IgnoreCancel(router.Run(ctx)) })
			s.SpawnNamed("giga", func() error { return utils.IgnoreCancel(giga.Run(ctx)) })
			s.SpawnNamed("execution", func() error { return utils.IgnoreCancel(executor.Run(ctx)) })
			return nil
		})
	}()
	v.app, v.router, v.blocks = app, giga.Common(), manager.BlockStore()
	v.stop = sync.OnceValue(func() error {
		cancel()
		runErr := <-done
		// As closeGigaStorage does: settle the commits in flight, then close storage.
		return errors.Join(runErr, app.AwaitCommits(), manager.Close(), peerCloser())
	})
	t.Cleanup(func() { require.NoError(t, v.stop()) })
}

// commitQC returns the commit QC of road in v's block store, waiting until
// consensus has committed it.
func (v *stakingNetworkValidator) commitQC(t *testing.T, road atypes.RoadHeight) *atypes.FullCommitQC {
	t.Helper()
	var qc *atypes.FullCommitQC
	waitUntil(t, fmt.Sprintf("consensus to commit road %d", road), func() bool {
		stored, err := v.blocks.ReadQC(road)
		require.NoError(t, err)
		var ok bool
		qc, ok = stored.Get()
		return ok
	})
	return qc
}

// committedRoad returns the newest road v's consensus has committed.
func (v *stakingNetworkValidator) committedRoad(t *testing.T) atypes.RoadHeight {
	t.Helper()
	status, ok := v.blocks.Status().Get()
	require.True(t, ok, "the block store holds a committed road")
	return status.NextBlock - 1
}

// epoch returns epoch index of v's epoch registry, the epochs consensus runs
// on, waiting until the registry holds it.
func (v *stakingNetworkValidator) epoch(t *testing.T, index atypes.EpochIndex) *atypes.Epoch {
	t.Helper()
	var e *atypes.Epoch
	waitUntil(t, fmt.Sprintf("the epoch registry to hold epoch %d", index), func() bool {
		registry, err := v.app.EpochRegistry()
		require.NoError(t, err)
		var lookupErr error
		e, lookupErr = registry.Epoch(index)
		return lookupErr == nil
	})
	return e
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
func withWeights(t *testing.T, e *atypes.Epoch, weights map[atypes.PublicKey]uint64) *atypes.Epoch {
	t.Helper()
	committee, err := atypes.NewCommittee(weights)
	require.NoError(t, err)
	return atypes.NewEpoch(e.EpochIndex(), e.RoadRange(), committee)
}

// waitUntil waits until cond holds, failing the test after stakingNetworkTimeout.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(stakingNetworkTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", stakingNetworkTimeout, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestEVMOnlyStakingDelegationChangesTheCommitteeConsensusRunsOn(t *testing.T) {
	net := startStakingNetwork(t)
	a := net.validators[0]

	configured := net.weights(1, 1, 1, 1)
	require.Equal(t, configured, committeeWeights(a.epoch(t, 0)), "consensus starts on the configured validators at unit weight")
	genesis := net.weights(25, 25, 25, 25)
	require.Equal(t, genesis, committeeWeights(a.epoch(t, 2)), "from epoch 2, consensus runs on the genesis stakes")
	a.commitQC(t, a.epoch(t, 2).RoadRange().First)

	// The delegator stakes 300 SEI with A through A's router, while consensus runs.
	_, err := a.router.InsertTx(t.Context(), signedStakingTx(t, net.ethSigner, net.delegator, 0, sei(300), staking.DelegateMethod, a.operator.address))
	require.NoError(t, err)
	var staged []staking.StagedOperation
	waitUntil(t, "the delegation to be staged", func() bool {
		staged = stagedOperations(t, a.app, net.delegator.address)
		return len(staged) > 0
	})
	// An operation staged for epoch e takes effect at e's end, and the end of
	// epoch e-1 derives epoch e+1's committee from a snapshot that counts it.
	effective := atypes.EpochIndex(staged[0].Epoch + 1)
	delegated := net.weights(325, 25, 25, 25)
	require.Equal(t, genesis, committeeWeights(a.epoch(t, effective-1)), "the epoch before was derived without the delegation")
	require.Equal(t, delegated, committeeWeights(a.epoch(t, effective)), "epoch %d is derived with it", effective)
	for i, v := range net.validators[1:] {
		require.Equal(t, delegated, committeeWeights(v.epoch(t, effective)), "validator %d derives the same committee", i+1)
	}
	a.commitQC(t, a.epoch(t, effective).RoadRange().First)

	// Under the delegated weights A alone holds a commit quorum, so consensus
	// keeps committing once the others stop, and every QC it then certifies
	// verifies only against the delegated committee.
	for _, v := range net.validators[1:] {
		require.NoError(t, v.stop())
	}
	from := a.committedRoad(t) + 1
	for road := from; road < from+2*stakingNetworkEpochLength; road++ {
		qc := a.commitQC(t, road)
		parent := a.commitQC(t, road-1).QC()
		e := a.epoch(t, qc.QC().View().EpochIndex)
		require.Equal(t, delegated, committeeWeights(e), "road %d", road)
		require.NoError(t, qc.Verify(e, utils.Some(parent)), "road %d is certified by A alone under the delegated committee", road)
		require.Error(t, qc.Verify(withWeights(t, e, genesis), utils.Some(parent)), "road %d holds no quorum of the genesis stakes", road)
		require.Error(t, qc.Verify(withWeights(t, e, configured), utils.Some(parent)), "road %d holds no quorum of the configured validators", road)
	}
}
