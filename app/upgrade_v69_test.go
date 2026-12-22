//go:build upgrade_v69

package app_test

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/signing"
	upgradetypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/upgrade/types"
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

func TestV69CrossVersion(t *testing.T) {
	upgradetest.RunCrossVersion(t,
		func(t *testing.T, chain *upgradetest.CrossVersion) {
			versions := v69ModuleVersions(t, chain)
			require.NotEmpty(t, versions)
		},
		func(t *testing.T, chain *upgradetest.CrossVersion) {
			require.Positive(t, v69AppliedHeight(t, chain))
			require.NotEmpty(t, v69ModuleVersions(t, chain))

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
		},
	)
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
