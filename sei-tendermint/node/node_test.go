package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/fortytw2/leaktest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	dbm "github.com/tendermint/tm-db"

	"github.com/sei-protocol/sei-chain/sei-tendermint/abci/example/kvstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/eventbus"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/evidence"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/mempool"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/pubsub"
	sm "github.com/sei-protocol/sei-chain/sei-tendermint/internal/state"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/state/indexer"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/state/indexer/sink"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/store"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/test/factory"
	tmrand "github.com/sei-protocol/sei-chain/sei-tendermint/libs/rand"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/service"
	tmtime "github.com/sei-protocol/sei-chain/sei-tendermint/libs/time"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
	"github.com/sei-protocol/sei-chain/sei-tendermint/privval"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func newLocalNodeService(ctx context.Context, cfg *config.Config, nodeOptions ...Option) (service.Service, error) {
	app := kvstore.NewApplication()
	app.SetValidators(utils.OrPanic1(types.GenesisDocFromFile(cfg.GenesisFile())).ValidatorUpdates())
	return New(
		ctx,
		cfg,
		func() {},
		app,
		nil,
		nil,
		types.DefaultConsensusPolicy(),
		nodeOptions...,
	)
}

func TestNodeStartStop(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), "node_node_test")
	require.NoError(t, err)
	cfg.RPC.ListenAddress = "tcp://" + tcp.TestReserveAddr().String()

	ctx := t.Context()

	// create & start node
	ns, err := newLocalNodeService(ctx, cfg)
	require.NoError(t, err)

	n, ok := ns.(*nodeImpl)
	require.True(t, ok)
	t.Cleanup(leaktest.CheckTimeout(t, time.Second))

	started := false
	t.Cleanup(func() {
		if !started {
			return
		}
		if n.IsRunning() {
			n.Stop()
		}
		n.Wait()
		require.False(t, n.IsRunning(), "node must shut down")
	})

	blocksSub, err := n.EventBus().SubscribeWithArgs(ctx, pubsub.SubscribeArgs{
		ClientID: "node_test_start_stop",
		Query:    types.EventQueryNewBlock,
		Limit:    1000,
	})
	require.NoError(t, err)

	require.NoError(t, n.Start(ctx))
	started = true

	// wait for the node to produce a block
	tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err = blocksSub.Next(tctx)
	require.NoError(t, err, "waiting for event")
}

func TestNodeRestartEventAllowsRecreate(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), "node_restart_event_test")
	require.NoError(t, err)
	cfg.Mode = config.ModeFull
	cfg.RPC.ListenAddress = "tcp://" + tcp.TestReserveAddr().String()

	ctx := t.Context()

	newNode := func() service.Service {
		app := kvstore.NewApplication()
		app.SetValidators(utils.OrPanic1(types.GenesisDocFromFile(cfg.GenesisFile())).ValidatorUpdates())

		n, err := New(
			ctx,
			cfg,
			func() {},
			app,
			nil,
			nil,
			types.DefaultConsensusPolicy(),
		)
		require.NoError(t, err)
		return n
	}

	for range 2 {
		current := newNode()
		require.NoError(t, current.Start(ctx))
		current.Stop()
		current.Wait()
	}
}

func getTestNode(ctx context.Context, t *testing.T, conf *config.Config) *nodeImpl {
	t.Helper()
	conf.RPC.ListenAddress = "tcp://" + tcp.TestReserveAddr().String()

	ns, err := newLocalNodeService(ctx, conf)
	require.NoError(t, err)

	n, ok := ns.(*nodeImpl)
	require.True(t, ok)

	t.Cleanup(func() {
		if n.IsRunning() {
			ns.Wait()
		}
	})

	t.Cleanup(leaktest.CheckTimeout(t, time.Second))

	return n
}

func TestNodeDelayedStart(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), "node_delayed_start_test")
	require.NoError(t, err)

	defer os.RemoveAll(cfg.RootDir)
	now := tmtime.Now()

	ctx := t.Context()

	// create & start node
	n := getTestNode(ctx, t, cfg)
	n.GenesisDoc().GenesisTime = now.Add(2 * time.Second)

	require.NoError(t, n.Start(ctx))
	defer n.Stop()

	startTime := tmtime.Now()
	assert.Equal(t, true, startTime.After(n.GenesisDoc().GenesisTime))
}

