//go:build upgrade_v69 && offline_upgrade && upgrade_source

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	authtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/types"
	stakingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
	upgradetypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/upgrade/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	minttypes "github.com/sei-protocol/sei-chain/x/mint/types"
	"github.com/stretchr/testify/require"
)

const (
	v69OfflineUpgradeName = "v6.9"
	// v69OfflineStakingVersionBefore is the staking consensus version v6.8 records.
	// v6.9 keeps it: the new KeyTransitionNotice param is read with GetIfExists,
	// so staking needs no migration.
	v69OfflineStakingVersionBefore uint64 = 2
)

// v69OfflineSourceStores are the retained stores the source phase snapshots so
// the target phase can prove v6.9 left them as v6.8 committed them.
var v69OfflineSourceStores = []string{authtypes.StoreKey, "bank", "gov", "params", "staking", "upgrade"}

func TestV69OfflineUpgradeSource(t *testing.T) {
	root := requireOfflineUpgradePhase(t, "source")
	testApp := openOfflineUpgradeApp(t, root, true)
	ctx := testApp.GetContextForDeliverTx(nil).WithBlockTime(time.Now().UTC())
	require.Equal(t, v69OfflineStakingVersionBefore,
		testApp.UpgradeKeeper.GetModuleVersionMap(ctx)[stakingtypes.ModuleName],
		"v6.8 does not record staking at consensus version %d", v69OfflineStakingVersionBefore)
	holder := sdk.AccAddress("v69-offline-holder__")
	testApp.AccountKeeper.SetAccount(ctx, testApp.AccountKeeper.NewAccountWithAddress(ctx, holder))
	coins := sdk.NewCoins(sdk.NewInt64Coin("usei", 1_000_000))
	require.NoError(t, testApp.BankKeeper.MintCoins(ctx, minttypes.ModuleName, coins))
	require.NoError(t, testApp.BankKeeper.SendCoinsFromModuleToAccount(ctx, minttypes.ModuleName, holder, coins))
	upgradeHeight := ctx.BlockHeight() + 2
	require.NoError(t, testApp.UpgradeKeeper.ScheduleUpgrade(ctx, upgradetypes.Plan{
		Name: v69OfflineUpgradeName, Height: upgradeHeight,
	}))
	commitOfflineUpgradeApp(t, testApp)
	sourceHeight := testApp.LastBlockHeight()
	plan, found := committedOfflineUpgradePlan(t, testApp)
	require.True(t, found, "scheduled upgrade plan was not committed")
	require.Equal(t, v69OfflineUpgradeName, plan.Name)
	require.Equal(t, upgradeHeight, plan.Height)
	moduleVersions := offlineUpgradeModuleVersions(t, testApp)
	stores := snapshotOfflineUpgradeStores(t, testApp, ctx, v69OfflineSourceStores)
	closeOfflineUpgradeApp(t, testApp)
	writeOfflineUpgradeArtifact(t, root, offlineUpgradeArtifact{
		Upgrade: plan.Name, SourceHeight: sourceHeight, UpgradeHeight: upgradeHeight,
		ModuleVersions: moduleVersions, Stores: stores,
	})
	requireV69OfflineUnupgradedHalt(t, root, sourceHeight, upgradeHeight)
	copyV69OfflineUpgradeInfo(t, root, upgradeHeight)
}

