//go:build upgrade_v69

package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/signing"
	paramstypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/params/types"
	upgradetypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/upgrade/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/sei-protocol/sei-chain/testutil/processblock"
	"github.com/sei-protocol/sei-chain/testutil/processblock/msgs"
	"github.com/sei-protocol/sei-chain/upgradetest"
	"github.com/stretchr/testify/require"
)

const (
	v69UpgradeName           = "v6.9"
	v69TxFee                 = 200000
	v69KeyringPassword       = "12345678\n"
	v69PostUpgradeSendAmount = "6969usei"
)

var v69PostUpgradeBankReceiver = sdk.AccAddress{
	0x69, 0x69, 0x69, 0x69, 0x69, 0x69, 0x69, 0x69, 0x69, 0x69,
	0x69, 0x69, 0x69, 0x69, 0x69, 0x69, 0x69, 0x69, 0x69, 0x69,
}

func newV69Chain(t *testing.T) *processblock.App {
	t.Helper()
	t.Setenv("UPGRADE_VERSION_LIST", v69UpgradeName)
	app := processblock.NewTestApp(t)
	processblock.CommonPreset(app)
	app.RegisterUpgradeHandlers()
	return app
}

func applyV69(t *testing.T, app *processblock.App) {
	t.Helper()
	app.UpgradeKeeper.ApplyUpgrade(app.Ctx(), upgradetypes.Plan{
		Name:   v69UpgradeName,
		Height: app.Ctx().BlockHeight(),
	})
}

func v69StoreEntries(t *testing.T, store sdk.KVStore) map[string][]byte {
	t.Helper()
	iterator := store.Iterator(nil, nil)
	defer func() { require.NoError(t, iterator.Close()) }()
	entries := map[string][]byte{}
	for ; iterator.Valid(); iterator.Next() {
		entries[string(iterator.Key())] = append([]byte(nil), iterator.Value()...)
	}
	return entries
}

func TestV69Upgrade(t *testing.T) {
	a := newV69Chain(t)
	sender := a.NewSignableAccount("v69/sender")
	recipient := a.NewAccount()
	a.FundAccount(sender, 1_000_000)

	versionsBefore := a.UpgradeKeeper.GetModuleVersionMap(a.Ctx())
	upgradeHeight := a.Ctx().BlockHeight()

	applyV69(t, a)

	require.Equal(t, upgradeHeight, a.UpgradeKeeper.GetDoneHeight(a.Ctx(), v69UpgradeName))
	require.Equal(t, versionsBefore, a.UpgradeKeeper.GetModuleVersionMap(a.Ctx()))

	const sendAmount int64 = 100_000
	results := a.RunBlockDetailed([]signing.Tx{
		a.Sign(sender, v69TxFee, msgs.Send(sender, recipient, sendAmount)),
	})
	require.Len(t, results, 1)
	require.Zero(t, results[0].Code, "post-upgrade bank send failed: %s", results[0].Log)
	require.Equal(t, sendAmount, a.BankKeeper.GetBalance(a.Ctx(), recipient, "usei").Amount.Int64())
}

func TestV69UnupgradedBinaryHaltsAtPlanHeight(t *testing.T) {
	t.Setenv("UPGRADE_VERSION_LIST", "v6.8")
	a := processblock.NewTestApp(t)
	processblock.CommonPreset(a)
	a.RegisterUpgradeHandlers()
	require.False(t, a.UpgradeKeeper.HasHandler(v69UpgradeName))
	require.NoError(t, a.UpgradeKeeper.ScheduleUpgrade(a.Ctx(), upgradetypes.Plan{
		Name: v69UpgradeName, Height: 3,
	}))
	a.RunBlock(nil)
	a.RunBlock(nil)
	// FinalizeBlock directly: RunBlock's deferred commit would replace the halt panic.
	var panicked any
	func() {
		defer func() { panicked = recover() }()
		_, err := a.FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{
			Hash:   []byte("v69-unupgraded-halt"),
			Header: &tmproto.Header{ChainID: a.ChainID, Height: a.LastBlockHeight() + 1},
		})
		require.NoError(t, err, "FinalizeBlock returned without panicking")
	}()
	require.NotNil(t, panicked, "the binary produced the v6.9 plan height")
	require.Contains(t, fmt.Sprint(panicked), `UPGRADE "v6.9" NEEDED`)
	require.Contains(t, fmt.Sprint(panicked), "height: 3")
}

// TestV69KeepsParams applies v6.9 to a chain and requires the params store,
// and with it the allowed consensus key types, to be unchanged.
func TestV69KeepsParams(t *testing.T) {
	a := newV69Chain(t)
	store := a.Ctx().KVStore(a.GetKey(paramstypes.StoreKey))
	before := v69StoreEntries(t, store)

	applyV69(t, a)

	require.Equal(t, before, v69StoreEntries(t, store), "v6.9 changed the params store")
	require.Equal(t, []string{"ed25519"}, a.GetConsensusParams(a.Ctx()).Validator.PubKeyTypes)
}

func TestV69CrossVersion(t *testing.T) {
	upgradetest.RunCrossVersion(t, seedV68State, verifyV69State)
}