func TestNodeSetAppVersion(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), "node_app_version_test")
	require.NoError(t, err)
	defer os.RemoveAll(cfg.RootDir)

	ctx := t.Context()

	// create node
	n := getTestNode(ctx, t, cfg)

	require.NoError(t, n.Start(ctx))
	defer n.Stop()

	// default config uses the kvstore app
	appVersion := kvstore.ProtocolVersion

	// check version is set in state
	state, err := n.stateStore.Load()
	require.NoError(t, err)
	assert.Equal(t, state.Version.Consensus.App, appVersion)

	// check version is set in node info
	assert.Equal(t, n.nodeInfo.ProtocolVersion.App, appVersion)
}

func TestNodeSetPrivValTCP(t *testing.T) {
	addr := fmt.Sprintf("tcp://%s", freeLoopbackAddr(t))

	t.Cleanup(leaktest.Check(t))
	ctx := t.Context()

	cfg, err := config.ResetTestRoot(t.TempDir(), "node_priv_val_tcp_test")
	require.NoError(t, err)
	defer os.RemoveAll(cfg.RootDir)
	cfg.PrivValidator.ListenAddr = addr

	dialer := privval.DialTCPFn(addr, 100*time.Millisecond, ed25519.GenerateSecretKey())
	dialerEndpoint := privval.NewSignerDialerEndpoint(dialer)
	privval.SignerDialerEndpointTimeoutReadWrite(100 * time.Millisecond)(dialerEndpoint)

	signerServer := privval.NewSignerServer(
		dialerEndpoint,
		config.TestLoadGenesis(cfg).ChainID,
		types.NewMockPV(),
	)

	go func() {
		err := signerServer.Start(ctx)
		require.NoError(t, err)
	}()
	defer signerServer.Stop()

	genDoc, err := defaultGenesisDocProviderFunc(cfg)()
	require.NoError(t, err)

	pval, err := createPrivval(ctx, cfg, genDoc, nil)
	require.NoError(t, err)

	assert.IsType(t, &privval.RetrySignerClient{}, pval)
}

func TestNodeRefusesRemoteSignerWithoutEd25519(t *testing.T) {
	addr := fmt.Sprintf("tcp://%s", freeLoopbackAddr(t))
	ctx := t.Context()

	cfg, err := config.ResetTestRoot(t.TempDir(), "node_priv_val_mldsa_test")
	require.NoError(t, err)
	cfg.PrivValidator.ListenAddr = addr

	dialer := privval.DialTCPFn(addr, 100*time.Millisecond, ed25519.GenerateSecretKey())
	dialerEndpoint := privval.NewSignerDialerEndpoint(dialer)
	privval.SignerDialerEndpointTimeoutReadWrite(100 * time.Millisecond)(dialerEndpoint)
	pq, err := crypto.GeneratePrivKey(crypto.KeyTypeMLDSA44)
	require.NoError(t, err)
	signerServer := privval.NewSignerServer(dialerEndpoint, config.TestLoadGenesis(cfg).ChainID,
		types.NewMockPVWithParams(pq, false, false))
	go func() {
		_ = signerServer.Start(ctx)
	}()
	defer signerServer.Stop()

	genDoc, err := defaultGenesisDocProviderFunc(cfg)()
	require.NoError(t, err)
	_, err = createPrivval(ctx, cfg, genDoc, nil)
	require.ErrorContains(t, err, "remote signing supports only ed25519")
}

// address without a protocol must result in error
func TestPrivValidatorListenAddrNoProtocol(t *testing.T) {
	ctx := t.Context()

	addrNoPrefix := freeLoopbackAddr(t)

	cfg, err := config.ResetTestRoot(t.TempDir(), "node_priv_val_tcp_test")
	require.NoError(t, err)
	defer os.RemoveAll(cfg.RootDir)
	cfg.PrivValidator.ListenAddr = addrNoPrefix

	ns, err := newLocalNodeService(ctx, cfg)

	n, _ := ns.(*nodeImpl)

	assert.Error(t, err)

	if n != nil && n.IsRunning() {
		n.Wait()
	}
}

