//go:build upgrade_v610 && offline_upgrade && upgrade_target

package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/sei-protocol/sei-chain/app/migration"
	"github.com/sei-protocol/sei-chain/app/retiredauthz"
	"github.com/sei-protocol/sei-chain/sei-cosmos/baseapp"
	codectypes "github.com/sei-protocol/sei-chain/sei-cosmos/codec/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/secp256k1"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/types/address"
	"github.com/sei-protocol/sei-chain/sei-cosmos/types/tx/signing"
	xauthsigning "github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/signing"
	authtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/types"
	banktypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/bank/types"
	distrtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/distribution/types"
	govtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/gov/types"
	paramstypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/params/types"
	upgradetypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/upgrade/types"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/memiavl"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
	minttypes "github.com/sei-protocol/sei-chain/x/mint/types"
	"github.com/stretchr/testify/require"
)

const (
	v610OfflineUpgradeName          = "v6.10"
	v610OfflinePostUpgradeFee int64 = 200000
	// v610OfflineParamsVersion is the params consensus version after the upgrade.
	v610OfflineParamsVersion uint64 = 3
)

var (
	v610OfflineValidatorParamsKey     = []byte(baseapp.Paramspace + "/" + string(baseapp.ParamStoreKeyValidatorParams))
	v610OfflineDisabledMsgTypeURLsKey = []byte(paramstypes.ModuleName + "/" + string(paramstypes.ParamStoreKeyDisabledMsgTypeURLs))
	v610OfflineMigrationRateKey       = []byte(migration.SubspaceName + "/" + string(migration.KeyNumKeysToMigratePerBlock))
	v610OfflineUpgradeBlockTime       = time.Unix(1_700_000_000, 0).UTC()
)

// v610OfflineNativeDenom is the denom whose pointer, v610OfflineNativePointer, the
// source phase registers next to the CW pointers that v6.10 deletes.
const v610OfflineNativeDenom = "uv610offline"

var v610OfflineNativePointer = common.HexToAddress("0x0000000000000000000000000000000000069d01")

func TestV610OfflineUpgradeTarget(t *testing.T) {
	t.Run("fixture", testV610OfflineUpgradeTargetFixture)
	t.Run("snapshot", testV610OfflineUpgradeTargetSnapshot)
}

func testV610OfflineUpgradeTargetFixture(t *testing.T) {
	root := requireOfflineUpgradePhase(t, "target")
	artifact := readOfflineUpgradeArtifact(t, root)
	require.Equal(t, v610OfflineUpgradeName, artifact.Upgrade)
	require.NotEmpty(t, artifact.Retained.AuthzGranter)
	require.NotEmpty(t, artifact.Retained.TxSender)
	require.NotEmpty(t, artifact.Retained.TxSenderKey)
	require.NotEmpty(t, artifact.Retained.TxRecipient)
	require.Equal(t, artifact.SourceHeight+1, artifact.UpgradeHeight)

	t.Setenv("UPGRADE_VERSION_LIST", LatestUpgrade)

	cleanRoot := filepath.Join(root, offlineUpgradeMigratedDir)
	crashRoot := filepath.Join(root, "crash")
	noUpgradeInfoRoot := filepath.Join(root, "no-upgrade-info")
	copyOfflineUpgradeDatabase(t, root, cleanRoot)
	copyOfflineUpgradeDatabase(t, root, crashRoot)
	copyOfflineUpgradeDatabase(t, root, noUpgradeInfoRoot)

	requireV610OfflineRefusesRetainedStore(t, noUpgradeInfoRoot, artifact)

	cleanHash := applyV610OfflineUpgradeClean(t, cleanRoot, artifact)
	crashHash := applyV610OfflineUpgradeCrashReplay(t, crashRoot, artifact)
	require.Equalf(t, cleanHash, crashHash,
		"crash-replay application hash diverged from the clean single-pass hash: clean=%x crash-replay=%x",
		cleanHash, crashHash)
	recoveredHash := applyV610OfflineUpgradeAfterRefusal(t, noUpgradeInfoRoot, artifact)
	require.Equalf(t, cleanHash, recoveredHash,
		"the upgrade after restoring upgrade-info.json diverged from the clean hash: clean=%x recovered=%x",
		cleanHash, recoveredHash)

	artifact.MigratedRoot = offlineUpgradeMigratedDir
	artifact.UpgradeHash = offlineUpgradeHashString(cleanHash)
	writeOfflineUpgradeArtifact(t, root, artifact)

	txRoot := filepath.Join(root, "post-upgrade-tx")
	copyOfflineUpgradeDatabase(t, cleanRoot, txRoot)
	requireV610OfflineAuthzExecRefused(t, txRoot, artifact.Retained)
}

