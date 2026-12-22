//go:build upgrade_v69 && offline_upgrade && upgrade_target

package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	authtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/stretchr/testify/require"
)

const v69OfflineUpgradeName = "v6.9"

var v69OfflineUpgradeBlockTime = time.Unix(1_700_000_000, 0).UTC()

func TestV69OfflineUpgradeTarget(t *testing.T) {
	root := requireOfflineUpgradePhase(t, "target")
	artifact := readOfflineUpgradeArtifact(t, root)
	require.Equal(t, v69OfflineUpgradeName, artifact.Upgrade)
	require.Equal(t, artifact.SourceHeight+1, artifact.UpgradeHeight)

	t.Setenv("UPGRADE_VERSION_LIST", LatestUpgrade)

	cleanRoot := filepath.Join(root, offlineUpgradeMigratedDir)
	copyOfflineUpgradeDatabase(t, root, cleanRoot)

	testApp := openOfflineUpgradeApp(t, cleanRoot, false)
	defer closeOfflineUpgradeApp(t, testApp)

	require.Equal(t, artifact.SourceHeight, testApp.LastBlockHeight())
	require.True(t, testApp.UpgradeKeeper.HasHandler(v69OfflineUpgradeName))

	_, err := testApp.FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{
		Hash: []byte("offline-upgrade-v69-target"),
		Header: &tmproto.Header{
			ChainID: offlineUpgradeChainID,
			Height:  artifact.UpgradeHeight,
			Time:    v69OfflineUpgradeBlockTime,
		},
	})
	require.NoError(t, err)
	commitOfflineUpgradeApp(t, testApp)

	require.Equal(t, artifact.UpgradeHeight, testApp.LastBlockHeight())
	readCtx := offlineUpgradeReadContext(testApp, artifact.UpgradeHeight)
	require.Equal(t, artifact.UpgradeHeight, testApp.UpgradeKeeper.GetDoneHeight(readCtx, v69OfflineUpgradeName))
	require.Equal(t, artifact.ModuleVersions, offlineUpgradeModuleVersions(t, testApp))

	retainedStores := make(map[string]map[string]string, len(artifact.Stores))
	for _, name := range []string{authtypes.StoreKey, "bank"} {
		if snap, ok := artifact.Stores[name]; ok {
			retainedStores[name] = snap
		}
	}
	requireOfflineUpgradeRetainedStores(t, testApp, retainedStores)

	artifact.MigratedRoot = offlineUpgradeMigratedDir
	artifact.UpgradeHash = offlineUpgradeHashString(committedOfflineUpgradeHash(t, testApp))
	writeOfflineUpgradeArtifact(t, root, artifact)
}