func TestNodeSetPrivValIPC(t *testing.T) {
	tmpfile := "/tmp/kms." + tmrand.Str(6) + ".sock"
	defer os.Remove(tmpfile) // clean up

	ctx := t.Context()

	cfg, err := config.ResetTestRoot(t.TempDir(), "node_priv_val_tcp_test")
	require.NoError(t, err)
	defer os.RemoveAll(cfg.RootDir)
	cfg.PrivValidator.ListenAddr = "unix://" + tmpfile

	dialer := privval.DialUnixFn(tmpfile)
	dialerEndpoint := privval.NewSignerDialerEndpoint(dialer)

	privval.SignerDialerEndpointTimeoutReadWrite(100 * time.Millisecond)(dialerEndpoint)

	pvsc := privval.NewSignerServer(
		dialerEndpoint,
		config.TestLoadGenesis(cfg).ChainID,
		types.NewMockPV(),
	)

	go func() {
		err := pvsc.Start(ctx)
		require.NoError(t, err)
	}()
	defer pvsc.Stop()
	genDoc, err := defaultGenesisDocProviderFunc(cfg)()
	require.NoError(t, err)

	pval, err := createPrivval(ctx, cfg, genDoc, nil)
	require.NoError(t, err)

	assert.IsType(t, &privval.RetrySignerClient{}, pval)
}

// create a proposal block using real and full
// mempool and evidence pool and validate it.
func TestCreateProposalBlock(t *testing.T) {
	ctx := t.Context()

	cfg, err := config.ResetTestRoot(t.TempDir(), "node_create_proposal")
	require.NoError(t, err)
	defer os.RemoveAll(cfg.RootDir)

	const height int64 = 1
	state, stateDB, privVals := state(t, 1, height)
	stateStore := sm.NewStore(stateDB)
	maxBytes := 16384
	const partSize uint32 = 256
	maxEvidenceBytes := int64(maxBytes / 2)
	state.ConsensusParams.Block.MaxBytes = int64(maxBytes)
	state.ConsensusParams.Evidence.MaxBytes = maxEvidenceBytes
	proposerAddr, _, ok := state.Validators.GetByIndex(0)
	require.True(t, ok)
	proxyApp := kvstore.NewProxy()
	mp := mempool.NewTxMempool(
		cfg.Mempool.ToMempoolConfig(),
		proxyApp,
		mempool.NopTxConstraintsFetcher,
	)

	// Make EvidencePool
	evidenceDB := dbm.NewMemDB()
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	evidencePool := evidence.NewPool(evidenceDB, stateStore, blockStore, nil)

	// fill the evidence pool with more evidence
	// than can fit in a block
	var currentBytes int64
	for currentBytes <= maxEvidenceBytes {
		ev, err := types.NewMockDuplicateVoteEvidenceWithValidator(ctx, height, time.Now(), privVals[0], "test-chain")
		require.NoError(t, err)
		currentBytes += int64(len(ev.Bytes()))
		evidencePool.ReportConflictingVotes(ev.VoteA.Vote, ev.VoteB.Vote)
	}

	evList, size := evidencePool.PendingEvidence(state.ConsensusParams.Evidence.MaxBytes)
	require.Less(t, size, state.ConsensusParams.Evidence.MaxBytes+1)
	evData := types.EvidenceList(evList)
	require.EqualValues(t, size, evData.ByteSize())

	// fill the mempool with more txs
	// than can fit in a block
	txLength := 100
	for i := 0; i <= maxBytes/txLength; i++ {
		tx := tmrand.Bytes(txLength)
		_, err := mp.CheckTx(ctx, tx)
		assert.NoError(t, err)
	}

	eventBus := eventbus.NewDefault()
	require.NoError(t, eventBus.Start(ctx))
	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		evidencePool,
		blockStore,
		eventBus,
		types.DefaultConsensusPolicy(),
	)

	commit := &types.Commit{Height: height - 1}
	block, err := blockExec.CreateProposalBlock(
		ctx,
		height,
		state,
		commit,
		proposerAddr,
	)
	require.NoError(t, err)

	// check that the part set does not exceed the maximum block size
	partSet, err := block.MakePartSet(partSize)
	require.NoError(t, err)
	assert.Less(t, partSet.ByteSize(), int64(maxBytes))

	partSetFromHeader := types.NewPartSetFromHeader(partSet.Header())
	for partSetFromHeader.Count() < partSetFromHeader.Total() {
		added, err := partSetFromHeader.AddPart(partSet.GetPart(int(partSetFromHeader.Count())))
		require.NoError(t, err)
		require.True(t, added)
	}
	assert.EqualValues(t, partSetFromHeader.ByteSize(), partSet.ByteSize())

	err = blockExec.ValidateBlock(ctx, state, block)
	assert.NoError(t, err)
}

