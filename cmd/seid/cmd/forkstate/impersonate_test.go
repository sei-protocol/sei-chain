package forkstate

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
)

var (
	controller = common.HexToAddress("0xc0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0")
	whale      = common.HexToAddress("0x1111111111111111111111111111111111111111")
	target     = common.HexToAddress("0x2222222222222222222222222222222222222222")
)

func forwarderInput(t *testing.T, value int64, data []byte) []byte {
	t.Helper()
	arguments := make(abi.Arguments, 3)
	for i, name := range []string{"address", "uint256", "bytes"} {
		typ, err := abi.NewType(name, "", nil)
		require.NoError(t, err)
		arguments[i].Type = typ
	}
	packed, err := arguments.Pack(target, big.NewInt(value), data)
	require.NoError(t, err)
	return append(crypto.Keccak256([]byte("call(address,uint256,bytes)"))[:4], packed...)
}

func TestForwarder(t *testing.T) {
	// The target returns, or reverts with, its caller followed by the calldata.
	returns := common.FromHex("335f52365f602037366020015ff3")
	reverts := common.FromHex("335f52365f602037366020015ffd")
	data := []byte("some call data that is longer than one word")
	echoed := append(common.LeftPadBytes(whale[:], 32), data...)

	for name, tc := range map[string]struct {
		caller     common.Address
		input      []byte
		targetCode []byte
		wantOut    []byte
		wantErr    error
		wantPaid   uint64
	}{
		"controller calls as the account": {controller, forwarderInput(t, 5, data), returns, echoed, nil, 5},
		"revert data comes back":          {controller, forwarderInput(t, 5, data), reverts, echoed, vm.ErrExecutionReverted, 0},
		"others are ignored":              {target, forwarderInput(t, 5, data), returns, nil, nil, 0},
		"plain transfer is accepted":      {controller, nil, returns, nil, nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := &runtime.Config{Origin: tc.caller}
			// Execute with no code fills in the configuration's defaults and state.
			_, statedb, err := runtime.Execute(nil, nil, cfg)
			require.NoError(t, err)
			cfg.State = statedb
			statedb.CreateAccount(whale)
			statedb.SetCode(whale, forwarder(controller), tracing.CodeChangeUnspecified)
			statedb.AddBalance(whale, uint256.NewInt(100), tracing.BalanceChangeUnspecified)
			statedb.CreateAccount(target)
			statedb.SetCode(target, tc.targetCode, tracing.CodeChangeUnspecified)

			out, _, err := runtime.Call(whale, tc.input, cfg)
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.wantOut, out)
			require.Equal(t, tc.wantPaid, statedb.GetBalance(target).Uint64())
		})
	}
}

func TestForkImpersonatesAccounts(t *testing.T) {
	a := newSourceApp(t, 1)
	fork := func(address string) error {
		_, err := Fork(a, Options{
			ChainID: "fork-1", ValidatorKeys: testKeys(t, a, 1), GenesisTime: forkTime,
			Impersonations: []Impersonation{{Address: address, Controller: controller}},
		})
		return err
	}
	require.ErrorContains(t, fork(controller.Hex()), "its own controller")
	require.ErrorContains(t, fork(sdk.AccAddress(make([]byte, 32)).String()), "20-byte address")
	require.NoError(t, fork(holder.String()))

	ctx := readCtx(a)
	evmAddr, associated := a.EvmKeeper.GetEVMAddress(ctx, holder)
	require.True(t, associated)
	require.Equal(t, common.BytesToAddress(holder), evmAddr)
	require.Equal(t, forwarder(controller), a.EvmKeeper.GetCode(ctx, evmAddr))
}

func TestImpersonateRefusesContracts(t *testing.T) {
	a := newSourceApp(t, 1)
	ctx, _ := readCtx(a).CacheContext()
	a.EvmKeeper.SetCode(ctx, whale, []byte{0x5f})
	err := impersonate(ctx, a, Impersonation{Address: whale.Hex(), Controller: controller})
	require.ErrorContains(t, err, "is a contract")
}
