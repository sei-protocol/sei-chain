package forkstate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/app"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/ed25519"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	authtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/types"
	banktypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/bank/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	tmed25519 "github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

const forkedStake = 5_000_000

var (
	forkTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	holder   = sdk.AccAddress("existing-holder-addr")
)

// newSourceApp returns an app with one bonded validator and committed state.
func newSourceApp(t *testing.T) *app.App {
	t.Helper()
	validator := tmtypes.NewValidator(tmed25519.TestSecretKey([]byte("source")).Public(), 1)
	account := authtypes.NewBaseAccount(holder, nil, 0, 0)
	balance := banktypes.Balance{
		Address: holder.String(),
		Coins:   sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 1_000)),
	}
	a := app.SetupWithGenesisValSet(t, tmtypes.NewValidatorSet([]*tmtypes.Validator{validator}),
		[]authtypes.GenesisAccount{account}, balance)
	// The helper executes a block without committing it.
	_, err := a.Commit(context.Background())
	require.NoError(t, err)
	return a
}

func testValidators(t *testing.T, a *app.App, n int) []Validator {
	t.Helper()
	validators := make([]Validator, n)
	for i := range validators {
		key, err := a.AppCodec().MarshalInterfaceJSON(ed25519.GenPrivKeyFromSecret([]byte{byte(i)}).PubKey())
		require.NoError(t, err)
		validators[i] = Validator{
			Moniker:         fmt.Sprintf("val-%d", i),
			OperatorAddress: sdk.AccAddress(fmt.Sprintf("fork-operator-addr-%d", i)).String(),
			PubKey:          key,
			Tokens:          sdk.NewInt(forkedStake),
		}
	}
	return validators
}

func readCtx(a *app.App) sdk.Context {
	return a.NewUncachedContext(false, tmproto.Header{Height: a.LastBlockHeight(), Time: forkTime})
}

func TestForkReplacesValidatorSet(t *testing.T) {
	a := newSourceApp(t)
	height := a.LastBlockHeight()
	original := a.StakingKeeper.GetAllValidators(readCtx(a))
	require.Len(t, original, 1)

	doc, err := Fork(a, Options{
		ChainID:      "fork-1",
		Validators:   testValidators(t, a, 4),
		Accounts:     []Account{{Address: holder, Coins: sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 7))}},
		GenesisTime:  forkTime,
		VotingPeriod: time.Minute,
	})
	require.NoError(t, err)

	require.Equal(t, "fork-1", doc.ChainID)
	require.Equal(t, height+2, doc.InitialHeight)
	require.Equal(t, a.LastCommitID().Hash, []byte(doc.AppHash))
	require.Equal(t, height+1, a.LastBlockHeight())
	require.Len(t, doc.Validators, 4)
	for _, v := range doc.Validators {
		require.EqualValues(t, forkedStake/1_000_000, v.Power)
	}

	ctx := readCtx(a)
	old, found := a.StakingKeeper.GetValidator(ctx, original[0].GetOperator())
	require.True(t, found)
	require.True(t, old.IsJailed())
	require.False(t, old.IsBonded())
	require.EqualValues(t, 1_007, a.BankKeeper.GetBalance(ctx, holder, sdk.DefaultBondDenom).Amount.Int64())
	require.Equal(t, time.Minute, a.GovKeeper.GetVotingParams(ctx).VotingPeriod)
	require.Equal(t, 30*time.Second, a.GovKeeper.GetVotingParams(ctx).ExpeditedVotingPeriod)
}