func TestMaxTxsProposalBlockSize(t *testing.T) {
	ctx := t.Context()

	cfg, err := config.ResetTestRoot(t.TempDir(), "node_create_proposal")
	require.NoError(t, err)

	defer os.RemoveAll(cfg.RootDir)

	const height int64 = 1
	state, stateDB, _ := state(t, 1, height)
	stateStore := sm.NewStore(stateDB)
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	const maxBytes int64 = 16384
	const partSize uint32 = 256
	state.ConsensusParams.Block.MaxBytes = maxBytes
	proposerAddr, _, ok := state.Validators.GetByIndex(0)
	require.True(t, ok)
	proxyApp := kvstore.NewProxy()

	// Make Mempool

	mp := mempool.NewTxMempool(
		cfg.Mempool.ToMempoolConfig(),
		proxyApp,
		mempool.NopTxConstraintsFetcher,
	)

	// fill the mempool with one txs just below the maximum size
	txLength := int(types.MaxDataBytesNoEvidence(maxBytes, 1))
	tx := tmrand.Bytes(txLength - 4) // to account for the varint
	_, err = mp.CheckTx(ctx, tx)
	assert.NoError(t, err)

	eventBus := eventbus.NewDefault()
	require.NoError(t, eventBus.Start(ctx))

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		sm.EmptyEvidencePool{},
		blockStore,
		eventBus,
		types.DefaultConsensusPolicy(),
	)

	commit := &types.Commit{Height: height - 1}
	block, err := blockExec.CreateProposalBlock(
		ctx,
		height,
		state,
		commit,
		proposerAddr,
	)
	require.NoError(t, err)

	pb, err := block.ToProto()
	require.NoError(t, err)
	assert.Less(t, int64(pb.Size()), maxBytes)

	// check that the part set does not exceed the maximum block size
	partSet, err := block.MakePartSet(partSize)
	require.NoError(t, err)
	assert.EqualValues(t, partSet.ByteSize(), int64(pb.Size()))
}

func TestMaxProposalBlockSize(t *testing.T) {
	testMaxProposalBlockSize(t, crypto.KeyTypeEd25519, types.MaxVotesCount)
}

// TestMaxProposalBlockSizePQ checks that a proposal's data leaves room for a
// last commit of ML-DSA-44 signatures, which are larger than ed25519 ones.
func TestMaxProposalBlockSizePQ(t *testing.T) {
	testMaxProposalBlockSize(t, crypto.KeyTypeMLDSA44, 500)
}