// seedV68State records the v6.8 version map and validator parameters.
func seedV68State(t *testing.T, chain *upgradetest.CrossVersion) {
	require.Equal(t, v69UpgradeName, chain.UpgradeName(t))

	chain.Record(t, "module_versions", v69ModuleVersions(t, chain))
	chain.Record(t, "validator_params", v69ValidatorParams(t, chain))
}

// verifyV69State requires the upgrade to have applied at the planned height on
// every validator, the version map and the allowed consensus key types to be
// unchanged, the staking params to report the default key transition notice,
// and a bank send to succeed.
func verifyV69State(t *testing.T, chain *upgradetest.CrossVersion) {
	require.Equal(t, v69UpgradeName, chain.UpgradeName(t))

	appliedHeight := v69AppliedHeight(t, chain)
	require.Equal(t, chain.TargetHeight(t), appliedHeight)
	chain.Record(t, "applied_height", appliedHeight)
	// A header carries the application hash of the state its parent produced, so
	// the upgrade block's own result appears one height above the applied height.
	chain.RequireBlockAgreement(t, appliedHeight, appliedHeight+1, appliedHeight+2, appliedHeight+3)

	var before map[string]uint64
	chain.Replay(t, "module_versions", &before)
	after := v69ModuleVersions(t, chain)
	chain.Record(t, "module_versions_after", after)
	require.Equal(t, before, after, "v6.9 changed the version map")

	output := chain.MustSeid(t, "", "q", "staking", "params", "--output", "json")
	var params struct {
		KeyTransitionNotice string `json:"key_transition_notice"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &params), output)
	require.Equal(t, "0s", params.KeyTransitionNotice, output)

	var validatorParams string
	chain.Replay(t, "validator_params", &validatorParams)
	require.Equal(t, validatorParams, v69ValidatorParams(t, chain),
		"v6.9 changed the allowed consensus key types")

	receiverBefore := v69UseiBalance(t, chain, v69PostUpgradeBankReceiver.String())
	chain.RequireDeliverTxSuccess(t, "v6.9 bank send", chain.Seid(v69KeyringPassword,
		"tx", "bank", "send", "admin", v69PostUpgradeBankReceiver.String(), v69PostUpgradeSendAmount,
		"--from", "admin",
		"--chain-id", "sei",
		"--fees", "200000usei",
		"--gas", "2000000",
		"--broadcast-mode", "sync",
		"--yes",
		"--output", "json",
	))
	sent, err := sdk.ParseCoinNormalized(v69PostUpgradeSendAmount)
	require.NoError(t, err)
	require.Equal(t, receiverBefore.Add(sent.Amount).String(),
		v69UseiBalance(t, chain, v69PostUpgradeBankReceiver.String()).String(),
		"the bank send after v6.9 did not credit the receiver")
}

// v69ValidatorParams returns the baseapp validator parameters, which hold the
// allowed consensus key types.
func v69ValidatorParams(t *testing.T, chain *upgradetest.CrossVersion) string {
	t.Helper()
	output := chain.MustSeid(t, "", "q", "params", "subspace", "baseapp", "ValidatorParams", "--output", "json")
	var param struct {
		Value string `json:"value"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &param), output)
	require.Contains(t, param.Value, `"ed25519"`, output)
	return param.Value
}

func v69ModuleVersions(t *testing.T, chain *upgradetest.CrossVersion) map[string]uint64 {
	t.Helper()
	output := chain.MustSeid(t, "", "q", "upgrade", "module_versions", "--output", "json")
	var response struct {
		ModuleVersions []struct {
			Name    string          `json:"name"`
			Version json.RawMessage `json:"version"`
		} `json:"module_versions"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &response), output)
	versions := make(map[string]uint64, len(response.ModuleVersions))
	for _, entry := range response.ModuleVersions {
		version, err := strconv.ParseUint(strings.Trim(string(entry.Version), `"`), 10, 64)
		require.NoError(t, err, "module %s has version %s", entry.Name, entry.Version)
		versions[entry.Name] = version
	}
	return versions
}

func v69AppliedHeight(t *testing.T, chain *upgradetest.CrossVersion) int64 {
	t.Helper()
	output := chain.MustSeid(t, "", "q", "upgrade", "applied", v69UpgradeName, "--output", "json")
	var applied struct {
		Header struct {
			Height json.RawMessage `json:"height"`
		} `json:"header"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &applied), output)
	height, err := strconv.ParseInt(strings.Trim(string(applied.Header.Height), `"`), 10, 64)
	require.NoError(t, err, "applied height %s", applied.Header.Height)
	return height
}

func v69UseiBalance(t *testing.T, chain *upgradetest.CrossVersion, address string) sdk.Int {
	t.Helper()
	output := chain.MustSeid(t, "", "q", "bank", "balances", address, "--denom", "usei", "--output", "json")
	var coin struct {
		Amount json.RawMessage `json:"amount"`
	}
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(output)), &coin), output)
	amount, ok := sdk.NewIntFromString(strings.Trim(string(coin.Amount), `"`))
	require.True(t, ok, "invalid usei balance %s", coin.Amount)
	return amount
}
