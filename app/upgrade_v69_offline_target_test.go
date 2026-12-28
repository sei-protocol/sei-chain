//go:build upgrade_v69 && offline_upgrade && upgrade_target

package app

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/app/migration"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/types/address"
	authtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/types"
	banktypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/bank/types"
	distrtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/distribution/types"
	govtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/gov/types"
	paramstypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/params/types"
	stakingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
	upgradetypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/upgrade/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	minttypes "github.com/sei-protocol/sei-chain/x/mint/types"
	"github.com/stretchr/testify/require"
)

const v69OfflineUpgradeName = "v6.9"

var (
	v69OfflineMigrationRateKey = []byte(migration.SubspaceName + "/" + string(migration.KeyNumKeysToMigratePerBlock))
	v69OfflineUpgradeBlockTime = time.Unix(1_700_000_000, 0).UTC()
)

func TestV69OfflineUpgradeTarget(t *testing.T) {
	t.Run("fixture", testV69OfflineUpgradeTargetFixture)
	t.Run("snapshot", testV69OfflineUpgradeTargetSnapshot)
}

func testV69OfflineUpgradeTargetFixture(t *testing.T) {
	root := requireOfflineUpgradePhase(t, "target")
	artifact := readOfflineUpgradeArtifact(t, root)
	require.Equal(t, v69OfflineUpgradeName, artifact.Upgrade)
	require.Equal(t, artifact.SourceHeight+1, artifact.UpgradeHeight)

	t.Setenv("UPGRADE_VERSION_LIST", LatestUpgrade)

	cleanRoot := filepath.Join(root, offlineUpgradeMigratedDir)
	crashRoot := filepath.Join(root, "crash")
	copyOfflineUpgradeDatabase(t, root, cleanRoot)
	copyOfflineUpgradeDatabase(t, root, crashRoot)

	cleanHash := applyV69OfflineUpgradeClean(t, cleanRoot, artifact)
	crashHash := applyV69OfflineUpgradeCrashReplay(t, crashRoot, artifact)
	require.Equalf(t, cleanHash, crashHash,
		"crash-replay application hash diverged from the clean single-pass hash: clean=%x crash-replay=%x",
		cleanHash, crashHash)

	artifact.MigratedRoot = offlineUpgradeMigratedDir
	artifact.UpgradeHash = offlineUpgradeHashString(cleanHash)
	writeOfflineUpgradeArtifact(t, root, artifact)
}

func applyV69OfflineUpgradeClean(t *testing.T, root string, artifact offlineUpgradeArtifact) []byte {
	t.Helper()
	testApp := openOfflineUpgradeApp(t, root, false)
	requireV69OfflinePersistedPlanHasHandler(t, testApp, artifact)
	require.Equal(t, artifact.ModuleVersions, offlineUpgradeModuleVersions(t, testApp),
		"v6.9 did not reopen the v6.8 module version map")

	finalizeV69OfflineUpgrade(t, testApp, artifact.UpgradeHeight)
	commitOfflineUpgradeApp(t, testApp)
	closeOfflineUpgradeApp(t, testApp)

	reopened := openOfflineUpgradeApp(t, root, false)
	defer closeOfflineUpgradeApp(t, reopened)
	require.Equal(t, artifact.UpgradeHeight, reopened.LastBlockHeight())
	requireV69OfflineMigrated(t, reopened, artifact)
	return committedOfflineUpgradeHash(t, reopened)
}