// testMaxProposalBlockSize creates the largest proposal block nVals keyType
// validators can make and checks that it stays within the block's max bytes.
func testMaxProposalBlockSize(t *testing.T, keyType crypto.KeyType, nVals int) {
	ctx := t.Context()

	cfg, err := config.ResetTestRoot(t.TempDir(), "node_create_proposal")
	require.NoError(t, err)
	defer os.RemoveAll(cfg.RootDir)

	state, stateDB, privVals := stateWithKeyType(t, keyType, nVals, int64(1))

	stateStore := sm.NewStore(stateDB)
	blockStore := store.NewBlockStore(dbm.NewMemDB())
	const maxBytes int64 = 1024 * 1024 * 2
	state.ConsensusParams.Block.MaxBytes = maxBytes
	proposerAddr, _, ok := state.Validators.GetByIndex(0)
	require.True(t, ok)
	proxyApp := kvstore.NewProxy()

	// Make Mempool
	mp := mempool.NewTxMempool(
		cfg.Mempool.ToMempoolConfig(),
		proxyApp,
		mempool.NopTxConstraintsFetcher,
	)

	// fill the mempool with one txs just below the maximum size
	txLength := int(types.MaxDataBytesNoEvidenceForCommit(maxBytes, types.MaxCommitBytesForValidators(state.Validators)))
	tx := tmrand.Bytes(txLength - 6) // to account for the varint
	_, err = mp.CheckTx(ctx, tx)
	assert.NoError(t, err)
	// now produce more txs than what a normal block can hold with 10 smaller txs
	// At the end of the test, only the single big tx should be added
	for range 10 {
		tx := tmrand.Bytes(10)
		_, err := mp.CheckTx(ctx, tx)
		assert.NoError(t, err)
	}

	eventBus := eventbus.NewDefault()
	require.NoError(t, eventBus.Start(ctx))

	blockExec := sm.NewBlockExecutor(
		stateStore,
		proxyApp,
		mp,
		sm.EmptyEvidencePool{},
		blockStore,
		eventBus,
		types.DefaultConsensusPolicy(),
	)

	blockID := types.BlockID{
		Hash: crypto.Checksum([]byte("blockID_hash")).Bytes(),
		PartSetHeader: types.PartSetHeader{
			Total: types.MaxBlockPartsCount,
			Hash:  crypto.Checksum([]byte("blockID_part_set_header_hash")).Bytes(),
		},
	}

	// save the updated validator set for use by the block executor.
	state.LastBlockHeight = math.MaxInt64 - 3
	state.LastHeightValidatorsChanged = math.MaxInt64 - 1
	state.NextValidators = state.Validators.Copy()
	require.NoError(t, stateStore.Save(state))

	timestamp := time.Date(math.MaxInt64, 0, 0, 0, 0, 0, math.MaxInt64, time.UTC)
	// change state in order to produce the largest accepted header
	state.LastBlockID = blockID
	state.LastBlockHeight = math.MaxInt64 - 2
	state.LastBlockTime = timestamp
	state.LastResultsHash = crypto.Checksum([]byte("last_results_hash")).Bytes()
	state.AppHash = crypto.Checksum([]byte("app_hash")).Bytes()
	state.Version.Consensus.Block = math.MaxInt64
	state.Version.Consensus.App = math.MaxInt64
	maxChainID := ""
	for range types.MaxChainIDLen {
		maxChainID += "𠜎"
	}
	state.ChainID = maxChainID

	voteSet := types.NewVoteSet(state.ChainID, math.MaxInt64-1, math.MaxInt32, tmproto.PrecommitType, state.Validators)

	// add maximum amount of signatures to a single commit
	for i := range nVals {
		pubKey, err := privVals[i].GetPubKey(ctx)
		require.NoError(t, err)
		valIdx, val, ok := state.Validators.GetByAddress(pubKey.Address())
		require.True(t, ok)

		vote := &types.Vote{
			Type:             tmproto.PrecommitType,
			Height:           math.MaxInt64 - 1,
			Round:            math.MaxInt32,
			BlockID:          blockID,
			Timestamp:        timestamp,
			ValidatorAddress: val.Address,
			ValidatorIndex:   valIdx,
		}
		vpb := vote.ToProto()
		require.NoError(t, privVals[i].SignVote(ctx, state.ChainID, vpb))
		vote.Signature = utils.Some(utils.OrPanic1(crypto.SigFromBytes(vpb.Signature)))

		added, err := voteSet.AddVote(vote)
		require.NoError(t, err)
		require.True(t, added)
	}

	block, err := blockExec.CreateProposalBlock(
		ctx,
		math.MaxInt64,
		state,
		voteSet.MakeCommit(),
		proposerAddr,
	)
	require.NoError(t, err)
	partSet, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)

	// this ensures that the header is at max size
	block.Header.Time = timestamp

	pb, err := block.ToProto()
	require.NoError(t, err)

	// The encoded header must stay within the documented maximum.
	require.LessOrEqual(t, int64(pb.Header.Size()), types.MaxHeaderBytes)
	require.LessOrEqual(t, int64(pb.LastCommit.Size()), types.MaxCommitBytesForValidators(state.Validators))
	// make sure that the block is less than the max possible size
	assert.LessOrEqual(t, int64(pb.Size()), maxBytes)
	// because of the proto overhead we expect the part set bytes to be equal or
	// less than the pb block size
	assert.LessOrEqual(t, partSet.ByteSize(), int64(pb.Size()))

}

