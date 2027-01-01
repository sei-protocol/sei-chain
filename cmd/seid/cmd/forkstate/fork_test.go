package forkstate

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/app"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/ed25519"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	authtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/auth/types"
	banktypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/bank/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	tmed25519 "github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

var (
	forkTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	holder   = sdk.AccAddress("existing-holder-addr")
)

// newSourceApp returns an app with n bonded validators, the first being the strongest,
// and committed state.
func newSourceApp(t *testing.T, n int) *app.App {
	t.Helper()
	validators := make([]*tmtypes.Validator, n)
	for i := range validators {
		validators[i] = tmtypes.NewValidator(tmed25519.TestSecretKey([]byte{byte(i)}).Public(), 1)
	}
	account := authtypes.NewBaseAccount(holder, nil, 0, 0)
	balance := banktypes.Balance{
		Address: holder.String(),
		Coins:   sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 1_000)),
	}
	a := app.SetupWithGenesisValSet(t, tmtypes.NewValidatorSet(validators),
		[]authtypes.GenesisAccount{account}, balance)
	// The helper executes a block without committing it.
	_, err := a.Commit(context.Background())
	require.NoError(t, err)
	return a
}

func testKeys(t *testing.T, a *app.App, n int) []json.RawMessage {
	t.Helper()
	keys := make([]json.RawMessage, n)
	for i := range keys {
		key, err := a.AppCodec().MarshalInterfaceJSON(newKey(i))
		require.NoError(t, err)
		keys[i] = key
	}
	return keys
}

func newKey(i int) cryptotypes.PubKey {
	return ed25519.GenPrivKeyFromSecret([]byte{'n', byte(i)}).PubKey()
}

func readCtx(a *app.App) sdk.Context {
	return a.NewUncachedContext(false, tmproto.Header{Height: a.LastBlockHeight(), Time: forkTime})
}

func TestForkSwapsKeysAndKeepsStake(t *testing.T) {
	a := newSourceApp(t, 3)
	height := a.LastBlockHeight()
	before := a.StakingKeeper.GetBondedValidatorsByPower(readCtx(a))
	require.Len(t, before, 3)
	delegations := a.StakingKeeper.GetAllDelegations(readCtx(a))

	doc, err := Fork(a, Options{
		ChainID:       "fork-1",
		ValidatorKeys: testKeys(t, a, 2),
		Accounts:      []Account{{Address: holder.String(), Coins: sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 7))}},
		GenesisTime:   forkTime,
		VotingPeriod:  time.Minute,
	})
	require.NoError(t, err)

	require.Equal(t, "fork-1", doc.ChainID)
	require.Equal(t, height+2, doc.InitialHeight)
	require.Equal(t, a.LastCommitID().Hash, []byte(doc.AppHash))
	require.Equal(t, height+1, a.LastBlockHeight())
	require.Len(t, doc.Validators, 2)

	ctx := readCtx(a)
	for i, old := range before {
		v, found := a.StakingKeeper.GetValidator(ctx, old.GetOperator())
		require.True(t, found)
		require.False(t, v.IsJailed())
		require.Equal(t, old.Tokens, v.Tokens)
		require.Equal(t, old.DelegatorShares, v.DelegatorShares)
		require.Equal(t, i < 2, v.IsBonded())
		key, err := v.ConsPubKey()
		require.NoError(t, err)
		if i < 2 {
			require.True(t, newKey(i).Equals(key))
			require.True(t, a.SlashingKeeper.HasValidatorSigningInfo(ctx, sdk.GetConsAddress(key)))
		} else {
			require.True(t, v.IsUnbonding())
			oldKey, err := old.ConsPubKey()
			require.NoError(t, err)
			require.True(t, oldKey.Equals(key))
		}
	}
	require.Equal(t, delegations, a.StakingKeeper.GetAllDelegations(ctx))
	require.EqualValues(t, 1_007, a.BankKeeper.GetBalance(ctx, holder, sdk.DefaultBondDenom).Amount.Int64())
	require.Equal(t, time.Minute, a.GovKeeper.GetVotingParams(ctx).VotingPeriod)
	require.Equal(t, 30*time.Second, a.GovKeeper.GetVotingParams(ctx).ExpeditedVotingPeriod)
}

