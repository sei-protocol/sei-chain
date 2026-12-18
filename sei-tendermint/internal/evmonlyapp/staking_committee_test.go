package evmonlyapp

import (
	"crypto/ecdsa"
	"math/big"
	"testing"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// stakingTestEpochLength is the epoch length of the staking test chains: epochs close at roads 3,
// 6 and 9.
const stakingTestEpochLength types.RoadHeight = 3

// stakingGenesis is staking with the params and validators it writes at its
// first EndBlock.
type stakingGenesis struct {
	staking.Precompile
	validators []staking.GenesisValidator
}

func (g stakingGenesis) EndBlock(block precompiles.BlockContext, state precompiles.State) ([]error, error) {
	if !staking.HasParams(state) {
		if err := g.WriteGenesis(block, state, staking.Genesis{Params: staking.DefaultParams(), Validators: g.validators}); err != nil {
			return nil, err
		}
	}
	return g.Precompile.EndBlock(block, state)
}

// corruptEpochSnapshot stores, at every EndBlock, an epoch snapshot longer than
// staking allows.
type corruptEpochSnapshot struct {
	staking.Precompile
}

func (corruptEpochSnapshot) EndBlock(_ precompiles.BlockContext, state precompiles.State) ([]error, error) {
	// Slot 2 of StakingStorage holds the epoch snapshot's length.
	state.SetState(staking.Address, solstorage.Slot(2), common.BigToHash(big.NewInt(101)))
	return nil, nil
}

// epochRecorder is staking, with each EndBlock only recording the epoch its
// block is in and the epoch it closes.
type epochRecorder struct {
	staking.Precompile
	epochs *[]utils.Option[uint64]
	closed *[]utils.Option[uint64]
}

func (r epochRecorder) EndBlock(block precompiles.BlockContext, _ precompiles.State) ([]error, error) {
	*r.epochs = append(*r.epochs, block.Epoch)
	*r.closed = append(*r.closed, block.ClosingEpoch)
	return nil, nil
}

// stakingTestOperators are the operators of the genesis validators the tests bond, funded with
// their self-delegations.
var stakingTestOperators = []common.Address{common.HexToAddress("0xa1"), common.HexToAddress("0xa2")}

// openStakingTestChain opens the application over the storage under home, with contract as staking
// when it is some. The caller initializes a fresh chain; a reopened one is already initialized.
func openStakingTestChain(
	t *testing.T,
	home string,
	configured abapp.CommitteeWeights,
	contract utils.Option[precompiles.Contract],
) (abapp.Application, *bootstrap.GigaStorageManager) {
	t.Helper()
	storage := openEVMOnlyTestStorageAt(t, home)
	registry := utils.None[precompiles.Registry]()
	if contract, ok := contract.Get(); ok {
		registry = utils.Some[precompiles.Registry](precompiles.NewStaticRegistry(map[common.Address]precompiles.Contract{staking.Address: contract}, staking.Address))
	}
	app, err := NewEVMOnlyApplication(
		evmOnlyTestChainID,
		storage,
		openEVMOnlyTestEpochsWithLength(t, storage, configured, 1, stakingTestEpochLength),
		gigaconfig.DefaultConfig.Execution,
		registry,
		evmOnlyTestAlloc(1, stakingTestOperators...),
		utils.None[string](),
	)
	require.NoError(t, err)
	return app, storage
}

// newStakingEVMOnlyTestApp returns an initialized application configured with
// configured, running contract as staking, with epochs of stakingTestEpochLength.
func newStakingEVMOnlyTestApp(t *testing.T, configured abapp.CommitteeWeights, contract utils.Option[precompiles.Contract]) abapp.Application {
	t.Helper()
	app, storage := openStakingTestChain(t, t.TempDir(), configured, contract)
	t.Cleanup(func() { closeEVMOnlyTestApp(t, app, storage) })
	require.NoError(t, app.InitChain(evmOnlyTestInitChain()))
	return app
}

// runEVMOnlyTestBlocks finalizes an empty block at each height from first through last.
func runEVMOnlyTestBlocks(t *testing.T, app abapp.Application, first, last int64) {
	t.Helper()
	for height := first; height <= last; height++ {
		finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, height))
	}
}

