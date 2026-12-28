//go:build upgrade_v69 && offline_upgrade && upgrade_source

package app

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	authtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/types"
	upgradetypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/upgrade/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	minttypes "github.com/sei-protocol/sei-chain/x/mint/types"
	"github.com/stretchr/testify/require"
)

const v69OfflineUpgradeName = "v6.9"

var v69OfflineSourceStores = []string{authtypes.StoreKey, "bank", "upgrade"}

func TestV69OfflineUpgradeSource(t *testing.T) {
	root := requireOfflineUpgradePhase(t, "source")
	testApp := openOfflineUpgradeApp(t, root, true)
	ctx := testApp.GetContextForDeliverTx(nil).WithBlockTime(time.Now().UTC())
	holder := sdk.AccAddress("v69-offline-holder__")
	testApp.AccountKeeper.SetAccount(ctx, testApp.AccountKeeper.NewAccountWithAddress(ctx, holder))
	coins := sdk.NewCoins(sdk.NewInt64Coin("usei", 1_000_000))
	require.NoError(t, testApp.BankKeeper.MintCoins(ctx, minttypes.ModuleName, coins))
	require.NoError(t, testApp.BankKeeper.SendCoinsFromModuleToAccount(ctx, minttypes.ModuleName, holder, coins))

	upgradeHeight := ctx.BlockHeight() + 2
	require.NoError(t, testApp.UpgradeKeeper.ScheduleUpgrade(ctx, upgradetypes.Plan{
		Name:   v69OfflineUpgradeName,
		Height: upgradeHeight,
	}))
	commitOfflineUpgradeApp(t, testApp)

	sourceHeight := testApp.LastBlockHeight()
	plan, found := committedOfflineUpgradePlan(t, testApp)
	require.True(t, found, "scheduled upgrade plan was not committed")
	require.Equal(t, v69OfflineUpgradeName, plan.Name)
	require.Equal(t, upgradeHeight, plan.Height)

	moduleVersions := offlineUpgradeModuleVersions(t, testApp)
	storeNames := make([]string, 0, len(v69OfflineSourceStores))
	for _, name := range v69OfflineSourceStores {
		if testApp.GetKey(name) != nil {
			storeNames = append(storeNames, name)
		}
	}
	stores := snapshotOfflineUpgradeStores(t, testApp, ctx, storeNames)
	closeOfflineUpgradeApp(t, testApp)

	requireV69OfflineUnupgradedHalt(t, root, sourceHeight, upgradeHeight)
	writeOfflineUpgradeArtifact(t, root, offlineUpgradeArtifact{
		Upgrade:        plan.Name,
		SourceHeight:   sourceHeight,
		UpgradeHeight:  upgradeHeight,
		ModuleVersions: moduleVersions,
		Stores:         stores,
	})
}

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
	require.Contains(t, msg, `UPGRADE "v6.9" NEEDED`)
	require.Contains(t, msg, fmt.Sprintf("height: %d", upgradeHeight))
	require.Equal(t, sourceHeight, testApp.LastBlockHeight())
	closeOfflineUpgradeApp(t, testApp)

	reopened := openOfflineUpgradeApp(t, haltRoot, false)
	defer closeOfflineUpgradeApp(t, reopened)
	require.Equal(t, sourceHeight, reopened.LastBlockHeight(),
		"v6.8 left committed state behind after halting at the v6.9 plan height")
}