// Tendermint rejects a validator update that removes an unknown validator, so the
// first blocks must not report the original keys. The second block carries the first votes.
func TestForkFirstBlocksReportNoValidatorUpdates(t *testing.T) {
	a := newSourceApp(t, 3)
	doc, err := Fork(a, Options{ChainID: "fork-1", ValidatorKeys: testKeys(t, a, 2), GenesisTime: forkTime})
	require.NoError(t, err)

	// A node reads its chain ID from its configuration at startup.
	a.ChainID = doc.ChainID
	votes := make([]abci.VoteInfo, len(doc.Validators))
	for i, v := range doc.Validators {
		votes[i] = abci.VoteInfo{
			Validator: abci.Validator{Address: v.Address, Power: v.Power}, SignedLastBlock: true,
		}
	}
	for i, commit := range []abci.CommitInfo{{}, {Votes: votes}} {
		res, err := a.FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{
			Hash:              []byte{byte(i)},
			DecidedLastCommit: commit,
			Header: &tmproto.Header{
				ChainID:         doc.ChainID,
				Height:          doc.InitialHeight + int64(i),
				Time:            forkTime.Add(time.Duration(i+1) * time.Second),
				ProposerAddress: doc.Validators[0].Address,
			},
		})
		require.NoError(t, err)
		require.Empty(t, res.ValidatorUpdates)
		_, err = a.Commit(context.Background())
		require.NoError(t, err)
	}
}

func TestForkSchedulesUpgradeAtFirstBlock(t *testing.T) {
	a := newSourceApp(t, 1)
	doc, err := Fork(a, Options{
		ChainID: "fork-1", ValidatorKeys: testKeys(t, a, 1), GenesisTime: forkTime, UpgradeName: "v99.0",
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
	a := newSourceApp(t, 2)
	valid := func() Options {
		return Options{ChainID: "fork-1", ValidatorKeys: testKeys(t, a, 2), GenesisTime: forkTime}
	}
	current, err := a.StakingKeeper.GetBondedValidatorsByPower(readCtx(a))[1].ConsPubKey()
	require.NoError(t, err)
	currentKey, err := a.AppCodec().MarshalInterfaceJSON(current)
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		mutate func(*Options)
		want   string
	}{
		"live chain ID": {func(o *Options) { o.ChainID = "pacific-1" }, "live network"},
		"no chain ID":   {func(o *Options) { o.ChainID = "" }, "chain ID is required"},
		"no keys":       {func(o *Options) { o.ValidatorKeys = nil }, "at least one validator key"},
		"more keys than validators": {
			func(o *Options) { o.ValidatorKeys = testKeys(t, a, 3) }, "3 validator keys for 2 validators",
		},
		"repeated key": {
			func(o *Options) { o.ValidatorKeys[1] = o.ValidatorKeys[0] }, "validator key 1: already used",
		},
		"key of the original chain": {
			func(o *Options) { o.ValidatorKeys[0] = currentKey }, "validator key 0: already used",
		},
		"malformed key": {
			func(o *Options) { o.ValidatorKeys[0] = json.RawMessage(`{}`) }, "validator key 0",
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

func TestReadValidatorKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	require.NoError(t, os.WriteFile(path, []byte(`[{"key":"a"},{"key":"b"}]`), 0o600))
	keys, err := readValidatorKeys(path)
	require.NoError(t, err)
	require.Equal(t, []json.RawMessage{[]byte(`{"key":"a"}`), []byte(`{"key":"b"}`)}, keys)
}

func TestParseAccounts(t *testing.T) {
	accounts, err := parseAccounts([]string{holder.String() + "=5usei"})
	require.NoError(t, err)
	require.Equal(t, []Account{{Address: holder.String(), Coins: sdk.NewCoins(sdk.NewInt64Coin("usei", 5))}}, accounts)

	_, err = parseAccounts([]string{holder.String()})
	require.ErrorContains(t, err, "is not <address>=<coins>")
}

func TestParseImpersonations(t *testing.T) {
	parsed, err := parseImpersonations([]string{holder.String() + "=" + controller.Hex()})
	require.NoError(t, err)
	require.Equal(t, []Impersonation{{Address: holder.String(), Controller: controller}}, parsed)

	for _, value := range []string{holder.String(), holder.String() + "=" + holder.String()} {
		_, err = parseImpersonations([]string{value})
		require.ErrorContains(t, err, "is not <address>=<0x controller>")
	}
}