func applyV610OfflineUpgradeClean(t *testing.T, root string, artifact offlineUpgradeArtifact) []byte {
	t.Helper()
	testApp := openOfflineUpgradeApp(t, root, false)
	requireV610OfflinePersistedPlanHasHandler(t, testApp, artifact)
	require.Equal(t, artifact.ModuleVersions, offlineUpgradeModuleVersions(t, testApp),
		"v6.10 did not reopen the v6.8 module version map")

	finalizeV610OfflineUpgrade(t, testApp, artifact.UpgradeHeight)
	commitOfflineUpgradeApp(t, testApp)
	closeOfflineUpgradeApp(t, testApp)

	reopened := openOfflineUpgradeApp(t, root, false)
	require.Equal(t, artifact.UpgradeHeight, reopened.LastBlockHeight())
	requireV610OfflineMigrated(t, reopened, artifact)
	hash := committedOfflineUpgradeHash(t, reopened)
	closeOfflineUpgradeApp(t, reopened)
	requireV610OfflineTreeDeleted(t, root)
	return hash
}

func applyV610OfflineUpgradeCrashReplay(t *testing.T, root string, artifact offlineUpgradeArtifact) []byte {
	t.Helper()
	testApp := openOfflineUpgradeApp(t, root, false)
	requireV610OfflinePersistedPlanHasHandler(t, testApp, artifact)
	require.Equal(t, artifact.SourceHeight, testApp.LastBlockHeight())
	finalizeV610OfflineUpgrade(t, testApp, artifact.UpgradeHeight)
	closeOfflineUpgradeApp(t, testApp)

	interrupted := openOfflineUpgradeApp(t, root, false)
	require.Equal(t, artifact.SourceHeight, interrupted.LastBlockHeight(),
		"closing without commit left the crash-replay database above the pre-upgrade height")
	require.Equal(t, artifact.ModuleVersions, offlineUpgradeModuleVersions(t, interrupted),
		"closing without commit mutated the pre-upgrade version map")
	finalizeV610OfflineUpgrade(t, interrupted, artifact.UpgradeHeight)
	commitOfflineUpgradeApp(t, interrupted)
	closeOfflineUpgradeApp(t, interrupted)

	reopened := openOfflineUpgradeApp(t, root, false)
	require.Equal(t, artifact.UpgradeHeight, reopened.LastBlockHeight())
	requireV610OfflineMigrated(t, reopened, artifact)
	hash := committedOfflineUpgradeHash(t, reopened)
	closeOfflineUpgradeApp(t, reopened)
	requireV610OfflineTreeDeleted(t, root)
	return hash
}

// requireV610OfflineMigrated checks a reopened migrated database: the upgrade is
// recorded, the authz version-map entry and store are gone, params is at
// consensus version 3 with the disabled message type URLs stored as an empty
// list, the leader rule is set, the EVM forks activate at the upgrade block's time,
// the CW pointers are gone while the native pointer remains, and nothing else in
// the retained stores changed.
func requireV610OfflineMigrated(t *testing.T, testApp *App, artifact offlineUpgradeArtifact) {
	t.Helper()
	requireV610OfflineAppliedName(t, testApp, artifact)
	requireV610OfflineVersionMap(t, testApp, artifact.ModuleVersions)
	requireV610OfflineStoreDeleted(t, testApp)
	requireV610OfflineParamsStore(t, testApp, artifact.Stores[paramstypes.StoreKey])
	requireV610OfflineEVMForksActivated(t, testApp)
	requireV610OfflinePointers(t, testApp)
	requireOfflineUpgradeRetainedStoresExcept(t, testApp, artifact.Stores, v610OfflineTouchedKey)
}

