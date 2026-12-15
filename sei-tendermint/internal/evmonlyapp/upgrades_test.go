package evmonlyapp

import (
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/sei-protocol/sei-chain/app/upgradenames"
	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/upgrade"
	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// testAppliedUpgrades are the upgrade names test chains start past.
var testAppliedUpgrades = upgradenames.Giga()

func TestEVMOnlyApplicationRecordsAppliedUpgradesAtTheFirstBlock(t *testing.T) {
	applied := append(upgradenames.Giga(), testUpgradeName)
	handlers := upgradeHandlers()
	handlers[testUpgradeName] = nil
	registry := newGovRegistry(gov.DefaultParams(), 0, gov.GenesisElectorate{common.HexToAddress("0xa1"): big.NewInt(1)}, GovUpgrades{Applied: applied}, utils.None[staking.Genesis](), nil, handlers)
	app := newEVMOnlyTestAppWithRegistry(t, registry)

	out, err := precompileCall(t, app, upgrade.Address, upgrade.ABI, upgrade.AppliedPlanMethod, applied[len(applied)-1])
	require.NoError(t, err)
	require.Equal(t, uint64(0), out[0].(uint64))

	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 1))
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, 2))
	for _, name := range applied {
		out, err := precompileCall(t, app, upgrade.Address, upgrade.ABI, upgrade.AppliedPlanMethod, name)
		require.NoError(t, err)
		require.Equal(t, uint64(1), out[0].(uint64), name)
	}
	out, err = precompileCall(t, app, upgrade.Address, upgrade.ABI, upgrade.CurrentPlanMethod)
	require.NoError(t, err)
	require.Zero(t, out[0].(struct {
		Name   string `json:"name"`
		Height uint64 `json:"height"`
		Info   string `json:"info"`
	}).Height)
}

func TestUpgradeHandlersCoverEveryGigaName(t *testing.T) {
	giga := upgradenames.Giga()
	handlers := upgradeHandlers()
	want := len(giga)
	if testUpgradeHandler {
		want += 2
	}
	require.Equal(t, want, len(handlers))
	for _, name := range giga {
		_, ok := handlers[name]
		require.True(t, ok, name)
	}
	for name := range releaseMigrations {
		require.True(t, slices.Contains(giga, name), "migration %q is for a Giga release name", name)
	}
	require.False(t, slices.Contains(giga, testUpgradeName))
	require.False(t, slices.Contains(giga, testMinorUpgradeName))
}

func TestGigaNamesFollowTheUpgradeNameRule(t *testing.T) {
	giga := upgradenames.Giga()
	require.NoError(t, upgrade.CheckGenesisNames(giga))
	for _, name := range giga {
		require.NoError(t, upgrade.ValidateName(name), name)
	}
}

// upgradeTestNode is an app over storage at home whose gov electorate is
// anvil account 0. A halt writes upgrade-info.json under home.
type upgradeTestNode struct {
	app     abevm.Application
	storage *bootstrap.GigaStorageManager
}

func (n upgradeTestNode) close(t *testing.T) {
	t.Helper()
	closeEVMOnlyTestApp(t, n.app, n.storage)
}

// upgradeTestApp starts an upgradeTestNode with handlers for the release
// names, and for testUpgradeName when withTestUpgrade is set, whatever the
// build's tags.
func upgradeTestApp(t *testing.T, home string, withTestUpgrade bool) upgradeTestNode {
	t.Helper()
	handlers := upgradeHandlers()
	delete(handlers, testUpgradeName)
	delete(handlers, testMinorUpgradeName)
	if withTestUpgrade {
		handlers[testUpgradeName] = applyTestUpgrade
	}
	params := gov.DefaultParams()
	params.VotingPeriod = uint64(4 * time.Second)
	params.ExpeditedVotingPeriod = uint64(2 * time.Second)
	registry := newGovRegistry(params, 0, gov.GenesisElectorate{anvilAddress(t): big.NewInt(1)}, GovUpgrades{Applied: testAppliedUpgrades}, utils.None[staking.Genesis](), nil, handlers)
	storage := openEVMOnlyTestStorageAt(t, home)
	app, err := NewEVMOnlyApplication(evmOnlyTestChainID, storage, openEVMOnlyTestEpochs(t, storage, nil, 1), gigaconfig.DefaultConfig.Execution, utils.Some(registry), evmOnlyTestAlloc(1), utils.Some(home))
	require.NoError(t, err)
	return upgradeTestNode{app: app, storage: storage}
}