func TestNodeNewSeedNode(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), "node_new_node_custom_reactors_test")
	require.NoError(t, err)
	cfg.Mode = config.ModeSeed
	defer os.RemoveAll(cfg.RootDir)

	ctx := t.Context()

	nodeKey, err := types.LoadOrGenNodeKey(cfg.NodeKeyFile())
	require.NoError(t, err)

	ns, err := makeSeedNode(
		cfg,
		config.DefaultDBProvider,
		nodeKey,
		defaultGenesisDocProviderFunc(cfg),
	)
	t.Cleanup(ns.Wait)
	t.Cleanup(leaktest.CheckTimeout(t, time.Second))

	require.NoError(t, err)
	n, ok := ns.(*seedNodeImpl)
	require.True(t, ok)

	err = n.Start(ctx)
	require.NoError(t, err)
	assert.True(t, n.pexReactor.IsRunning())

	t.Cleanup(func() {
		n.Wait()

		assert.False(t, n.pexReactor.IsRunning())
	})
}

// A seed node starts no RPC listener, so Prometheus is the only way to observe
// it — reachability and peer headroom both come from the p2p metrics. Assert the
// listener actually comes up and serves them.
func TestNodeNewSeedNode_ServesPrometheusMetrics(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), "node_new_seed_node_prometheus_test")
	require.NoError(t, err)
	cfg.Mode = config.ModeSeed
	defer os.RemoveAll(cfg.RootDir)

	// Not tcp.TestReserveAddr(): that holds the reserved fd bound with
	// SO_REUSEPORT for tcp.Listen to adopt, and startPrometheusServer binds with
	// net.Listen, which cannot share it. Take a port the OS has handed back
	// instead. The window between release and rebind is a real race with sibling
	// test binaries, but it now surfaces as a bind error from Start rather than a
	// listener that never answers.
	cfg.Instrumentation.Prometheus = true
	cfg.Instrumentation.PrometheusListenAddr = freeLoopbackAddr(t)

	ctx := t.Context()

	nodeKey, err := types.LoadOrGenNodeKey(cfg.NodeKeyFile())
	require.NoError(t, err)

	ns, err := makeSeedNode(cfg, config.DefaultDBProvider, nodeKey, defaultGenesisDocProviderFunc(cfg))
	require.NoError(t, err)
	t.Cleanup(ns.Wait)
	t.Cleanup(leaktest.CheckTimeout(t, time.Second))

	n, ok := ns.(*seedNodeImpl)
	require.True(t, ok)
	require.NoError(t, n.Start(ctx))

	require.True(t, n.prometheusSrv.IsPresent(), "seed node should have started a Prometheus server")

	// No polling: startPrometheusServer binds before returning, so the listener is
	// accepting once Start returns, and NewRouter seeds the p2p gauges at
	// construction, so the series exist before Start is even called. Both are
	// ordered ahead of the scrape, which is what makes a single one sufficient.
	url := fmt.Sprintf("http://%s/metrics", cfg.Instrumentation.PrometheusListenAddr)
	body := fetchMetrics(t, url)

	// Pin the series rather than the "tendermint_p2p_" prefix, which would also
	// match anything else on the registry.
	//
	// This does not isolate *this* seed's router: the default registry is
	// process-global, so any earlier test in the binary that started a router has
	// already seeded tendermint_p2p_peers, and it would still be present here if
	// this seed published nothing. Full isolation is not reachable through a scrape
	// — the gauge carries no per-node label and its value is 0 either way. What the
	// assertion does establish is that a seed serves the p2p series at all, which is
	// the property the census alert depends on.
	//
	// It also cannot attribute the series to NewRouter's seeding specifically:
	// metricsRoutine refreshes at the top of its loop, so router.Start publishes it
	// almost immediately either way. The seeding earns its place in the window this
	// test does not enter — between the metrics listener binding and router.Start,
	// which for a seed spans the genesis-time wait.
	assert.Contains(t, body, "tendermint_p2p_peers")
	assert.Contains(t, body, "tendermint_p2p_known_addresses")
	assert.Contains(t, body, `chain_id="tendermint_test"`)
}