// requireV610OfflinePointers requires no CW pointer to remain in the registry and the
// native pointer the source phase registered to still resolve.
func requireV610OfflinePointers(t *testing.T, testApp *App) {
	t.Helper()
	ctx := offlineUpgradeReadContext(testApp, testApp.LastBlockHeight())
	requireV610OfflineCWPointersDeleted(t, ctx, testApp)
	pointer, _, exists := testApp.EvmKeeper.GetERC20NativePointer(ctx, v610OfflineNativeDenom)
	require.True(t, exists, "v6.10 deleted the native pointer")
	require.Equal(t, v610OfflineNativePointer, pointer)
}

// requireV610OfflineCWPointersDeleted requires the EVM store to hold no registry
// entry of a pointer to or from a CW20, CW721 or CW1155 contract, no reverse
// registry entry that maps a pointer back to a CW or ERC contract, and no code ID
// of a CW wrapper.
func requireV610OfflineCWPointersDeleted(t *testing.T, ctx sdk.Context, testApp *App) {
	t.Helper()
	store := ctx.KVStore(testApp.GetKey(evmtypes.StoreKey))
	cwPointerPrefixes := [][]byte{evmtypes.PointerCWCodePrefix}
	for _, pointee := range [][]byte{
		evmtypes.PointerERC20CW20Prefix, evmtypes.PointerERC721CW721Prefix, evmtypes.PointerERC1155CW1155Prefix,
		evmtypes.PointerCW20ERC20Prefix, evmtypes.PointerCW721ERC721Prefix, evmtypes.PointerCW1155ERC1155Prefix,
	} {
		cwPointerPrefixes = append(cwPointerPrefixes, append(bytes.Clone(evmtypes.PointerRegistryPrefix), pointee...))
	}
	for _, prefix := range cwPointerPrefixes {
		iterator := sdk.KVStorePrefixIterator(store, prefix)
		left := iterator.Valid()
		require.NoError(t, iterator.Close())
		require.False(t, left, "v6.10 left an entry of a CW pointer under %x", prefix)
	}
	requireV610OfflineReverseRegistryNamesNoContract(t, store)
}

// requireV610OfflineReverseRegistryNamesNoContract requires no reverse registry entry
// to map a pointer back to a CW contract, which it names by its bech32 address, or to
// an ERC contract, which it names by 20 address bytes that do not form a denom.
func requireV610OfflineReverseRegistryNamesNoContract(t *testing.T, store sdk.KVStore) {
	t.Helper()
	iterator := sdk.KVStorePrefixIterator(store, evmtypes.PointerReverseRegistryPrefix)
	defer func() { require.NoError(t, iterator.Close()) }()
	for ; iterator.Valid(); iterator.Next() {
		pointee := iterator.Value()
		_, err := sdk.AccAddressFromBech32(string(pointee))
		require.Error(t, err, "v6.10 left reverse entry %x, which maps back to CW contract %s", iterator.Key(), pointee)
		ercContract := len(pointee) == common.AddressLength && sdk.ValidateDenom(string(pointee)) != nil
		require.False(t, ercContract, "v6.10 left reverse entry %x, which maps back to ERC contract %x", iterator.Key(), pointee)
	}
}

// requireV610OfflineParamsStore requires the committed params store to hold the
// entries the source phase recorded, the disabled message type URLs as an empty
// list, the leader rule, the migration rate, and nothing else.
func requireV610OfflineParamsStore(t *testing.T, testApp *App, before map[string]string) {
	t.Helper()
	require.Empty(t, testApp.ParamsKeeper.GetDisabledMsgTypeURLs(offlineUpgradeReadContext(testApp, testApp.LastBlockHeight())))
	want := maps.Clone(before)
	want[encodeOfflineUpgradeKey(v610OfflineDisabledMsgTypeURLsKey)] = base64.StdEncoding.EncodeToString([]byte("[]"))
	want[encodeOfflineUpgradeKey(v610OfflineValidatorParamsKey)] = base64.StdEncoding.EncodeToString([]byte(`{"pub_key_types":["ed25519"],"leader_rule":1}`))
	// BeginBlock stores the migration rate the first time it finds it unset. The source
	// phase commits without running a block, so here that is the upgrade block.
	want[encodeOfflineUpgradeKey(v610OfflineMigrationRateKey)] = base64.StdEncoding.EncodeToString([]byte(`"0"`))
	require.Equal(t, want, snapshotCommittedOfflineUpgradeStore(t, testApp, paramstypes.StoreKey),
		"v6.10 changed the params store beyond storing the disabled message type URLs and the leader rule")
}