// committeeWeights returns the voting weight of each member of epoch's committee in app's registry.
func committeeWeights(t *testing.T, app abapp.Application, epoch types.EpochIndex) map[types.PublicKey]uint64 {
	t.Helper()
	registry, err := app.EpochRegistry()
	require.NoError(t, err)
	e, err := registry.Epoch(epoch)
	require.NoError(t, err)
	weights := map[types.PublicKey]uint64{}
	for lane := range e.Committee().Lanes().All() {
		weights[lane.Validator] = e.Committee().Weight(lane.Validator)
	}
	return weights
}

// testSei returns n SEI in wei.
func testSei(n int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(n), big.NewInt(1_000_000_000_000_000_000))
}

func testGenesisValidator(operator common.Address, key ed25519.PublicKey, self int64) staking.GenesisValidator {
	return staking.GenesisValidator{
		Operator:          operator,
		ConsensusPubkey:   common.BytesToHash(key.Bytes()),
		SelfDelegation:    testSei(self),
		MinSelfDelegation: testSei(1),
	}
}

func TestEVMOnlyApplicationTellsEndBlockersWhichEpochABlockIsInAndCloses(t *testing.T) {
	var epochs, closed []utils.Option[uint64]
	app := newStakingEVMOnlyTestApp(t, nil, utils.Some[precompiles.Contract](epochRecorder{epochs: &epochs, closed: &closed}))
	runEVMOnlyTestBlocks(t, app, 1, 7)
	none, epoch := utils.None[uint64](), utils.Some[uint64]
	require.Equal(t, []utils.Option[uint64]{epoch(0), epoch(0), epoch(0), epoch(1), epoch(1), epoch(1), epoch(2)}, epochs)
	require.Equal(t, []utils.Option[uint64]{none, none, epoch(0), none, none, epoch(1), none}, closed)
}

func TestEVMOnlyApplicationCommitsEachDerivedEpochToStakingsSnapshot(t *testing.T) {
	configuredKey := autobahnKey(ed25519.TestSecretKey([]byte("configured")).Public())
	key1 := ed25519.TestSecretKey([]byte("validator-1")).Public()
	key2 := ed25519.TestSecretKey([]byte("validator-2")).Public()
	app := newStakingEVMOnlyTestApp(t, abapp.CommitteeWeights{configuredKey: 1}, utils.Some[precompiles.Contract](stakingGenesis{validators: []staking.GenesisValidator{
		testGenesisValidator(common.HexToAddress("0xa2"), key2, 20),
		testGenesisValidator(common.HexToAddress("0xa1"), key1, 30),
	}}))
	configured := map[types.PublicKey]uint64{configuredKey: 1}

	runEVMOnlyTestBlocks(t, app, 1, 3)
	require.Equal(t, configured, committeeWeights(t, app, 0))
	require.Equal(t, configured, committeeWeights(t, app, 1))
	staked := map[types.PublicKey]uint64{autobahnKey(key1): 30, autobahnKey(key2): 20}
	require.Equal(t, staked, committeeWeights(t, app, 2), "the end of epoch 0 derives epoch 2 from its snapshot")

	runEVMOnlyTestBlocks(t, app, 4, 6)
	require.Equal(t, staked, committeeWeights(t, app, 3))
}

func TestEVMOnlyApplicationCommitsToTheConfiguredValidatorsUntilStakingSnapshotsASet(t *testing.T) {
	configuredKey := autobahnKey(ed25519.TestSecretKey([]byte("configured")).Public())
	configured := map[types.PublicKey]uint64{configuredKey: 1}
	for name, contract := range map[string]utils.Option[precompiles.Contract]{
		"without staking":           utils.None[precompiles.Contract](),
		"with nothing bonded":       utils.Some[precompiles.Contract](stakingGenesis{}),
		"before staking has params": utils.Some[precompiles.Contract](staking.Precompile{}),
	} {
		t.Run(name, func(t *testing.T) {
			app := newStakingEVMOnlyTestApp(t, abapp.CommitteeWeights{configuredKey: 1}, contract)
			runEVMOnlyTestBlocks(t, app, 1, 3)
			require.Equal(t, configured, committeeWeights(t, app, 2))
		})
	}
}

func TestEVMOnlyApplicationFailsTheBlockThatClosesAnEpochOnACorruptSnapshot(t *testing.T) {
	app := newStakingEVMOnlyTestApp(t, nil, utils.Some[precompiles.Contract](corruptEpochSnapshot{}))
	runEVMOnlyTestBlocks(t, app, 1, 2)
	_, err := app.FinalizeBlock(t.Context(), evmOnlyTestBlock(app, 3))
	require.Error(t, err)
	require.Contains(t, err.Error(), "read staking's committee at road 3")
}