// A seed's OnStop used to Wait on the pex reactor and router without stopping
// them first. Both are started with the outer context, which BaseService.Stop does
// not cancel, so Wait never returned and shutdown hung — taking the listener
// teardown below it with it. Repeat the cycle so a regression shows up as a hang
// under `go test -timeout` rather than a slow pass.
func TestNodeSeedNodeStopCompletes(t *testing.T) {
	// t.Context() is not canceled until the test body returns, which is after every
	// Stop/Wait cycle below — so it still gives the outlives-Stop property this test
	// pins, and AGENTS.md asks for it over context.Background().
	ctx := t.Context()

	for range 3 {
		cfg, err := config.ResetTestRoot(t.TempDir(), "node_seed_stop_test")
		require.NoError(t, err)
		cfg.Mode = config.ModeSeed
		cfg.Instrumentation.Prometheus = true
		cfg.Instrumentation.PrometheusListenAddr = freeLoopbackAddr(t)

		nodeKey, err := types.LoadOrGenNodeKey(cfg.NodeKeyFile())
		require.NoError(t, err)

		ns, err := makeSeedNode(cfg, config.DefaultDBProvider, nodeKey, defaultGenesisDocProviderFunc(cfg))
		require.NoError(t, err)
		n, ok := ns.(*seedNodeImpl)
		require.True(t, ok)

		require.NoError(t, n.Start(ctx))
		n.Stop()
		n.Wait()
		require.False(t, n.IsRunning(), "seed must shut down")
	}
}

// fetchMetrics returns the body of a 200 from url, failing the test on anything
// else. The caller scrapes once, so swallowing a transport error or a non-200
// would surface as an assertion against an empty body — no status, no error, and
// nothing in CI output to debug from.
func fetchMetrics(t *testing.T, url string) string {
	t.Helper()
	// No client timeout: AGENTS.md rules those out in tests as a flakiness source,
	// and a hang caught by `go test -timeout` yields a goroutine dump, which beats a
	// bare client deadline for diagnosing a wedged listener. The request rides
	// t.Context, so it still unblocks at teardown.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err, "GET %s", url)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, "GET %s", url)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(raw)
}

// freeLoopbackAddr returns a loopback host:port the OS has just released, for
// servers that bind through net.Listen and so cannot adopt a tcp.TestReserveAddr
// reservation.
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

func TestNodeSetEventSink(t *testing.T) {
	cfg, err := config.ResetTestRoot(t.TempDir(), "node_app_version_test")
	require.NoError(t, err)

	defer os.RemoveAll(cfg.RootDir)

	ctx := t.Context()

	setupTest := func(t *testing.T) []indexer.EventSink {
		eventBus := eventbus.NewDefault()
		require.NoError(t, eventBus.Start(ctx))

		t.Cleanup(eventBus.Wait)
		genDoc, err := types.GenesisDocFromFile(cfg.GenesisFile())
		require.NoError(t, err)

		eventSinks, err := sink.EventSinksFromConfig(cfg, config.DefaultDBProvider, genDoc.ChainID)
		require.NoError(t, err)

		return eventSinks
	}
	cleanup := func(ns service.Service) func() {
		return func() {
			n, ok := ns.(*nodeImpl)
			if !ok {
				return
			}
			if n == nil {
				return
			}
			if !n.IsRunning() {
				return
			}
			n.Wait()
		}
	}

	eventSinks := setupTest(t)
	assert.Equal(t, 1, len(eventSinks))
	assert.Equal(t, indexer.KV, eventSinks[0].Type())

	cfg.TxIndex.Indexer = []string{"null"}
	eventSinks = setupTest(t)

	assert.Equal(t, 1, len(eventSinks))
	assert.Equal(t, indexer.NULL, eventSinks[0].Type())

	cfg.TxIndex.Indexer = []string{"null", "kv"}
	eventSinks = setupTest(t)

	assert.Equal(t, 1, len(eventSinks))
	assert.Equal(t, indexer.NULL, eventSinks[0].Type())

	cfg.TxIndex.Indexer = []string{"kvv"}
	ns, err := newLocalNodeService(ctx, cfg)
	assert.Nil(t, ns)
	assert.Contains(t, err.Error(), "unsupported event sink type")
	t.Cleanup(cleanup(ns))

	cfg.TxIndex.Indexer = []string{}
	eventSinks = setupTest(t)

	assert.Equal(t, 1, len(eventSinks))
	assert.Equal(t, indexer.NULL, eventSinks[0].Type())

	cfg.TxIndex.Indexer = []string{"psql"}
	ns, err = newLocalNodeService(ctx, cfg)
	assert.Nil(t, ns)
	assert.Contains(t, err.Error(), "the psql connection settings cannot be empty")
	t.Cleanup(cleanup(ns))

	// N.B. We can't create a PSQL event sink without starting a postgres
	// instance for it to talk to. The indexer service tests exercise that case.

	var e = errors.New("found duplicated sinks, please check the tx-index section in the config.toml")
	cfg.TxIndex.Indexer = []string{"null", "kv", "Kv"}
	ns, err = newLocalNodeService(ctx, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), e.Error())
	t.Cleanup(cleanup(ns))

	cfg.TxIndex.Indexer = []string{"Null", "kV", "kv", "nUlL"}
	ns, err = newLocalNodeService(ctx, cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), e.Error())
	t.Cleanup(cleanup(ns))
}

