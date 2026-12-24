package staking_test

import (
	"fmt"
	"log"
	"testing"
	"time"

	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	seiapp "github.com/sei-protocol/sei-chain/app"
	"github.com/sei-protocol/sei-chain/app/apptesting"
	codectypes "github.com/sei-protocol/sei-chain/sei-cosmos/codec/types"
	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/ed25519"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/teststaking"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

func bootstrapGenesisTest(t *testing.T, numAddrs int) (*seiapp.App, sdk.Context, []sdk.AccAddress) {
	_, app, ctx := getBaseSimappWithCustomKeeper(t)

	addrDels, _ := generateAddresses(app, ctx, numAddrs, sdk.NewInt(10000))
	return app, ctx, addrDels
}

func TestInitGenesis(t *testing.T) {
	app, ctx, addrs := bootstrapGenesisTest(t, 10)

	valTokens := app.StakingKeeper.TokensFromConsensusPower(ctx, 1)

	params := app.StakingKeeper.GetParams(ctx)
	validators := app.StakingKeeper.GetAllValidators(ctx)
	var delegations []types.Delegation

	pk0, err := codectypes.NewAnyWithValue(PKs[0])
	require.NoError(t, err)

	pk1, err := codectypes.NewAnyWithValue(PKs[1])
	require.NoError(t, err)

	// initialize the validators
	bondedVal1 := types.Validator{
		OperatorAddress: sdk.ValAddress(addrs[0]).String(),
		ConsensusPubkey: pk0,
		Status:          types.Bonded,
		Tokens:          valTokens,
		DelegatorShares: valTokens.ToDec(),
		Description:     types.NewDescription("hoop", "", "", "", ""),
	}
	bondedVal2 := types.Validator{
		OperatorAddress: sdk.ValAddress(addrs[1]).String(),
		ConsensusPubkey: pk1,
		Status:          types.Bonded,
		Tokens:          valTokens,
		DelegatorShares: valTokens.ToDec(),
		Description:     types.NewDescription("bloop", "", "", "", ""),
	}

	// append new bonded validators to the list
	validators = append(validators, bondedVal1, bondedVal2)
	log.Printf("%#v", len(validators))
	// mint coins in the bonded pool representing the validators coins
	require.NoError(t,
		apptesting.FundModuleAccount(
			app.BankKeeper,
			ctx,
			types.BondedPoolName,
			sdk.NewCoins(
				sdk.NewCoin(params.BondDenom, valTokens.MulRaw((int64)(len(validators)))),
			),
		),
	)
	genesisState := types.NewGenesisState(params, validators, delegations)
	vals := staking.InitGenesis(ctx, app.StakingKeeper, app.AccountKeeper, app.BankKeeper, genesisState)

	require.Equal(t, genesisState.Params, app.StakingKeeper.GetParams(ctx))
	require.Equal(t, genesisState.Delegations, app.StakingKeeper.GetAllDelegations(ctx))

	// now make sure the validators are bonded and intra-tx counters are correct
	resVal, found := app.StakingKeeper.GetValidator(ctx, sdk.ValAddress(addrs[0]))
	require.True(t, found)
	require.Equal(t, types.Bonded, resVal.Status)

	resVal, found = app.StakingKeeper.GetValidator(ctx, sdk.ValAddress(addrs[1]))
	require.True(t, found)
	require.Equal(t, types.Bonded, resVal.Status)

	abcivals := make([]abci.ValidatorUpdate, len(vals))
	for i, val := range validators {
		abcivals[i] = val.ABCIValidatorUpdate(app.StakingKeeper.PowerReduction(ctx))
	}

	require.Equal(t, abcivals, vals)
}

func TestInitGenesisIndexesDelegationsByValidator(t *testing.T) {
	app, ctx, addrs := bootstrapGenesisTest(t, 2)
	store := ctx.KVStore(app.StakingKeeper.GetStoreKey())
	store.Delete(types.DelegationByValIndexReadyKey)

	valTokens := app.StakingKeeper.TokensFromConsensusPower(ctx, 1)
	params := app.StakingKeeper.GetParams(ctx)
	pk, err := codectypes.NewAnyWithValue(PKs[0])
	require.NoError(t, err)
	valAddr := sdk.ValAddress(addrs[0])
	validator := types.Validator{
		OperatorAddress: valAddr.String(),
		ConsensusPubkey: pk,
		Status:          types.Bonded,
		Tokens:          valTokens,
		DelegatorShares: valTokens.ToDec(),
		Description:     types.NewDescription("hoop", "", "", "", ""),
	}
	validators := append(app.StakingKeeper.GetAllValidators(ctx), validator)
	require.NoError(t, apptesting.FundModuleAccount(app.BankKeeper, ctx, types.BondedPoolName,
		sdk.NewCoins(sdk.NewCoin(params.BondDenom, valTokens.MulRaw(int64(len(validators)))))))
	delegation := types.NewDelegation(addrs[1], valAddr, valTokens.ToDec())

	staking.InitGenesis(ctx, app.StakingKeeper, app.AccountKeeper, app.BankKeeper,
		types.NewGenesisState(params, validators, []types.Delegation{delegation}))

	require.True(t, app.StakingKeeper.DelegationByValIndexReady(ctx))
	require.True(t, store.Has(types.GetDelegationByValIndexKey(addrs[1], valAddr)))
}

func TestInitGenesis_PoolsBalanceMismatch(t *testing.T) {
	app := seiapp.Setup(t, false, false, false)
	ctx := app.NewContext(false, tmproto.Header{})

	consPub, err := codectypes.NewAnyWithValue(PKs[0])
	require.NoError(t, err)

	// create mock validator
	validator := types.Validator{
		OperatorAddress: sdk.ValAddress("12345678901234567890").String(),
		ConsensusPubkey: consPub,
		Jailed:          false,
		Tokens:          sdk.NewInt(10),
		DelegatorShares: sdk.NewInt(10).ToDec(),
		Description:     types.NewDescription("bloop", "", "", "", ""),
	}
	// valid params
	params := types.Params{
		UnbondingTime: 10000,
		MaxValidators: 1,
		MaxEntries:    10,
		BondDenom:     "usei",
	}

	// test

	require.Panics(t, func() {
		// setting validator status to bonded so the balance counts towards bonded pool
		validator.Status = types.Bonded
		staking.InitGenesis(ctx, app.StakingKeeper, app.AccountKeeper, app.BankKeeper, &types.GenesisState{
			Params:     params,
			Validators: []types.Validator{validator},
		})
	}, "should panic because bonded pool balance is different from bonded pool coins")

	require.Panics(t, func() {
		// setting validator status to unbonded so the balance counts towards not bonded pool
		validator.Status = types.Unbonded
		staking.InitGenesis(ctx, app.StakingKeeper, app.AccountKeeper, app.BankKeeper, &types.GenesisState{
			Params:     params,
			Validators: []types.Validator{validator},
		})
	}, "should panic because not bonded pool balance is different from not bonded pool coins")
}

func TestInitGenesisLargeValidatorSet(t *testing.T) {
	size := 200
	require.True(t, size > 100)

	app, ctx, addrs := bootstrapGenesisTest(t, 200)

	params := app.StakingKeeper.GetParams(ctx)
	delegations := []types.Delegation{}
	validators := make([]types.Validator, size)
	var err error

	bondedPoolAmt := sdk.ZeroInt()
	for i := range validators {
		validators[i], err = types.NewValidator(sdk.ValAddress(addrs[i]),
			PKs[i], types.NewDescription(fmt.Sprintf("#%d", i), "", "", "", ""))
		require.NoError(t, err)
		validators[i].Status = types.Bonded

		tokens := app.StakingKeeper.TokensFromConsensusPower(ctx, 1)
		if i < 100 {
			tokens = app.StakingKeeper.TokensFromConsensusPower(ctx, 2)
		}
		validators[i].Tokens = tokens
		validators[i].DelegatorShares = tokens.ToDec()
		// add bonded coins
		bondedPoolAmt = bondedPoolAmt.Add(tokens)
	}

	genesisState := types.NewGenesisState(params, validators, delegations)

	// mint coins in the bonded pool representing the validators coins
	require.NoError(t,
		apptesting.FundModuleAccount(
			app.BankKeeper,
			ctx,
			types.BondedPoolName,
			sdk.NewCoins(sdk.NewCoin(params.BondDenom, bondedPoolAmt)),
		),
	)

	vals := staking.InitGenesis(ctx, app.StakingKeeper, app.AccountKeeper, app.BankKeeper, genesisState)

	abcivals := make([]abci.ValidatorUpdate, 35)
	for i, val := range validators[:35] {
		abcivals[i] = val.ABCIValidatorUpdate(app.StakingKeeper.PowerReduction(ctx))
	}

	require.Equal(t, abcivals, vals)
}

func TestValidateGenesis(t *testing.T) {
	genValidators1 := make([]types.Validator, 1, 5)
	pk := ed25519.GenPrivKey().PubKey()
	genValidators1[0] = teststaking.NewValidator(t, sdk.ValAddress(pk.Address()), pk)
	genValidators1[0].Tokens = sdk.OneInt()
	genValidators1[0].DelegatorShares = sdk.OneDec()
	mldsa44 := pqPubKey(t, string(tmcrypto.KeyTypeMLDSA44), "a")
	// genValidators returns a fresh copy of one bonded-capable genesis validator.
	genValidators := func() []types.Validator {
		v := teststaking.NewValidator(t, sdk.ValAddress(pk.Address()), pk)
		v.Tokens = sdk.OneInt()
		v.DelegatorShares = sdk.OneDec()
		return []types.Validator{v}
	}
	valAddr := sdk.ValAddress(pk.Address()).String()

	tests := []struct {
		name    string
		mutate  func(*types.GenesisState)
		wantErr bool
	}{
		{"default", func(*types.GenesisState) {}, false},
		// validate genesis validators
		{"duplicate validator", func(data *types.GenesisState) {
			data.Validators = genValidators1
			data.Validators = append(data.Validators, genValidators1[0])
		}, true},
		{"no delegator shares", func(data *types.GenesisState) {
			data.Validators = genValidators1
			data.Validators[0].DelegatorShares = sdk.ZeroDec()
		}, true},
		{"jailed and bonded validator", func(data *types.GenesisState) {
			data.Validators = genValidators1
			data.Validators[0].Jailed = true
			data.Validators[0].Status = types.Bonded
		}, true},
		{"invalid vp threshold", func(data *types.GenesisState) {
			data.Params.MaxVotingPowerEnforcementThreshold = sdk.NewInt(-1)
		}, true},
		{"invalid vp ratio", func(data *types.GenesisState) {
			data.Params.MaxVotingPowerRatio = sdk.NewDec(2)
		}, true},
		{"key commitments", func(data *types.GenesisState) {
			data.Validators = genValidators()
			data.ConsPubKeyCommitments = commitments(t, valAddr, 0, pk, mldsa44)
		}, false},
		{"key commitments for a non-validator", func(data *types.GenesisState) {
			data.Validators = genValidators()
			data.ConsPubKeyCommitments = commitments(t, sdk.ValAddress(mldsa44.Address()).String(), 0, mldsa44)
		}, true},
		{"duplicate key commitments", func(data *types.GenesisState) {
			data.Validators = genValidators()
			c := commitments(t, valAddr, 0, mldsa44)
			data.ConsPubKeyCommitments = append(c, c...)
		}, true},
		{"too many key commitments", func(data *types.GenesisState) {
			data.Validators = genValidators()
			data.ConsPubKeyCommitments = commitments(t, valAddr, 0, pk, mldsa44,
				pqPubKey(t, string(tmcrypto.KeyTypeMLDSA65), "b"), pqPubKey(t, string(tmcrypto.KeyTypeMLDSA87), "c"), pqPubKey(t, string(tmcrypto.KeyTypeMLDSA44), "d"))
		}, true},
		{"too many key commitments with the active key implied", func(data *types.GenesisState) {
			data.Validators = genValidators()
			data.ConsPubKeyCommitments = commitments(t, valAddr, 0, mldsa44,
				pqPubKey(t, string(tmcrypto.KeyTypeMLDSA65), "b"), pqPubKey(t, string(tmcrypto.KeyTypeMLDSA87), "c"), pqPubKey(t, string(tmcrypto.KeyTypeMLDSA44), "d"))
		}, true},
		{"four key commitments with the active key implied", func(data *types.GenesisState) {
			data.Validators = genValidators()
			data.ConsPubKeyCommitments = commitments(t, valAddr, 0, mldsa44,
				pqPubKey(t, string(tmcrypto.KeyTypeMLDSA65), "b"), pqPubKey(t, string(tmcrypto.KeyTypeMLDSA87), "c"))
		}, false},
		{"key committed twice", func(data *types.GenesisState) {
			data.Validators = genValidators()
			data.ConsPubKeyCommitments = commitments(t, valAddr, 0, mldsa44, mldsa44)
		}, true},
		{"negative key commitment height", func(data *types.GenesisState) {
			data.Validators = genValidators()
			data.ConsPubKeyCommitments = commitments(t, valAddr, -1, mldsa44)
		}, true},
		{"key commitment without a key", func(data *types.GenesisState) {
			data.Validators = genValidators()
			data.ConsPubKeyCommitments = []types.ValidatorConsPubKeyCommitments{{
				ValidatorAddress: valAddr, Commitments: []types.ConsPubKeyCommitment{{}},
			}}
		}, true},
		{"committed key not committable", func(data *types.GenesisState) {
			data.Validators = genValidators()
			data.ConsPubKeyCommitments = commitments(t, valAddr, 0, ed25519.GenPrivKey().PubKey())
		}, true},
		{"committed key is another validator's", func(data *types.GenesisState) {
			other := teststaking.NewValidator(t, sdk.ValAddress(mldsa44.Address()), mldsa44)
			other.Tokens = sdk.OneInt()
			other.DelegatorShares = sdk.OneDec()
			data.Validators = append(genValidators(), other)
			data.ConsPubKeyCommitments = commitments(t, valAddr, 0, mldsa44)
		}, true},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			genesisState := types.DefaultGenesisState()
			tt.mutate(genesisState)
			if tt.wantErr {
				assert.Error(t, staking.ValidateGenesis(genesisState))
			} else {
				assert.NoError(t, staking.ValidateGenesis(genesisState))
			}
		})
	}
}