// Tendermint rejects a validator update that removes an unknown validator, so the
// first block must not report the original ones.
func TestForkFirstBlockReportsNoValidatorUpdates(t *testing.T) {
	a := newSourceApp(t)
	doc, err := Fork(a, Options{ChainID: "fork-1", Validators: testValidators(t, a, 4), GenesisTime: forkTime})
	require.NoError(t, err)

	// A node reads its chain ID from its configuration at startup.
	a.ChainID = doc.ChainID
	res, err := a.FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{
		Hash: []byte("first-block"),
		Header: &tmproto.Header{
			ChainID:         doc.ChainID,
			Height:          doc.InitialHeight,
			Time:            forkTime.Add(time.Second),
			ProposerAddress: doc.Validators[0].Address,
		},
	})
	require.NoError(t, err)
	require.Empty(t, res.ValidatorUpdates)
}

func TestForkSchedulesUpgradeAtFirstBlock(t *testing.T) {
	a := newSourceApp(t)
	doc, err := Fork(a, Options{
		ChainID: "fork-1", Validators: testValidators(t, a, 1), GenesisTime: forkTime, UpgradeName: "v99.0",
	})
	require.NoError(t, err)

	plan, found := a.UpgradeKeeper.GetUpgradePlan(readCtx(a))
	require.True(t, found)
	require.Equal(t, "v99.0", plan.Name)
	require.Equal(t, doc.InitialHeight, plan.Height)

	info, err := a.UpgradeKeeper.ReadUpgradeInfoFromDisk()
	require.NoError(t, err)
	require.Equal(t, "v99.0", info.Name)
	require.Equal(t, doc.InitialHeight, info.Height)
}

func TestForkRejectsInvalidOptions(t *testing.T) {
	a := newSourceApp(t)
	valid := func() Options {
		return Options{ChainID: "fork-1", Validators: testValidators(t, a, 2), GenesisTime: forkTime}
	}
	for name, tc := range map[string]struct {
		mutate func(*Options)
		want   string
	}{
		"live chain ID":  {func(o *Options) { o.ChainID = "pacific-1" }, "live network"},
		"no chain ID":    {func(o *Options) { o.ChainID = "" }, "chain ID is required"},
		"no validators":  {func(o *Options) { o.Validators = nil }, "at least one validator"},
		"missing tokens": {func(o *Options) { o.Validators[0].Tokens = sdk.Int{} }, "tokens must be positive"},
		"stake below one unit of power": {
			func(o *Options) { o.Validators[0].Tokens = sdk.NewInt(1) }, "1 of 2 validators bonded",
		},
		"duplicate consensus key": {
			func(o *Options) { o.Validators[1].PubKey = o.Validators[0].PubKey }, "create validator",
		},
	} {
		t.Run(name, func(t *testing.T) {
			opts := valid()
			tc.mutate(&opts)
			before := a.LastCommitID()
			_, err := Fork(a, opts)
			require.ErrorContains(t, err, tc.want)
			require.Equal(t, before, a.LastCommitID())
		})
	}
}

func TestRequireNoConsensusData(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "snapshots"), 0o750))
	require.NoError(t, requireNoConsensusData(dir))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "tendermint"), 0o750))
	require.ErrorContains(t, requireNoConsensusData(dir), "tendermint")
}

func TestReadValidatorsParsesTokensAsString(t *testing.T) {
	path := filepath.Join(t.TempDir(), "validators.json")
	bz, err := json.Marshal([]map[string]any{{
		"moniker": "a", "operator_address": "sei1x", "pubkey": map[string]string{"key": "k"}, "tokens": "5000000",
	}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, bz, 0o600))
	validators, err := readValidators(path)
	require.NoError(t, err)
	require.Len(t, validators, 1)
	require.EqualValues(t, 5_000_000, validators[0].Tokens.Int64())
}

func TestParseAccounts(t *testing.T) {
	accounts, err := parseAccounts([]string{holder.String() + "=5usei"})
	require.NoError(t, err)
	require.Equal(t, []Account{{Address: holder, Coins: sdk.NewCoins(sdk.NewInt64Coin("usei", 5))}}, accounts)

	_, err = parseAccounts([]string{holder.String()})
	require.ErrorContains(t, err, "is not <address>=<coins>")
}
