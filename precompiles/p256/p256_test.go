package p256_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/precompiles/p256"
	testkeeper "github.com/sei-protocol/sei-chain/testutil/keeper"
	"github.com/sei-protocol/sei-chain/x/evm/state"
)

// validSignature is CallP256Verify from go-ethereum's
// core/vm/testdata/precompiles/p256Verify.json, so a passing run means the revert
// is the retirement rather than a rejected signature.
var validSignature = hexutil.MustDecode("0x4cee90eb86eaa050036147a12d49004b6b9c72bd725d39d4785011fe190f0b4da73bd4903f0ce3b639bbbf6e8e80d16931ff4bcf5993d58468e8fb19086e8cac36dbcd03009df8c59286b162af3bd7fcc0450c9aa81be5d10d312af6c66b1d604aebd3099c618202fcfe16ae7770b0c49ab5eadf74b754204a3bb6060e44eff37618b065f9832de4ca6ca971a7a1adc826d0f7c00181a5fb2ddf79ae00b4e10e")

func TestRetiredPrecompileRejectsCalls(t *testing.T) {
	testApp := testkeeper.EVMTestApp
	precompile, err := p256.NewPrecompile(testApp.GetPrecompileKeepers())
	require.NoError(t, err)
	method := precompile.ABI.Methods["verify"]
	args, err := method.Inputs.Pack(validSignature)
	require.NoError(t, err)
	input := append(method.ID, args...)

	ctx := testApp.GetContextForDeliverTx([]byte{})
	for name, readOnly := range map[string]bool{"call": false, "staticcall": true} {
		t.Run(name, func(t *testing.T) {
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
			require.Equal(t, p256.ErrP256PrecompileRetired.Error(), reason)
		})
	}
}
