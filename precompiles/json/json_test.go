package json_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/precompiles"
	"github.com/sei-protocol/sei-chain/precompiles/json"
	testkeeper "github.com/sei-protocol/sei-chain/testutil/keeper"
	"github.com/sei-protocol/sei-chain/x/evm/state"
)

// validArgs holds, for every method, arguments the JSON precompile parsed, so a
// passing run means the revert is the retirement rather than a rejected document.
var validArgs = map[string][]interface{}{
	"extractAsBytes":          {[]byte(`{"key":"value"}`), "key"},
	"extractAsBytesList":      {[]byte(`{"key":["1","2"]}`), "key"},
	"extractAsUint256":        {[]byte(`{"key":"12345"}`), "key"},
	"extractAsBytesFromArray": {[]byte(`["1"]`), uint16(0)},
}

func TestRetiredPrecompileRejectsCalls(t *testing.T) {
	testApp := testkeeper.EVMTestApp
	precompile, err := json.NewPrecompile(testApp.GetPrecompileKeepers())
	require.NoError(t, err)
	require.Len(t, precompile.ABI.Methods, len(validArgs))

	ctx := testApp.GetContextForDeliverTx([]byte{})
	for method, args := range validArgs {
		input, err := precompile.ABI.Pack(method, args...)
		require.NoError(t, err)
		for name, readOnly := range map[string]bool{"call": false, "staticcall": true} {
			t.Run(method+"/"+name, func(t *testing.T) {
				evm := vm.EVM{StateDB: state.NewDBImpl(ctx, &testApp.EvmKeeper, true)}
				ret, remainingGas, runErr := precompile.RunAndCalculateGas(
					&evm,
					common.Address{},
					common.Address{},
					input,
					1_000_000,
					nil,
					nil,
					readOnly,
					false,
				)
				require.ErrorIs(t, runErr, vm.ErrExecutionReverted)
				require.Positive(t, remainingGas, "the retired precompile consumed every supplied unit of gas")
				reason, unpackErr := abi.UnpackRevert(ret)
				require.NoError(t, unpackErr)
				require.Equal(t, json.ErrJSONPrecompileRetired.Error(), reason)
			})
		}
	}
}

// TestRetiredPrecompileResolvesByName requires json, the name seid tx evm
// call-precompile takes, to resolve to the retired precompile's address and ABI.
func TestRetiredPrecompileResolvesByName(t *testing.T) {
	precompile, err := json.NewPrecompile(testkeeper.EVMTestApp.GetPrecompileKeepers())
	require.NoError(t, err)
	info := precompiles.GetPrecompileInfo("json")
	require.Equal(t, precompile.Address(), info.Address)
	require.Equal(t, precompile.ABI, info.ABI)
}
