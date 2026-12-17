package staking_test

import (
	"bytes"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/sei-protocol/sei-chain/app"
	gigastaking "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	pcommon "github.com/sei-protocol/sei-chain/precompiles/common"
	"github.com/sei-protocol/sei-chain/precompiles/staking"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/ed25519"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/teststaking"
	stakingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	testkeeper "github.com/sei-protocol/sei-chain/testutil/keeper"
	evmkeeper "github.com/sei-protocol/sei-chain/x/evm/keeper"
	"github.com/sei-protocol/sei-chain/x/evm/state"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

func TestStakingByAddress(t *testing.T) {
	testApp := testkeeper.EVMTestApp
	ctx := testApp.NewContext(false, tmtypes.Header{}).WithBlockHeight(2)
	k := &testApp.EvmKeeper
	src := setupValidator(t, ctx, testApp, stakingtypes.Unbonded, ed25519.GenPrivKey().PubKey())
	dst := setupValidator(t, ctx, testApp, stakingtypes.Unbonded, ed25519.GenPrivKey().PubKey())
	srcOperator := associateOperator(ctx, k, src)
	dstOperator := associateOperator(ctx, k, dst)
	privKey, seiAddr, evmAddr := fundedDelegator(t, ctx, k)
	stakingABI := pcommon.MustGetABI(f, "abi.json")
	shares := func(val sdk.ValAddress) int64 {
		d, found := testApp.StakingKeeper.GetDelegation(ctx, seiAddr, val)
		require.True(t, found)
		return d.Shares.RoundInt().Int64()
	}

	res := sendStakingTx(t, testApp, ctx, privKey, staking.DelegateByAddressMethod, weiOf(100), srcOperator)
	require.Equal(t, int64(100), shares(src))
	requireStakingLog(t, stakingABI, res.Logs[0], "Delegate", evmAddr, src.String(), weiOf(100))

	res = sendStakingTx(t, testApp, ctx, privKey, staking.RedelegateByAddressMethod, big.NewInt(0), srcOperator, dstOperator, weiOf(50))
	require.Equal(t, int64(50), shares(src))
	require.Equal(t, int64(50), shares(dst))
	requireStakingLog(t, stakingABI, res.Logs[0], "Redelegate", evmAddr, src.String(), dst.String(), big.NewInt(50))

	res = sendStakingTx(t, testApp, ctx, privKey, staking.UndelegateByAddressMethod, big.NewInt(0), srcOperator, weiOf(30))
	require.Equal(t, int64(20), shares(src))
	requireStakingLog(t, stakingABI, res.Logs[0], "Undelegate", evmAddr, src.String(), big.NewInt(30))
}

func TestStakingQueriesByAddress(t *testing.T) {
	testApp := testkeeper.EVMTestApp
	blockTime := time.Unix(1_700_000_000, 7).UTC()
	ctx := testApp.NewContext(false, tmtypes.Header{}).WithBlockHeight(2).WithBlockTime(blockTime)
	k := &testApp.EvmKeeper
	valPub := ed25519.GenPrivKey().PubKey()
	val := setupValidator(t, ctx, testApp, stakingtypes.Unbonded, valPub)
	described, found := testApp.StakingKeeper.GetValidator(ctx, val)
	require.True(t, found)
	described.Description = stakingtypes.NewDescription("moniker", "identity", "website", "security", "details")
	testApp.StakingKeeper.SetValidator(ctx, described)
	operator := associateOperator(ctx, k, val)
	privKey, seiAddr, delegator := fundedDelegator(t, ctx, k)
	sendStakingTx(t, testApp, ctx, privKey, staking.DelegateByAddressMethod, weiOf(100), operator)
	sendStakingTx(t, testApp, ctx, privKey, staking.UndelegateByAddressMethod, big.NewInt(0), operator, weiOf(30))
	query := queryFunc(t, testApp, ctx)

	// setupValidator self-delegates 100 usei, and the delegator keeps 70 of its 100.
	commission := teststaking.DefaultCommission()
	record := gigastaking.Validator{
		Operator:        operator,
		ConsensusPubkey: [32]byte(valPub.Bytes()),
		Status:          uint8(stakingtypes.Unbonded),
		Tokens:          weiOf(170),
		DelegatorShares: sharesOf(170),
		Description: gigastaking.Description{
			Moniker:         "moniker",
			Identity:        "identity",
			Website:         "website",
			SecurityContact: "security",
			Details:         "details",
		},
		CommissionRate:          commission.Rate.BigInt(),
		CommissionMaxRate:       commission.MaxRate.BigInt(),
		CommissionMaxChangeRate: commission.MaxChangeRate.BigInt(),
		CommissionUpdateTime:    uint64(blockTime.UnixNano()),
		MinSelfDelegation:       weiOf(1),
	}
	delegation := gigastaking.Delegation{Delegator: delegator, Validator: operator, Shares: sharesOf(70), Balance: weiOf(70)}
	selfDelegation := gigastaking.Delegation{Delegator: operator, Validator: operator, Shares: sharesOf(100), Balance: weiOf(100)}
	delegations := []gigastaking.Delegation{selfDelegation, delegation}
	if bytes.Compare(seiAddr, sdk.AccAddress(val)) < 0 {
		delegations = []gigastaking.Delegation{delegation, selfDelegation}
	}

	requireEVMOnlyOutput(t, staking.ValidatorByAddressMethod, query(staking.ValidatorByAddressMethod, operator), record)
	requireEVMOnlyOutput(t, staking.DelegatorValidatorByAddressMethod, query(staking.DelegatorValidatorByAddressMethod, delegator, operator), record)
	requireEVMOnlyOutput(t, staking.DelegationByAddressMethod, query(staking.DelegationByAddressMethod, delegator, operator), delegation)
	requireEVMOnlyOutput(t, staking.ValidatorDelegationsByAddressMethod, query(staking.ValidatorDelegationsByAddressMethod, operator, []byte{}), delegations, []byte{})
	requireEVMOnlyOutput(t, staking.UnbondingDelegationByAddressMethod, query(staking.UnbondingDelegationByAddressMethod, delegator, operator), gigastaking.UnbondingDelegation{
		Delegator: delegator,
		Validator: operator,
		Entries: []gigastaking.UnbondingDelegationEntry{{
			CreationHeight: 2,
			CompletionTime: uint64(blockTime.Add(testApp.StakingKeeper.UnbondingTime(ctx)).UnixNano()),
			InitialBalance: weiOf(30),
			Balance:        weiOf(30),
		}},
	})
}

func TestStakingByAddressRejectsArguments(t *testing.T) {
	testApp := testkeeper.EVMTestApp
	ctx := testApp.NewContext(false, tmtypes.Header{}).WithBlockHeight(2)
	k := &testApp.EvmKeeper
	operator := associateOperator(ctx, k, setupValidator(t, ctx, testApp, stakingtypes.Unbonded, ed25519.GenPrivKey().PubKey()))
	otherOperator := associateOperator(ctx, k, setupValidator(t, ctx, testApp, stakingtypes.Unbonded, ed25519.GenPrivKey().PubKey()))
	_, unassociated := testkeeper.MockAddressPair()
	accountSei, account := testkeeper.MockAddressPair()
	k.SetAddressMapping(ctx, accountSei, account)
	callerSei, caller := testkeeper.MockAddressPair()
	k.SetAddressMapping(ctx, callerSei, caller)

	p, err := staking.NewPrecompile(app.NewPrecompileKeepers(testApp))
	require.NoError(t, err)
	executor := p.GetExecutor().(*staking.PrecompileExecutor)

	for _, tc := range []struct {
		name   string
		method string
		args   []interface{}
		value  *big.Int
		check  func(*testing.T, error)
	}{
		{
			name:   "delegate to the zero address",
			method: staking.DelegateByAddressMethod,
			args:   []interface{}{common.Address{}},
			value:  weiOf(1),
			check:  func(t *testing.T, err error) { require.ErrorContains(t, err, "invalid addr") },
		},
		{
			name:   "delegate to an unassociated address",
			method: staking.DelegateByAddressMethod,
			args:   []interface{}{unassociated},
			value:  weiOf(1),
			check:  requireAssociationMissing(unassociated),
		},
		{
			name:   "redelegate to an unassociated address",
			method: staking.RedelegateByAddressMethod,
			args:   []interface{}{operator, unassociated, weiOf(1)},
			check:  requireAssociationMissing(unassociated),
		},
		{
			name:   "redelegate an amount that is not whole usei",
			method: staking.RedelegateByAddressMethod,
			args:   []interface{}{operator, otherOperator, big.NewInt(1)},
			check:  func(t *testing.T, err error) { require.ErrorContains(t, err, "whole number of usei") },
		},
		{
			name:   "undelegate an amount that is not whole usei",
			method: staking.UndelegateByAddressMethod,
			args:   []interface{}{operator, new(big.Int).Add(weiOf(1), big.NewInt(1))},
			check:  func(t *testing.T, err error) { require.ErrorContains(t, err, "whole number of usei") },
		},
		{
			name:   "undelegate from an account that operates no validator",
			method: staking.UndelegateByAddressMethod,
			args:   []interface{}{account, weiOf(1)},
			check:  func(t *testing.T, err error) { require.ErrorIs(t, err, stakingtypes.ErrNoValidatorFound) },
		},
		{
			name:   "query an unassociated validator address",
			method: staking.ValidatorByAddressMethod,
			args:   []interface{}{unassociated},
			check:  requireAssociationMissing(unassociated),
		},
		{
			name:   "query an account that operates no validator",
			method: staking.ValidatorByAddressMethod,
			args:   []interface{}{account},
			check:  func(t *testing.T, err error) { require.ErrorContains(t, err, "not found") },
		},
		{
			name:   "query a delegation that does not exist",
			method: staking.DelegationByAddressMethod,
			args:   []interface{}{caller, operator},
			check:  func(t *testing.T, err error) { require.ErrorContains(t, err, "not found") },
		},
		{
			name:   "query the validator of a delegator that does not delegate to it",
			method: staking.DelegatorValidatorByAddressMethod,
			args:   []interface{}{caller, operator},
			check:  func(t *testing.T, err error) { require.ErrorContains(t, err, stakingtypes.ErrNoDelegation.Error()) },
		},
		{
			name:   "query unbonding entries that do not exist",
			method: staking.UnbondingDelegationByAddressMethod,
			args:   []interface{}{caller, operator},
			check:  func(t *testing.T, err error) { require.ErrorContains(t, err, "not found") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := p.GetABI().Methods[tc.method]
			evm := &vm.EVM{StateDB: state.NewDBImpl(ctx, k, false)}
			_, _, err := executor.Execute(ctx, &method, caller, caller, tc.args, tc.value, false, evm, math.MaxUint64, nil)
			tc.check(t, err)
		})
	}
}

// TestAddressOverloadsMatchTheEVMOnlyABI requires each method that names
// validators by their operators' EVM addresses to have the EVM-only staking
// precompile's selector, mutability and result types.
func TestAddressOverloadsMatchTheEVMOnlyABI(t *testing.T) {
	stakingABI := pcommon.MustGetABI(f, "abi.json")
	for _, name := range []string{
		staking.DelegateByAddressMethod,
		staking.RedelegateByAddressMethod,
		staking.UndelegateByAddressMethod,
		staking.DelegationByAddressMethod,
		staking.ValidatorByAddressMethod,
		staking.ValidatorDelegationsByAddressMethod,
		staking.UnbondingDelegationByAddressMethod,
		staking.DelegatorValidatorByAddressMethod,
	} {
		method := stakingABI.Methods[name]
		evmOnly, err := gigastaking.ABI.MethodById(method.ID)
		require.NoError(t, err, method.Sig)
		require.Equal(t, evmOnly.Sig, method.Sig)
		require.Equal(t, evmOnly.StateMutability, method.StateMutability, method.Sig)
		require.Equal(t, argumentTypes(evmOnly.Outputs), argumentTypes(method.Outputs), method.Sig)
	}
}

// TestBareMethodNamesNameTheBech32Overloads requires each overloaded method's
// bare name in abi.json to name its bech32 overload.
func TestBareMethodNamesNameTheBech32Overloads(t *testing.T) {
	stakingABI := pcommon.MustGetABI(f, "abi.json")
	for name, sig := range map[string]string{
		"delegate":             "delegate(string)",
		"redelegate":           "redelegate(string,string,uint256)",
		"undelegate":           "undelegate(string,uint256)",
		"delegation":           "delegation(address,string)",
		"validator":            "validator(string)",
		"validatorDelegations": "validatorDelegations(string,bytes)",
		"unbondingDelegation":  "unbondingDelegation(address,string)",
		"delegatorValidator":   "delegatorValidator(address,string)",
	} {
		// solc lists overloads by selector, which puts some address overloads
		// first. abi.json lists the bech32 one first so that callers looking a
		// method up by name, such as seid tx evm call-precompile, keep passing
		// it a bech32 string.
		require.Equal(t, sig, stakingABI.Methods[name].Sig, "abi.json must list %s before its address overload", sig)
	}
}

// associateOperator links the account that operates val to a new EVM address
// and returns that address.
func associateOperator(ctx sdk.Context, k *evmkeeper.Keeper, val sdk.ValAddress) common.Address {
	_, operator := testkeeper.MockAddressPair()
	k.SetAddressMapping(ctx, sdk.AccAddress(val), operator)
	return operator
}

// fundedDelegator returns the key and addresses of a new associated account
// holding 200 SEI.
func fundedDelegator(t *testing.T, ctx sdk.Context, k *evmkeeper.Keeper) (cryptotypes.PrivKey, sdk.AccAddress, common.Address) {
	privKey := testkeeper.MockPrivateKey()
	seiAddr, evmAddr := testkeeper.PrivateKeyToAddresses(privKey)
	k.SetAddressMapping(ctx, seiAddr, evmAddr)
	amt := sdk.NewCoins(sdk.NewCoin(k.GetBaseDenom(ctx), sdk.NewInt(200000000)))
	require.NoError(t, k.BankKeeper().MintCoins(ctx, evmtypes.ModuleName, amt))
	require.NoError(t, k.BankKeeper().SendCoinsFromModuleToAccount(ctx, evmtypes.ModuleName, seiAddr, amt))
	return privKey, seiAddr, evmAddr
}

// sendStakingTx calls the staking method with args from privKey's account,
// sending value, and requires the call to succeed.
func sendStakingTx(t *testing.T, testApp *app.App, ctx sdk.Context, privKey cryptotypes.PrivKey, method string, value *big.Int, args ...interface{}) *evmtypes.Receipt {
	t.Helper()
	data, err := pcommon.MustGetABI(f, "abi.json").Pack(method, args...)
	require.NoError(t, err)
	stakingAddr := common.HexToAddress(staking.StakingAddress)
	res := executeEVMTx(t, testApp, ctx, createEVMTx(t, &testApp.EvmKeeper, ctx, privKey, &stakingAddr, data, value), privKey)
	require.Empty(t, res.VmError, method)
	return res
}

// queryFunc returns a function that runs a staking view method with args and
// returns its encoded results.
func queryFunc(t *testing.T, testApp *app.App, ctx sdk.Context) func(method string, args ...interface{}) []byte {
	p, err := staking.NewPrecompile(app.NewPrecompileKeepers(testApp))
	require.NoError(t, err)
	executor := p.GetExecutor().(*staking.PrecompileExecutor)
	return func(method string, args ...interface{}) []byte {
		m := p.GetABI().Methods[method]
		evm := &vm.EVM{StateDB: state.NewDBImpl(ctx, &testApp.EvmKeeper, false)}
		out, _, err := executor.Execute(ctx, &m, common.Address{}, common.Address{}, args, nil, true, evm, math.MaxUint64, nil)
		require.NoError(t, err, method)
		return out
	}
}

// requireEVMOnlyOutput requires out, the results of the staking method, to
// decode under the EVM-only staking precompile's ABI as want does.
func requireEVMOnlyOutput(t *testing.T, method string, out []byte, want ...interface{}) {
	t.Helper()
	evmOnly, err := gigastaking.ABI.MethodById(pcommon.MustGetABI(f, "abi.json").Methods[method].ID)
	require.NoError(t, err)
	wantOut, err := evmOnly.Outputs.Pack(want...)
	require.NoError(t, err)
	wantValues, err := evmOnly.Outputs.Unpack(wantOut)
	require.NoError(t, err)
	values, err := evmOnly.Outputs.Unpack(out)
	require.NoError(t, err)
	require.Equal(t, wantValues, values, evmOnly.Sig)
}

// requireAssociationMissing returns a check that an error reports addr as
// associated with no account.
func requireAssociationMissing(addr common.Address) func(*testing.T, error) {
	return func(t *testing.T, err error) {
		var missing evmtypes.AssociationMissingErr
		require.ErrorAs(t, err, &missing)
		require.Equal(t, addr.Hex(), missing.Address)
	}
}

// requireStakingLog requires log to be the staking event name, emitted for
// delegator, with the non-indexed values want.
func requireStakingLog(t *testing.T, stakingABI abi.ABI, log *evmtypes.Log, name string, delegator common.Address, want ...interface{}) {
	t.Helper()
	event := stakingABI.Events[name]
	require.Equal(t, []string{event.ID.Hex(), common.BytesToHash(delegator.Bytes()).Hex()}, log.Topics)
	values, err := event.Inputs.NonIndexed().Unpack(log.Data)
	require.NoError(t, err)
	require.Equal(t, want, values)
}

func argumentTypes(args abi.Arguments) []string {
	types := make([]string, len(args))
	for i, arg := range args {
		types[i] = arg.Type.String()
	}
	return types
}

// weiOf returns an amount of usei in wei.
func weiOf(usei int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(usei), state.UseiToSweiMultiplier)
}

// sharesOf returns the 1e18-scaled shares the EVM-only staking precompile
// issues for usei usei at an exchange rate of one.
func sharesOf(usei int64) *big.Int {
	return new(big.Int).Mul(weiOf(usei), sdk.OneDec().BigInt())
}