// maxDepositPeriod returns gov's max deposit period as the params precompile
// serves it.
func maxDepositPeriod(t *testing.T, app abevm.Application) uint64 {
	t.Helper()
	out, err := precompileCall(t, app, chainparams.Address, chainparams.ABI, chainparams.ParamMethod, "gov", "depositparams.max_deposit_period")
	require.NoError(t, err)
	return new(big.Int).SetBytes(out[0].([]byte)).Uint64()
}

func anvilAddress(t *testing.T) common.Address {
	t.Helper()
	key, err := crypto.HexToECDSA(anvilKey0)
	require.NoError(t, err)
	return crypto.PubkeyToAddress(key.PublicKey)
}

// passUpgrade passes an expedited upgrade proposal for plan, starting at
// block next, and returns the next block to finalize.
func passUpgrade(t *testing.T, app abevm.Application, next int64, plan upgrade.Plan) int64 {
	t.Helper()
	deposit := gov.DefaultParams().MinExpeditedDeposit
	submit := signedGovTx(t, 0, deposit, gov.SubmitSoftwareUpgradeMethod, "t", "d", true,
		struct {
			Name   string
			Height uint64
			Info   string
		}{plan.Name, plan.Height, plan.Info})
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, next, submit))
	vote := signedGovTx(t, 1, nil, gov.VoteMethod, uint64(1), gov.OptionYes)
	finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, next+1, vote))
	for n := next + 2; n < next+5; n++ {
		finalizeEVMOnlyTestBlock(t, app, evmOnlyTestBlock(app, n))
	}
	out, err := precompileCall(t, app, upgrade.Address, upgrade.ABI, upgrade.CurrentPlanMethod)
	require.NoError(t, err)
	var got struct {
		Name   string
		Height uint64
		Info   string
	}
	abi.ConvertType(out[0], &got)
	require.Equal(t, plan.Name, got.Name, "the proposal passed and scheduled its plan")
	return next + 5
}

func TestEVMOnlyApplicationHaltsAtAnUpgradeAndResumesWithItsHandler(t *testing.T) {
	home := t.TempDir()
	node := upgradeTestApp(t, home, false)
	err := node.app.InitChain(evmOnlyTestInitChain())
	require.NoError(t, err)
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 1))
	next := passUpgrade(t, node.app, 2, upgrade.Plan{Name: testUpgradeName, Height: 9, Info: `{"binaries":{}}`})
	require.Equal(t, gov.DefaultParams().MaxDepositPeriod, maxDepositPeriod(t, node.app))
	for ; next < 9; next++ {
		finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, next))
	}

	_, err = node.app.FinalizeBlock(t.Context(), evmOnlyTestBlock(node.app, 9))
	var needed *upgrade.NeededError
	require.True(t, errors.As(err, &needed), "the block halts on the plan: %v", err)
	require.Equal(t, uint64(9), needed.Block)
	bz, err := os.ReadFile(filepath.Join(home, "data", UpgradeInfoFileName))
	require.NoError(t, err)
	var info upgradeInfo
	require.NoError(t, json.Unmarshal(bz, &info))
	require.Equal(t, upgradeInfo{Name: testUpgradeName, Height: 9, Info: `{"binaries":{}}`}, info)

	node.close(t)
	resumed := upgradeTestApp(t, home, true)
	t.Cleanup(func() { resumed.close(t) })
	finalizeEVMOnlyTestBlock(t, resumed.app, evmOnlyTestBlock(resumed.app, 9))
	out, err := precompileCall(t, resumed.app, upgrade.Address, upgrade.ABI, upgrade.AppliedPlanMethod, testUpgradeName)
	require.NoError(t, err)
	require.Equal(t, uint64(9), out[0].(uint64), "the resumed binary applied the plan at the block the old one halted at")
	require.Equal(t, uint64(testUpgradeMaxDepositPeriod), maxDepositPeriod(t, resumed.app), "the handler's change is in state")
	finalizeEVMOnlyTestBlock(t, resumed.app, evmOnlyTestBlock(resumed.app, 10))
}