func pqPubKey(t *testing.T, keyType, seed string) cryptotypes.PubKey {
	t.Helper()
	pk, err := cryptocodec.FromTmPubKeyInterface(tmcrypto.TestPrivKey(tmcrypto.KeyType(keyType), []byte(seed)).Public())
	require.NoError(t, err)
	return pk
}

// commitments returns valAddr's commitments to pks, all at height.
func commitments(t *testing.T, valAddr string, height int64, pks ...cryptotypes.PubKey) []types.ValidatorConsPubKeyCommitments {
	t.Helper()
	vc := types.ValidatorConsPubKeyCommitments{ValidatorAddress: valAddr}
	for _, pk := range pks {
		pkAny, err := codectypes.NewAnyWithValue(pk)
		require.NoError(t, err)
		vc.Commitments = append(vc.Commitments, types.ConsPubKeyCommitment{Pubkey: pkAny, Height: height})
	}
	return []types.ValidatorConsPubKeyCommitments{vc}
}

// TestValidateKeyTransitionGenesis rejects a key transition genesis state that
// the key transition rules could not reach.
func TestValidateKeyTransitionGenesis(t *testing.T) {
	switchTime := time.Unix(1_000_000, 0).UTC()
	valid := func() *types.GenesisState {
		data := types.DefaultGenesisState()
		data.KeyTransition = &types.KeyTransition{PubKeyTypes: []string{string(tmcrypto.KeyTypeMLDSA44)}, SwitchTime: switchTime}
		data.ConsPubKeyTypeRemovals = []types.ConsPubKeyTypeRemoval{{PubKeyType: string(tmcrypto.KeyTypeEd25519), Height: 10}}
		data.MinKeyTransitionNotice = time.Hour
		data.KeyTransitionNoticeFloor = types.KeyTransitionNoticeFloor{Last: time.Hour, Floor: time.Hour}
		return data
	}
	require.NoError(t, staking.ValidateGenesis(valid()))

	for name, mutate := range map[string]func(*types.GenesisState){
		"negative key commit cutoff":      func(d *types.GenesisState) { d.KeyCommitCutoffHeight = -1 },
		"unknown key type":                func(d *types.GenesisState) { d.KeyTransition.PubKeyTypes = []string{"rsa"} },
		"no committable scheme":           func(d *types.GenesisState) { d.KeyTransition.PubKeyTypes = []string{string(tmcrypto.KeyTypeEd25519)} },
		"no switch time":                  func(d *types.GenesisState) { d.KeyTransition.SwitchTime = time.Time{} },
		"widened":                         func(d *types.GenesisState) { d.KeyTransition.Widened = true },
		"negative minimum notice":         func(d *types.GenesisState) { d.MinKeyTransitionNotice = -time.Hour },
		"negative notice floor":           func(d *types.GenesisState) { d.KeyTransitionNoticeFloor.Floor = -time.Hour },
		"negative last notice":            func(d *types.GenesisState) { d.KeyTransitionNoticeFloor.Last = -time.Hour },
		"removal of an unknown key type":  func(d *types.GenesisState) { d.ConsPubKeyTypeRemovals[0].PubKeyType = "rsa" },
		"removal at a nonpositive height": func(d *types.GenesisState) { d.ConsPubKeyTypeRemovals[0].Height = 0 },
		"negative key transition notice":  func(d *types.GenesisState) { d.Params.KeyTransitionNotice = -time.Hour },
	} {
		data := valid()
		mutate(data)
		require.Error(t, staking.ValidateGenesis(data), name)
	}
}