// autobahnKey returns key as consensus reads it.
func autobahnKey(key ed25519.PublicKey) types.PublicKey {
	return utils.OrPanic1(types.PublicKeyFromBytes(key.Bytes()))
}

// signedStakingDelegateTx returns a raw transaction from key delegating amount to operator.
func signedStakingDelegateTx(t *testing.T, key *ecdsa.PrivateKey, operator common.Address, amount *big.Int) []byte {
	t.Helper()
	data, err := staking.ABI.Pack(staking.DelegateMethod, operator)
	require.NoError(t, err)
	to := staking.Address
	tx := ethtypes.NewTx(&ethtypes.LegacyTx{
		GasPrice: big.NewInt(evmOnlyMinGasPrice),
		Gas:      500_000,
		To:       &to,
		Value:    amount,
		Data:     data,
	})
	signed, err := ethtypes.SignTx(tx, ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(evmOnlyTestChainID)), key)
	require.NoError(t, err)
	raw, err := signed.MarshalBinary()
	require.NoError(t, err)
	return raw
}

// TestEVMOnlyApplicationKeepsAClosedEpochsCommitteeThroughAStakeChangeAndRestart pins that a
// closed epoch's committee is the stake its close snapshotted, and that a restart after the close
// keeps it, even though the stake the chain holds at the tip does not yet include the change.
func TestEVMOnlyApplicationKeepsAClosedEpochsCommitteeThroughAStakeChangeAndRestart(t *testing.T) {
	configuredKey := autobahnKey(ed25519.TestSecretKey([]byte("configured")).Public())
	key1 := ed25519.TestSecretKey([]byte("validator-1")).Public()
	key2 := ed25519.TestSecretKey([]byte("validator-2")).Public()
	configured := abapp.CommitteeWeights{configuredKey: 1}
	operator := common.HexToAddress("0xa1")
	contract := utils.Some[precompiles.Contract](stakingGenesis{validators: []staking.GenesisValidator{
		testGenesisValidator(common.HexToAddress("0xa2"), key2, 20),
		testGenesisValidator(operator, key1, 30),
	}})
	// Block 4 is in epoch 1. Staking stages the delegation for epoch 2, so epoch 1's close at
	// road 6 projects it into epoch 3's committee, and the bonded set only takes it at epoch 2's
	// close at road 9.
	delegator := newEVMOnlyTestKey()
	delegate := signedStakingDelegateTx(t, delegator, operator, testSei(10))
	staked := map[types.PublicKey]uint64{autobahnKey(key1): 30, autobahnKey(key2): 20}
	delegated := map[types.PublicKey]uint64{autobahnKey(key1): 40, autobahnKey(key2): 20}

	home := t.TempDir()
	app, storage := openStakingTestChain(t, home, configured, contract)
	closed := false
	closeApp := func() {
		if !closed {
			closed = true
			closeEVMOnlyTestApp(t, app, storage)
		}
	}
	t.Cleanup(closeApp)
	require.NoError(t, app.InitChain(evmOnlyTestInitChain()))
	runEVMOnlyTestBlocks(t, app, 1, 3)
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 4, delegate))
	runEVMOnlyTestBlocks(t, app, 5, 6)
	require.Equal(t, delegated, committeeWeights(t, app, 3), "epoch 3 is derived at the close at road 6")
	closeApp()

	resumed, reopened := openStakingTestChain(t, home, configured, contract)
	t.Cleanup(func() { closeEVMOnlyTestApp(t, resumed, reopened) })
	require.Equal(t, staked, committeeWeights(t, resumed, 2))
	require.Equal(t, delegated, committeeWeights(t, resumed, 3), "epoch 3 keeps the stake its close snapshotted after restart")
	// The bonded set has not taken the delegation at the restart, so epoch 3 can only come from the snapshot.
	out, err := precompileCall(t, resumed, staking.Address, staking.ABI, staking.ValidatorMethod, operator)
	require.NoError(t, err)
	live := *abi.ConvertType(out[0], new(staking.Validator)).(*staking.Validator)
	require.Equal(t, testSei(30), live.Tokens, "the live stake after restart is the pre-delegation stake")
	runEVMOnlyTestBlocks(t, resumed, 7, 9)
	require.Equal(t, delegated, committeeWeights(t, resumed, 4), "epoch 4 is derived from the snapshot epoch 2's close takes")
}