// TestV69OfflineUpgradeReopen verifies that v6.8 can reopen the database v6.9
// migrated, since v6.9 deletes no store, reads it at the upgrade height, and
// refuses to produce the next block.
func TestV69OfflineUpgradeReopen(t *testing.T) {
	root := requireOfflineUpgradePhase(t, "reopen")
	artifact := readOfflineUpgradeArtifact(t, root)
	require.Equal(t, v69OfflineUpgradeName, artifact.Upgrade)
	require.NotEmpty(t, artifact.UpgradeHash)
	migrated := offlineUpgradeMigratedDatabase(t, root, artifact)
	reopenRoot := filepath.Join(root, "reopen")
	copyOfflineUpgradeDatabase(t, migrated, reopenRoot)

	testApp := openOfflineUpgradeApp(t, reopenRoot, false)
	defer closeOfflineUpgradeApp(t, testApp)
	require.Equal(t, artifact.UpgradeHeight, testApp.LastBlockHeight())
	require.Equal(t, artifact.UpgradeHash, offlineUpgradeHashString(committedOfflineUpgradeHash(t, testApp)))
	require.False(t, testApp.UpgradeKeeper.HasHandler(v69OfflineUpgradeName))

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, err := testApp.FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{
			Hash: []byte("offline-upgrade-reopen"),
			Header: &tmproto.Header{
				ChainID: offlineUpgradeChainID,
				Height:  artifact.UpgradeHeight + 1,
				Time:    time.Unix(1_700_000_010, 0).UTC(),
			},
		})
		require.NoError(t, err)
	}()
	require.NotNil(t, recovered, "v6.8 binary produced a block on a database that already applied v6.9")
	require.Contains(t, fmt.Sprint(recovered), "upgrade handler is missing for v6.9 upgrade plan")
}

// requireV69OfflineUnupgradedHalt drives a copy of the pre-upgrade database
// through the v6.9 plan height.
func requireV69OfflineUnupgradedHalt(t *testing.T, root string, sourceHeight, upgradeHeight int64) {
	t.Helper()
	haltRoot := filepath.Join(root, "unupgraded-halt")
	copyOfflineUpgradeDatabase(t, root, haltRoot)

	testApp := openOfflineUpgradeApp(t, haltRoot, false)
	require.Equal(t, sourceHeight, testApp.LastBlockHeight())
	require.False(t, testApp.UpgradeKeeper.HasHandler(v69OfflineUpgradeName), "v6.8 registered a v6.9 upgrade handler")

	var panicked any
	func() {
		defer func() { panicked = recover() }()
		_, err := testApp.FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{
			Hash: []byte("offline-upgrade-unupgraded-halt"),
			Header: &tmproto.Header{
				ChainID: offlineUpgradeChainID,
				Height:  upgradeHeight,
			},
		})
		require.NoError(t, err, "v6.8 returned from FinalizeBlock without panicking")
	}()
	require.NotNil(t, panicked, "v6.8 produced the v6.9 plan height")
	msg := fmt.Sprint(panicked)
	require.Contains(t, msg, `UPGRADE "v6.9" NEEDED`, "halt panic is missing the upgrade name: %v", panicked)
	require.Contains(t, msg, fmt.Sprintf("height: %d", upgradeHeight),
		"halt panic is missing plan height %d: %v", upgradeHeight, panicked)
	require.Equal(t, sourceHeight, testApp.LastBlockHeight(), "v6.8 committed the v6.9 plan height")
	closeOfflineUpgradeApp(t, testApp)

	reopened := openOfflineUpgradeApp(t, haltRoot, false)
	defer closeOfflineUpgradeApp(t, reopened)
	require.Equal(t, sourceHeight, reopened.LastBlockHeight(),
		"v6.8 left committed state behind after halting at the v6.9 plan height")
}

func copyV69OfflineUpgradeInfo(t *testing.T, root string, upgradeHeight int64) {
	t.Helper()
	source := filepath.Join(root, "unupgraded-halt", "home", "data", "upgrade-info.json")
	data, err := os.ReadFile(source)
	require.NoError(t, err)
	var upgradeInfo struct {
		Name   string `json:"name"`
		Height int64  `json:"height"`
	}
	require.NoError(t, json.Unmarshal(data, &upgradeInfo))
	require.Equal(t, v69OfflineUpgradeName, upgradeInfo.Name)
	require.Equal(t, upgradeHeight, upgradeInfo.Height)
	target := filepath.Join(root, "home", "data", "upgrade-info.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o750))
	copyOfflineUpgradeFile(t, source, target)
}