func applyV69OfflineUpgradeCrashReplay(t *testing.T, root string, artifact offlineUpgradeArtifact) []byte {
	t.Helper()
	testApp := openOfflineUpgradeApp(t, root, false)
	requireV69OfflinePersistedPlanHasHandler(t, testApp, artifact)
	require.Equal(t, artifact.SourceHeight, testApp.LastBlockHeight())
	finalizeV69OfflineUpgrade(t, testApp, artifact.UpgradeHeight)
	closeOfflineUpgradeApp(t, testApp)

	interrupted := openOfflineUpgradeApp(t, root, false)
	require.Equal(t, artifact.SourceHeight, interrupted.LastBlockHeight(),
		"closing without commit left the crash-replay database above the pre-upgrade height")
	require.Equal(t, artifact.ModuleVersions, offlineUpgradeModuleVersions(t, interrupted),
		"closing without commit mutated the pre-upgrade version map")
	finalizeV69OfflineUpgrade(t, interrupted, artifact.UpgradeHeight)
	commitOfflineUpgradeApp(t, interrupted)
	closeOfflineUpgradeApp(t, interrupted)

	reopened := openOfflineUpgradeApp(t, root, false)
	defer closeOfflineUpgradeApp(t, reopened)
	require.Equal(t, artifact.UpgradeHeight, reopened.LastBlockHeight())
	requireV69OfflineMigrated(t, reopened, artifact)
	return committedOfflineUpgradeHash(t, reopened)
}

// requireV69OfflineMigrated checks a reopened migrated database: the upgrade is
// recorded, the module version map is unchanged, the allowed consensus key types
// are unchanged, and no other key in the retained stores changed or was added.
func requireV69OfflineMigrated(t *testing.T, testApp *App, artifact offlineUpgradeArtifact) {
	t.Helper()
	ctx := offlineUpgradeReadContext(testApp, testApp.LastBlockHeight())
	lastName, lastHeight := testApp.UpgradeKeeper.GetLastCompletedUpgrade(ctx)
	require.Equal(t, artifact.Upgrade, lastName)
	require.Equal(t, artifact.UpgradeHeight, lastHeight)

	require.Equal(t, artifact.ModuleVersions, offlineUpgradeModuleVersions(t, testApp),
		"v6.9 changed the module version map")
	require.Equal(t, []string{"ed25519"}, testApp.GetConsensusParams(ctx).Validator.PubKeyTypes,
		"v6.9 changed the allowed consensus key types")
	requireOfflineUpgradeRetainedStoresExcept(t, testApp, artifact.Stores, v69OfflineTouchedKey)
	requireOfflineUpgradeAddedKeysExcept(t, testApp, artifact.Stores, v69OfflineTouchedKey)
}

// v69OfflineTouchedKey reports the retained-store keys the v6.9 upgrade block is
// specified to change or add: the plan, done and protocol version entries of the
// upgrade store, the migration rate in the params store, the historical info
// staking records every block, the key transition notice staking first records
// at the upgrade block, the bank entries block rewards move every block, and the
// block time gov records every block for proposal deadlines.
func v69OfflineTouchedKey(storeName string, key []byte) bool {
	switch storeName {
	case upgradetypes.StoreKey:
		return len(key) > 0 && (key[0] == upgradetypes.PlanByte || key[0] == upgradetypes.DoneByte ||
			key[0] == upgradetypes.ProtocolVersionByte)
	case paramstypes.StoreKey:
		// BeginBlock stores the migration rate the first time it finds it unset. The source
		// phase commits without running a block, so here that is the upgrade block.
		return bytes.Equal(key, v69OfflineMigrationRateKey)
	case stakingtypes.StoreKey:
		// The upgrade block's validator set update records the key eligibility
		// rules it checked the bonded set under.
		return bytes.HasPrefix(key, stakingtypes.HistoricalInfoKey) ||
			bytes.Equal(key, stakingtypes.KeyTransitionNoticeFloorKey) ||
			bytes.Equal(key, stakingtypes.LastKeyEligibilityRulesKey)
	case banktypes.StoreKey:
		return v69OfflineBlockRewardKey(key)
	case govtypes.StoreKey:
		return bytes.Equal(key, govtypes.DeadlineBoundaryBlockTimeKey)
	}
	return false
}

// v69OfflineBlockRewardKey reports bank keys that minting and distribution
// rewrite on every block: the usei supply and the balances of the module
// accounts rewards flow through.
func v69OfflineBlockRewardKey(key []byte) bool {
	if bytes.HasPrefix(key, banktypes.SupplyKey) {
		return string(key[len(banktypes.SupplyKey):]) == sdk.DefaultBondDenom
	}
	for _, prefix := range [][]byte{banktypes.BalancesPrefix, banktypes.WeiBalancesPrefix} {
		if !bytes.HasPrefix(key, prefix) {
			continue
		}
		for _, name := range []string{authtypes.FeeCollectorName, distrtypes.ModuleName, minttypes.ModuleName} {
			if bytes.HasPrefix(key[len(prefix):], address.MustLengthPrefix(authtypes.NewModuleAddress(name))) {
				return true
			}
		}
	}
	return false
}