func TestEVMOnlyApplicationHaltsAnOldBinaryAfterAnUpgrade(t *testing.T) {
	home := t.TempDir()
	node := upgradeTestApp(t, home, true)
	err := node.app.InitChain(evmOnlyTestInitChain())
	require.NoError(t, err)
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 1))
	next := passUpgrade(t, node.app, 2, upgrade.Plan{Name: testUpgradeName, Height: 8, Info: `{"upgradeType":"minor"}`})
	for ; next <= 8; next++ {
		finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, next))
	}

	node.close(t)
	old := upgradeTestApp(t, home, false)
	t.Cleanup(func() { old.close(t) })
	_, err = old.app.FinalizeBlock(t.Context(), evmOnlyTestBlock(old.app, 9))
	require.ErrorIs(t, err, upgrade.ErrWrongBinary)
}

func TestEVMOnlyApplicationDoesNotHaltForAnUpgradeOverAFailedCommit(t *testing.T) {
	home := t.TempDir()
	node := upgradeTestApp(t, home, false)
	// The failed commit leaves the store behind the app, so the shutdown is not clean.
	t.Cleanup(func() { require.Error(t, node.storage.Close()) })
	require.NoError(t, node.app.InitChain(evmOnlyTestInitChain()))
	settler, ok := node.app.(*evmOnlyApplication)
	require.True(t, ok)
	// Block 8's commit fails while block 9 halts on the plan.
	installUnwritableEVMExecutor(settler, 8)
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 1))
	next := passUpgrade(t, node.app, 2, upgrade.Plan{Name: testUpgradeName, Height: 9, Info: `{"binaries":{}}`})
	for ; next < 9; next++ {
		finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, next))
	}

	_, err := node.app.FinalizeBlock(t.Context(), evmOnlyTestBlock(node.app, 9))
	require.Error(t, err)
	_, halted := errors.AsType[*upgrade.NeededError](err)
	require.False(t, halted, "a failed commit is reported as an upgrade halt: %v", err)
	_, statErr := os.Stat(filepath.Join(home, "data", UpgradeInfoFileName))
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestHaltForUpgradeReportsAFailedWrite(t *testing.T) {
	home := t.TempDir()
	// A file where the data directory belongs makes the write fail.
	require.NoError(t, os.WriteFile(filepath.Join(home, "data"), nil, 0o600))
	app := &evmOnlyApplication{upgradeInfoPath: utils.Some(upgradeInfoPath(home))}
	needed := &upgrade.NeededError{Plan: upgrade.Plan{Name: "v7.0", Height: 9, Info: "release details"}, Block: 9}

	var err error
	line := captureStderr(t, func() { err = app.haltForUpgrade(needed, needed) })
	require.Equal(t, "UPGRADE \"v7.0\" NEEDED at height: 9: release details\n", line)
	require.ErrorIs(t, err, needed)
	require.Contains(t, err.Error(), UpgradeInfoFileName)
}

// captureStderr returns what f writes to os.Stderr.
func captureStderr(t *testing.T, f func()) string {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "stderr")
	require.NoError(t, err)
	original := os.Stderr
	os.Stderr = file
	func() {
		defer func() { os.Stderr = original }()
		f()
	}()
	require.NoError(t, file.Close())
	out, err := os.ReadFile(file.Name())
	require.NoError(t, err)
	return string(out)
}

func TestEVMOnlyApplicationTracesABlockBeforeAPlansHeight(t *testing.T) {
	home := t.TempDir()
	node := upgradeTestApp(t, home, false)
	err := node.app.InitChain(evmOnlyTestInitChain())
	require.NoError(t, err)
	finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, 1))
	next := passUpgrade(t, node.app, 2, upgrade.Plan{Name: testUpgradeName, Height: 20})
	for ; next < 12; next++ {
		finalizeEVMOnlyTestBlock(t, node.app, evmOnlyTestBlock(node.app, next))
	}
	node.close(t)

	// The binary with the plan's handler halts a live block before the plan's
	// height, but rebuilds the same block for a trace.
	upgraded := upgradeTestApp(t, home, true)
	t.Cleanup(func() { upgraded.close(t) })
	state, err := upgraded.app.EvmStateBeforeTx(t.Context(), traceTestHeader(12, evmOnlyTestBlock(upgraded.app, 11).Hash), nil)
	require.NoError(t, err)
	state.Close()
	_, err = upgraded.app.FinalizeBlock(t.Context(), evmOnlyTestBlock(upgraded.app, 12))
	require.ErrorIs(t, err, upgrade.ErrBinaryUpdatedBeforeTrigger)
}
