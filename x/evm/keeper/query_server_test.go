package keeper_test

import (
	"errors"
	"testing"
	"time"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	testkeeper "github.com/sei-protocol/sei-chain/testutil/keeper"
	"github.com/sei-protocol/sei-chain/x/evm/artifacts/native"
	"github.com/sei-protocol/sei-chain/x/evm/keeper"
	"github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

func TestQueryPointer(t *testing.T) {
	k := &testkeeper.EVMTestApp.EvmKeeper
	ctx := testkeeper.EVMTestApp.GetContextForDeliverTx([]byte{}).WithBlockTime(time.Now())
	seiAddr1, evmAddr1 := testkeeper.MockAddressPair()
	_, evmAddr8 := testkeeper.MockAddressPair()
	goCtx := sdk.WrapSDKContext(ctx)
	k.SetERC20NativePointer(ctx, seiAddr1.String(), evmAddr1)
	q := keeper.Querier{k}
	res, err := q.Pointer(goCtx, &types.QueryPointerRequest{PointerType: types.PointerType_NATIVE, Pointee: seiAddr1.String()})
	require.Nil(t, err)
	require.Equal(t, types.QueryPointerResponse{Pointer: evmAddr1.Hex(), Version: uint32(native.CurrentVersion), Exists: true}, *res)
	_, err = q.Pointer(goCtx, &types.QueryPointerRequest{PointerType: types.PointerType_NATIVE})
	require.NotNil(t, err)
	res, err = q.Pointer(goCtx, &types.QueryPointerRequest{PointerType: types.PointerType_NATIVE, Pointee: evmAddr8.Hex()})
	require.Nil(t, err)
	require.Equal(t, types.QueryPointerResponse{Exists: false}, *res)
}

func TestQueryPointee(t *testing.T) {
	k, ctx := testkeeper.MockEVMKeeper(t)
	_, pointerAddr1 := testkeeper.MockAddressPair()
	goCtx := sdk.WrapSDKContext(ctx)

	k.SetERC20NativePointer(ctx, "ufoo", pointerAddr1)

	q := keeper.Querier{k}

	// Test for Native Pointee
	res, err := q.Pointee(goCtx, &types.QueryPointeeRequest{PointerType: types.PointerType_NATIVE, Pointer: pointerAddr1.Hex()})
	require.Nil(t, err)
	require.Equal(t, types.QueryPointeeResponse{Pointee: "ufoo", Version: uint32(native.CurrentVersion), Exists: true}, *res)

	// Test for not registered Native Pointee
	res, err = q.Pointee(goCtx, &types.QueryPointeeRequest{PointerType: types.PointerType_NATIVE, Pointer: "0x1234567890123456789012345678901234567890"})
	require.Nil(t, err)
	require.Equal(t, types.QueryPointeeResponse{Pointee: "", Version: 0, Exists: false}, *res)

	_, err = q.Pointee(goCtx, &types.QueryPointeeRequest{PointerType: types.PointerType_NATIVE})
	require.NotNil(t, err)

	// Test cases for invalid inputs
	testCases := []struct {
		name        string
		req         *types.QueryPointeeRequest
		expectedRes *types.QueryPointeeResponse
		expectedErr error
	}{
		{
			name:        "Invalid pointer type",
			req:         &types.QueryPointeeRequest{PointerType: 999, Pointer: pointerAddr1.Hex()},
			expectedRes: nil,
			expectedErr: errors.ErrUnsupported,
		},
		{
			name:        "Empty pointer",
			req:         &types.QueryPointeeRequest{PointerType: types.PointerType_NATIVE, Pointer: ""},
			expectedRes: nil,
			expectedErr: keeper.ErrMustSpecifyPointer,
		},
		{
			name:        "Invalid hex address for EVM-based pointer types",
			req:         &types.QueryPointeeRequest{PointerType: types.PointerType_NATIVE, Pointer: "not-a-hex-address"},
			expectedRes: &types.QueryPointeeResponse{Pointee: "", Version: 0, Exists: false},
			expectedErr: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := q.Pointee(goCtx, tc.req)
			if tc.expectedErr != nil {
				require.ErrorIs(t, err, tc.expectedErr)
				require.Nil(t, res)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.expectedRes, res)
			}
		})
	}
}

func TestQueryCWPointerRetired(t *testing.T) {
	k, ctx := testkeeper.MockEVMKeeper(t)
	goCtx := sdk.WrapSDKContext(ctx)
	q := keeper.Querier{k}
	seiAddress, evmAddress := testkeeper.MockAddressPair()
	for _, pointerType := range []types.PointerType{
		types.PointerType_CW20, types.PointerType_CW721, types.PointerType_CW1155,
		types.PointerType_ERC20, types.PointerType_ERC721, types.PointerType_ERC1155,
	} {
		t.Run(pointerType.String(), func(t *testing.T) {
			_, err := q.Pointer(goCtx, &types.QueryPointerRequest{PointerType: pointerType, Pointee: seiAddress.String()})
			require.ErrorIs(t, err, types.ErrCWPointerRetired)
			_, err = q.Pointee(goCtx, &types.QueryPointeeRequest{PointerType: pointerType, Pointer: evmAddress.Hex()})
			require.ErrorIs(t, err, types.ErrCWPointerRetired)
			_, err = q.PointerVersion(goCtx, &types.QueryPointerVersionRequest{PointerType: pointerType})
			require.ErrorIs(t, err, types.ErrCWPointerRetired)
		})
	}
}