// requireV610OfflineEVMForksActivated requires every recorded EVM fork to activate
// at the upgrade block's time.
func requireV610OfflineEVMForksActivated(t *testing.T, testApp *App) {
	t.Helper()
	ctx := offlineUpgradeReadContext(testApp, testApp.LastBlockHeight())
	for _, evmFork := range evmtypes.RecordedEVMForks {
		require.Equal(t, v610OfflineUpgradeBlockTime.Unix(), testApp.EvmKeeper.GetEVMForkActivationTime(ctx, evmFork), evmFork)
	}
}

// v610OfflineTouchedKey reports the retained-store keys the v6.10 upgrade block is
// specified to change: the plan and done entries of the upgrade store and the
// authz and params entries of its module version map, the EVM fork activation
// times, the bank entries block rewards move every block, the block time gov
// records every block for proposal deadlines, and the validator consensus
// parameters, which hold the leader rule.
func v610OfflineTouchedKey(storeName string, key []byte) bool {
	switch storeName {
	case upgradetypes.StoreKey:
		return bytes.Equal(key, offlineUpgradeModuleVersionKey(retiredauthz.ModuleName)) ||
			bytes.Equal(key, offlineUpgradeModuleVersionKey(paramstypes.ModuleName)) ||
			(len(key) > 0 && (key[0] == upgradetypes.PlanByte || key[0] == upgradetypes.DoneByte))
	case evmtypes.StoreKey:
		return bytes.HasPrefix(key, evmtypes.EVMForkActivationTimePrefix)
	case banktypes.StoreKey:
		return v610OfflineBlockRewardKey(key)
	case govtypes.StoreKey:
		return bytes.Equal(key, govtypes.DeadlineBoundaryBlockTimeKey)
	case paramstypes.StoreKey:
		return bytes.Equal(key, v610OfflineValidatorParamsKey)
	}
	return false
}

// v610OfflineBlockRewardKey reports bank keys that minting and distribution
// rewrite on every block: the usei supply and the balances of the module
// accounts rewards flow through.
func v610OfflineBlockRewardKey(key []byte) bool {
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

func requireV610OfflinePersistedPlanHasHandler(t *testing.T, testApp *App, artifact offlineUpgradeArtifact) {
	t.Helper()
	plan, found := committedOfflineUpgradePlan(t, testApp)
	require.True(t, found, "committed upgrade plan did not survive the process boundary")
	require.Equal(t, artifact.Upgrade, plan.Name)
	require.Equal(t, artifact.UpgradeHeight, plan.Height)
	require.Equal(t, LatestUpgrade, plan.Name)
	require.True(t, testApp.UpgradeKeeper.HasHandler(plan.Name),
		"target binary has no handler for persisted plan name %q", plan.Name)
}

func requireV610OfflineAppliedName(t *testing.T, testApp *App, artifact offlineUpgradeArtifact) {
	t.Helper()
	lastName, lastHeight := testApp.UpgradeKeeper.GetLastCompletedUpgrade(
		offlineUpgradeReadContext(testApp, testApp.LastBlockHeight()))
	require.Equal(t, artifact.Upgrade, lastName)
	require.Equal(t, artifact.UpgradeHeight, lastHeight)
	require.True(t, testApp.UpgradeKeeper.HasHandler(lastName),
		"target binary has no handler for applied plan name %q", lastName)
}

func finalizeV610OfflineUpgrade(t *testing.T, testApp *App, height int64) {
	t.Helper()
	_, err := testApp.FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{
		Hash: []byte("offline-upgrade"),
		Header: &tmproto.Header{
			ChainID: offlineUpgradeChainID, Height: height, Time: v610OfflineUpgradeBlockTime,
		},
	})
	require.NoError(t, err)
}

