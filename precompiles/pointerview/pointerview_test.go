package pointerview_test

import (
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/sei-protocol/sei-chain/precompiles/pointerview"
	testkeeper "github.com/sei-protocol/sei-chain/testutil/keeper"
	"github.com/sei-protocol/sei-chain/x/evm/artifacts/native"
	"github.com/sei-protocol/sei-chain/x/evm/state"
	"github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

func TestPointerView(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	ctx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).WithBlockTime(time.Now())
	p, err := pointerview.NewPrecompile(testkeeper.EVMTestApp.GetPrecompileKeepers())
	require.Nil(t, err)
	_, pointer := testkeeper.MockAddressPair()
	k.SetERC20NativePointer(ctx, "test", pointer)
	m, err := p.ABI.MethodById(p.GetExecutor().(*pointerview.PrecompileExecutor).GetNativePointerID)
	require.Nil(t, err)
	ret, err := p.GetExecutor().(*pointerview.PrecompileExecutor).GetNative(ctx, m, []interface{}{"test"})
	require.Nil(t, err)
	outputs, err := m.Outputs.Unpack(ret)
	require.Nil(t, err)
	require.Equal(t, pointer, outputs[0].(common.Address))
	require.Equal(t, native.CurrentVersion, outputs[1].(uint16))
	require.True(t, outputs[2].(bool))
	ret, err = p.GetExecutor().(*pointerview.PrecompileExecutor).GetNative(ctx, m, []interface{}{"test2"})
	require.Nil(t, err)
	outputs, err = m.Outputs.Unpack(ret)
	require.Nil(t, err)
	require.False(t, outputs[2].(bool))
}

func TestCWPointerLookupsRevert(t *testing.T) {
	testApp := testkeeper.EVMTestApp
	p, err := pointerview.NewPrecompile(testApp.GetPrecompileKeepers())
	require.NoError(t, err)
	cwAddress, _ := testkeeper.MockAddressPair()

	ctx := testApp.GetContextForDeliverTx([]byte{})
	for _, method := range []string{pointerview.GetCW20Pointer, pointerview.GetCW721Pointer, pointerview.GetCW1155Pointer} {
		input, err := p.ABI.Pack(method, cwAddress.String())
		require.NoError(t, err)
		for name, readOnly := range map[string]bool{"call": false, "staticcall": true} {
			t.Run(method+"/"+name, func(t *testing.T) {
				evm := vm.EVM{StateDB: state.NewDBImpl(ctx, &testApp.EvmKeeper, true)}
				ret, remainingGas, runErr := p.RunAndCalculateGas(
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
				require.Positive(t, remainingGas, "the retired lookup consumed every supplied unit of gas")
				reason, unpackErr := abi.UnpackRevert(ret)
				require.NoError(t, unpackErr)
				require.Equal(t, types.ErrCWPointerRetired.Error(), reason)
			})
		}
	}
}