func state(t *testing.T, nVals int, height int64) (sm.State, dbm.DB, []types.PrivValidator) {
	t.Helper()
	return stateWithKeyType(t, crypto.KeyTypeEd25519, nVals, height)
}

// stateWithKeyType returns a state of nVals keyType validators saved for height
// heights, and their private validators.
func stateWithKeyType(t *testing.T, keyType crypto.KeyType, nVals int, height int64) (sm.State, dbm.DB, []types.PrivValidator) {
	t.Helper()
	privVals := make([]types.PrivValidator, nVals)
	vals := make([]types.GenesisValidator, nVals)
	for i := range nVals {
		privVal := types.NewMockPVWithParams(crypto.TestPrivKey(keyType, fmt.Appendf(nil, "validator-%d", i)), false, false)
		privVals[i] = privVal
		vals[i] = types.GenesisValidator{
			Address: privVal.PrivKey.Public().Address(),
			PubKey:  privVal.PrivKey.Public(),
			Power:   1000,
			Name:    fmt.Sprintf("test%d", i),
		}
	}
	params := types.DefaultConsensusParams()
	params.Validator.PubKeyTypes = []string{string(keyType)}
	s, err := sm.MakeGenesisState(&types.GenesisDoc{
		ChainID:         "test-chain",
		Validators:      vals,
		ConsensusParams: params,
	})
	require.NoError(t, err)

	// save validators to db for 2 heights
	stateDB := dbm.NewMemDB()
	t.Cleanup(func() { require.NoError(t, stateDB.Close()) })

	stateStore := sm.NewStore(stateDB)
	require.NoError(t, stateStore.Save(s))

	for i := 1; i < int(height); i++ {
		s.LastBlockHeight++
		s.LastValidators = s.Validators.Copy()
		require.NoError(t, stateStore.Save(s))
	}
	return s, stateDB, privVals
}

func TestLoadStateFromGenesis(t *testing.T) {
	ctx := t.Context()

	_ = loadStatefromGenesis(ctx, t)
}

func loadStatefromGenesis(ctx context.Context, t *testing.T) sm.State {
	t.Helper()

	stateDB := dbm.NewMemDB()
	stateStore := sm.NewStore(stateDB)
	cfg, err := config.ResetTestRoot(t.TempDir(), "load_state_from_genesis")
	require.NoError(t, err)

	loadedState, err := stateStore.Load()
	require.NoError(t, err)
	require.True(t, loadedState.IsEmpty())

	valSet, _ := factory.ValidatorSet(ctx, 0, 10)
	genDoc := factory.GenesisDoc(cfg, time.Now(), valSet.Validators, factory.ConsensusParams())

	state, err := LoadStateFromDBOrGenesisDocProvider(
		stateStore,
		genDoc,
	)
	require.NoError(t, err)
	require.NotNil(t, state)

	return state
}