// requireV610OfflineRefusesRetainedStore requires the v6.10 handler to halt a
// node that reaches the upgrade height without upgrade-info.json, which leaves
// the authz store undeleted.
func requireV610OfflineRefusesRetainedStore(t *testing.T, root string, artifact offlineUpgradeArtifact) {
	t.Helper()
	require.NoError(t, os.Remove(filepath.Join(root, "home", "data", "upgrade-info.json")))
	testApp := openOfflineUpgradeApp(t, root, false)
	defer closeOfflineUpgradeApp(t, testApp)
	require.True(t, testApp.rootStore.MayHoldStore(retiredauthz.ModuleName),
		"%s was deleted without upgrade-info.json", retiredauthz.ModuleName)

	var refusal string
	func() {
		defer func() {
			if r := recover(); r != nil {
				refusal = fmt.Sprint(r)
			}
		}()
		_, err := testApp.FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{
			Hash: []byte("offline-upgrade"),
			Header: &tmproto.Header{
				ChainID: offlineUpgradeChainID, Height: artifact.UpgradeHeight, Time: v610OfflineUpgradeBlockTime,
			},
		})
		if err != nil {
			refusal = err.Error()
		}
	}()
	require.Contains(t, refusal, fmt.Sprintf("store %q was not deleted before the v6.10 upgrade handler ran", retiredauthz.ModuleName))
	require.Contains(t, refusal, v610OfflineUpgradeInfo(artifact.UpgradeHeight))
}

// applyV610OfflineUpgradeAfterRefusal writes upgrade-info.json as the refusal
// tells the operator to, then applies v6.10 and returns the application hash.
func applyV610OfflineUpgradeAfterRefusal(t *testing.T, root string, artifact offlineUpgradeArtifact) []byte {
	t.Helper()
	target := filepath.Join(root, "home", "data", "upgrade-info.json")
	require.NoError(t, os.WriteFile(target, []byte(v610OfflineUpgradeInfo(artifact.UpgradeHeight)), 0o600))
	return applyV610OfflineUpgradeClean(t, root, artifact)
}

// v610OfflineUpgradeInfo is the upgrade-info.json content naming v6.10 at height.
func v610OfflineUpgradeInfo(height int64) string {
	return fmt.Sprintf(`{"name":%q,"height":%d}`, v610OfflineUpgradeName, height)
}

// requireV610OfflineVersionMap requires authz to be the only module version the
// upgrade removed, with none added, and params to be at consensus version 3.
func requireV610OfflineVersionMap(t *testing.T, testApp *App, before []string) {
	t.Helper()
	after := offlineUpgradeModuleVersions(t, testApp)
	require.Equal(t, []string{retiredauthz.ModuleName}, offlineUpgradeDifference(before, after),
		"v6.10 removed an unexpected set of module versions")
	require.Empty(t, offlineUpgradeDifference(after, before), "v6.10 added a module version")
	require.False(t, offlineUpgradeHasModuleVersion(t, testApp, retiredauthz.ModuleName),
		"upgrade store still has a version-map entry for authz")
	versions := testApp.UpgradeKeeper.GetModuleVersionMap(offlineUpgradeReadContext(testApp, testApp.LastBlockHeight()))
	require.Equal(t, v610OfflineParamsVersion, versions[paramstypes.ModuleName],
		"v6.10 did not move params to consensus version %d", v610OfflineParamsVersion)
}

func requireV610OfflineStoreDeleted(t *testing.T, testApp *App) {
	t.Helper()
	require.Nil(t, testApp.GetKey(retiredauthz.ModuleName))
	for _, key := range testApp.CommitMultiStore().StoreKeys() {
		require.NotEqual(t, retiredauthz.ModuleName, key.Name())
	}
}

func requireV610OfflineTreeDeleted(t *testing.T, root string) {
	t.Helper()
	store := memiavl.NewCommitStore(filepath.Join(root, "home"), memiavl.DefaultConfig())
	defer func() {
		require.NoError(t, store.Close())
	}()
	latestVersion, err := store.GetLatestVersion()
	require.NoError(t, err)
	require.NotZero(t, latestVersion)
	_, err = store.LoadVersion(0, false)
	require.NoError(t, err)
	require.Equal(t, latestVersion, store.Version())
	require.NotNil(t, store.GetDB().TreeByName("bank"))
	require.Nil(t, store.GetDB().TreeByName(retiredauthz.ModuleName))
}