func requireV69OfflinePersistedPlanHasHandler(t *testing.T, testApp *App, artifact offlineUpgradeArtifact) {
	t.Helper()
	plan, found := committedOfflineUpgradePlan(t, testApp)
	require.True(t, found, "committed upgrade plan did not survive the process boundary")
	require.Equal(t, artifact.Upgrade, plan.Name)
	require.Equal(t, artifact.UpgradeHeight, plan.Height)
	require.Equal(t, LatestUpgrade, plan.Name)
	require.True(t, testApp.UpgradeKeeper.HasHandler(plan.Name),
		"target binary has no handler for persisted plan name %q", plan.Name)
}

func finalizeV69OfflineUpgrade(t *testing.T, testApp *App, height int64) {
	t.Helper()
	_, err := testApp.FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{
		Hash: []byte("offline-upgrade"),
		Header: &tmproto.Header{
			ChainID: offlineUpgradeChainID, Height: height, Time: v69OfflineUpgradeBlockTime,
		},
	})
	require.NoError(t, err)
}

// testV69OfflineUpgradeTargetSnapshot applies v6.9 to a real pre-v6.9 node home
// and requires the upgrade to be committed and recorded, and the module version
// map and the allowed consensus key types to stay as they were.
func testV69OfflineUpgradeTargetSnapshot(t *testing.T) {
	home := requireOfflineUpgradeSnapshotHome(t)
	t.Setenv("UPGRADE_VERSION_LIST", v69OfflineUpgradeName)
	chainID := readOfflineUpgradeGenesisChainID(t, home)

	testApp := openOfflineUpgradeSnapshotApp(t, home, chainID)
	sourceHeight := testApp.LastBlockHeight()
	sourceCtx := offlineUpgradeContext(testApp, sourceHeight, chainID)
	wantVersions := testApp.UpgradeKeeper.GetModuleVersionMap(sourceCtx)
	lastName, _ := testApp.UpgradeKeeper.GetLastCompletedUpgrade(sourceCtx)
	require.NotEqual(t, v69OfflineUpgradeName, lastName, "%s is not a pre-v6.9 snapshot", home)
	keyTypes := testApp.GetConsensusParams(sourceCtx).Validator.PubKeyTypes

	require.True(t, testApp.UpgradeKeeper.HasHandler(v69OfflineUpgradeName),
		"v6.9 upgrade handler is not registered; set UPGRADE_VERSION_LIST=v6.9")
	upgradeHeight := sourceHeight + 1
	testApp.UpgradeKeeper.ApplyUpgrade(offlineUpgradeContext(testApp, upgradeHeight, chainID), upgradetypes.Plan{
		Name:   v69OfflineUpgradeName,
		Height: upgradeHeight,
	})
	testApp.CommitMultiStore().Commit(true)
	closeOfflineUpgradeApp(t, testApp)

	reopened := openOfflineUpgradeSnapshotApp(t, home, chainID)
	defer closeOfflineUpgradeApp(t, reopened)
	require.Equal(t, upgradeHeight, reopened.LastBlockHeight(), "the upgrade was not committed")
	ctx := offlineUpgradeContext(reopened, upgradeHeight, chainID)
	require.Equal(t, upgradeHeight, reopened.UpgradeKeeper.GetDoneHeight(ctx, v69OfflineUpgradeName),
		"v6.9 is not recorded as done")
	require.Equal(t, wantVersions, reopened.UpgradeKeeper.GetModuleVersionMap(ctx),
		"v6.9 changed the module version map")
	require.Equal(t, keyTypes, reopened.GetConsensusParams(ctx).Validator.PubKeyTypes,
		"v6.9 changed the allowed consensus key types")
}
