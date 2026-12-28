package staking

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
)

func TestMultiHooksRunEachHookInOrder(t *testing.T) {
	var first, second hookLog
	m := MultiHooks{loggingHooks{&first}, loggingHooks{&second}}
	var block precompiles.BlockContext
	require.NoError(t, m.AfterValidatorCreated(block, nil, val1))
	require.NoError(t, m.BeforeValidatorModified(block, nil, val1))
	require.NoError(t, m.BeforeDelegationCreated(block, nil, alice, val1))
	require.NoError(t, m.BeforeDelegationSharesModified(block, nil, alice, val1))
	require.NoError(t, m.BeforeDelegationRemoved(block, nil, alice, val1))
	require.NoError(t, m.AfterDelegationModified(block, nil, alice, val1))
	require.NoError(t, m.AfterValidatorBonded(block, nil, val1))
	require.NoError(t, m.AfterValidatorBeginUnbonding(block, nil, val1))
	require.NoError(t, m.AfterValidatorRemoved(block, nil, val1))
	require.Equal(t, hookLog{
		"AfterValidatorCreated " + val1.Hex(),
		"BeforeValidatorModified " + val1.Hex(),
		"BeforeDelegationCreated " + alice.Hex() + " " + val1.Hex(),
		"BeforeDelegationSharesModified " + alice.Hex() + " " + val1.Hex(),
		"BeforeDelegationRemoved " + alice.Hex() + " " + val1.Hex(),
		"AfterDelegationModified " + alice.Hex() + " " + val1.Hex(),
		"AfterValidatorBonded " + val1.Hex(),
		"AfterValidatorBeginUnbonding " + val1.Hex(),
		"AfterValidatorRemoved " + val1.Hex(),
	}, first)
	require.Equal(t, first, second, "every hook sees every call")
}

func TestMultiHooksStopAtTheFirstFailure(t *testing.T) {
	errHook := errors.New("hook failed")
	var log hookLog
	m := MultiHooks{failingHook{afterValidatorCreated: errHook}, loggingHooks{&log}}
	require.ErrorIs(t, m.AfterValidatorCreated(precompiles.BlockContext{}, nil, val1), errHook)
	require.Empty(t, log, "the hooks after the failing one are not called")
}