// requireV610OfflineAuthzExecRefused delivers the recorded grantee's MsgExec of a
// send from the recorded granter, which v6.8 would have executed under the
// grant, and requires it to be refused as deprecated without moving any balance
// or the grantee's sequence.
func requireV610OfflineAuthzExecRefused(t *testing.T, root string, retained offlineUpgradeRetainedState) {
	t.Helper()
	testApp := openOfflineUpgradeApp(t, root, false)
	upgradeHeight := testApp.LastBlockHeight()

	privBytes, err := hex.DecodeString(retained.TxSenderKey)
	require.NoError(t, err)
	priv := &secp256k1.PrivKey{Key: privBytes}
	grantee := sdk.MustAccAddressFromBech32(retained.TxSender)
	require.Equal(t, grantee, sdk.AccAddress(priv.PubKey().Address()),
		"recorded grantee key does not match recorded grantee address")
	granter := sdk.MustAccAddressFromBech32(retained.AuthzGranter)
	recipient := sdk.MustAccAddressFromBech32(retained.TxRecipient)
	accounts := []sdk.AccAddress{granter, grantee, recipient}

	beforeCtx := offlineUpgradeReadContext(testApp, upgradeHeight)
	balances := make(map[string]sdk.Coins, len(accounts))
	for _, account := range accounts {
		balances[account.String()] = testApp.BankKeeper.GetAllBalances(beforeCtx, account)
	}
	sequence := testApp.AccountKeeper.GetAccount(beforeCtx, grantee).GetSequence()

	send, err := codectypes.NewAnyWithValue(banktypes.NewMsgSend(granter, recipient, sdk.NewCoins(sdk.NewInt64Coin("usei", 1))))
	require.NoError(t, err)
	txBz := signV610OfflineTx(t, testApp, priv, &retiredauthz.MsgExec{Grantee: grantee.String(), Msgs: []*codectypes.Any{send}})
	res, err := testApp.FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{
		Hash: []byte("offline-upgrade-tx"),
		Header: &tmproto.Header{
			ChainID: offlineUpgradeChainID,
			Height:  upgradeHeight + 1,
			Time:    v610OfflineUpgradeBlockTime.Add(time.Second),
		},
		Txs: [][]byte{txBz},
	})
	require.NoError(t, err)
	require.Len(t, res.TxResults, 1)
	require.Equal(t, retiredauthz.ErrDeprecated.ABCICode(), res.TxResults[0].Code, res.TxResults[0].Log)
	require.Equal(t, retiredauthz.ErrDeprecated.Codespace(), res.TxResults[0].Codespace)
	commitOfflineUpgradeApp(t, testApp)
	closeOfflineUpgradeApp(t, testApp)

	reopened := openOfflineUpgradeApp(t, root, false)
	defer closeOfflineUpgradeApp(t, reopened)
	require.Equal(t, upgradeHeight+1, reopened.LastBlockHeight())
	afterCtx := offlineUpgradeReadContext(reopened, reopened.LastBlockHeight())
	for _, account := range accounts {
		require.Equal(t, balances[account.String()], reopened.BankKeeper.GetAllBalances(afterCtx, account),
			"the refused MsgExec moved the balance of %s", account)
	}
	require.Equal(t, sequence, reopened.AccountKeeper.GetAccount(afterCtx, grantee).GetSequence(),
		"the refused MsgExec advanced the grantee's sequence")
}

func signV610OfflineTx(t *testing.T, testApp *App, priv *secp256k1.PrivKey, msg sdk.Msg) []byte {
	t.Helper()
	from := sdk.AccAddress(priv.PubKey().Address())
	txConfig := testApp.GetTxConfig()
	txBuilder := txConfig.NewTxBuilder()
	require.NoError(t, txBuilder.SetMsgs(msg))
	txBuilder.SetGasLimit(1_000_000)
	txBuilder.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin("usei", v610OfflinePostUpgradeFee)))

	acc := testApp.AccountKeeper.GetAccount(offlineUpgradeReadContext(testApp, testApp.LastBlockHeight()), from)
	require.NotNil(t, acc, "signer account is missing from the migrated database")
	signerData := xauthsigning.SignerData{
		ChainID:       offlineUpgradeChainID,
		AccountNumber: acc.GetAccountNumber(),
		Sequence:      acc.GetSequence(),
	}
	signMode := txConfig.SignModeHandler().DefaultMode()
	require.NoError(t, txBuilder.SetSignatures(signing.SignatureV2{
		PubKey:   priv.PubKey(),
		Data:     &signing.SingleSignatureData{SignMode: signMode},
		Sequence: acc.GetSequence(),
	}))
	bytesToSign, err := txConfig.SignModeHandler().GetSignBytes(signMode, signerData, txBuilder.GetTx())
	require.NoError(t, err)
	signature, err := priv.Sign(bytesToSign)
	require.NoError(t, err)
	require.NoError(t, txBuilder.SetSignatures(signing.SignatureV2{
		PubKey:   priv.PubKey(),
		Data:     &signing.SingleSignatureData{SignMode: signMode, Signature: signature},
		Sequence: acc.GetSequence(),
	}))
	bz, err := txConfig.TxEncoder()(txBuilder.GetTx())
	require.NoError(t, err)
	return bz
}

// testV610OfflineUpgradeTargetSnapshot applies v6.10 to a real pre-v6.10 node home
// and requires the authz version-map entry to be removed, params to move to
// consensus version 3, nothing else in the module version map to change, the
// disabled message type URLs to be stored as an empty list, and no entry of a CW
// pointer to remain in the registry or the reverse registry.
func testV610OfflineUpgradeTargetSnapshot(t *testing.T) {
	home := requireOfflineUpgradeSnapshotHome(t)
	t.Setenv("UPGRADE_VERSION_LIST", v610OfflineUpgradeName)
	chainID := readOfflineUpgradeGenesisChainID(t, home)

	// The store loader deletes the authz store only when upgrade-info.json
	// names v6.10, as it does after the previous binary halts at the plan.
	halted := openOfflineUpgradeSnapshotApp(t, home, chainID)
	sourceHeight := halted.LastBlockHeight()
	require.NoError(t, halted.UpgradeKeeper.DumpUpgradeInfoToDisk(sourceHeight+1, v610OfflineUpgradeName))
	closeOfflineUpgradeApp(t, halted)

	testApp := openOfflineUpgradeSnapshotApp(t, home, chainID)
	require.Equal(t, sourceHeight, testApp.LastBlockHeight())
	beforeVersions := offlineUpgradeModuleVersions(t, testApp)
	require.Contains(t, beforeVersions, retiredauthz.ModuleName,
		"%s is not a pre-v6.10 snapshot: module version map is missing authz", home)
	wantVersions := testApp.UpgradeKeeper.GetModuleVersionMap(offlineUpgradeContext(testApp, sourceHeight, chainID))
	delete(wantVersions, retiredauthz.ModuleName)
	wantVersions[paramstypes.ModuleName] = v610OfflineParamsVersion

	require.True(t, testApp.UpgradeKeeper.HasHandler(v610OfflineUpgradeName),
		"v6.10 upgrade handler is not registered; set UPGRADE_VERSION_LIST=v6.10")
	upgradeHeight := sourceHeight + 1
	testApp.UpgradeKeeper.ApplyUpgrade(offlineUpgradeContext(testApp, upgradeHeight, chainID), upgradetypes.Plan{
		Name:   v610OfflineUpgradeName,
		Height: upgradeHeight,
	})
	testApp.CommitMultiStore().Commit(true)
	closeOfflineUpgradeApp(t, testApp)

	reopened := openOfflineUpgradeSnapshotApp(t, home, chainID)
	defer closeOfflineUpgradeApp(t, reopened)
	requireV610OfflineVersionMap(t, reopened, beforeVersions)
	ctx := offlineUpgradeContext(reopened, reopened.LastBlockHeight(), chainID)
	require.Equal(t, wantVersions, reopened.UpgradeKeeper.GetModuleVersionMap(ctx),
		"v6.10 changed a module version other than removing authz and moving params")
	require.Equal(t, []byte("[]"), ctx.KVStore(reopened.GetKey(paramstypes.StoreKey)).Get(v610OfflineDisabledMsgTypeURLsKey))
	requireV610OfflineCWPointersDeleted(t, ctx, reopened)
}
