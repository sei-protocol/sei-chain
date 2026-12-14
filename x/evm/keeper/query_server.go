package keeper

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	sdkerrors "github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
	"github.com/sei-protocol/sei-chain/x/evm/artifacts/native"
	"github.com/sei-protocol/sei-chain/x/evm/types"
)

var _ types.QueryServer = Querier{}

var ErrMustSpecifyPointer = errors.New("must specify a pointer")
var ErrMustSpecifyPointee = errors.New("must specify a pointee")

// Querier defines a wrapper around the x/mint keeper providing gRPC method
// handlers.
type Querier struct {
	*Keeper
}

func NewQuerier(k *Keeper) Querier {
	return Querier{Keeper: k}
}

func (q Querier) SeiAddressByEVMAddress(c context.Context, req *types.QuerySeiAddressByEVMAddressRequest) (*types.QuerySeiAddressByEVMAddressResponse, error) {
	ctx := sdk.UnwrapSDKContext(c)
	if req.EvmAddress == "" {
		return nil, sdkerrors.ErrInvalidRequest
	}
	evmAddr := common.HexToAddress(req.EvmAddress)
	addr, found := q.GetSeiAddress(ctx, evmAddr)
	if !found {
		return &types.QuerySeiAddressByEVMAddressResponse{Associated: false}, nil
	}

	return &types.QuerySeiAddressByEVMAddressResponse{SeiAddress: addr.String(), Associated: true}, nil
}

func (q Querier) EVMAddressBySeiAddress(c context.Context, req *types.QueryEVMAddressBySeiAddressRequest) (*types.QueryEVMAddressBySeiAddressResponse, error) {
	ctx := sdk.UnwrapSDKContext(c)
	if req.SeiAddress == "" {
		return nil, sdkerrors.ErrInvalidRequest
	}
	seiAddr, err := sdk.AccAddressFromBech32(req.SeiAddress)
	if err != nil {
		return nil, err
	}
	addr, found := q.GetEVMAddress(ctx, seiAddr)
	if !found {
		return &types.QueryEVMAddressBySeiAddressResponse{Associated: false}, nil
	}

	return &types.QueryEVMAddressBySeiAddressResponse{EvmAddress: addr.Hex(), Associated: true}, nil
}

func (q Querier) StaticCall(c context.Context, req *types.QueryStaticCallRequest) (*types.QueryStaticCallResponse, error) {
	ctx := sdk.UnwrapSDKContext(c)
	if req.To == "" {
		return nil, errors.New("cannot use static call to create contracts")
	}
	if ctx.GasMeter().Limit() == 0 {
		ctx = ctx.WithGasMeter(sdk.NewGasMeterWithMultiplier(ctx, q.QueryConfig.GasLimit))
	}
	to := common.HexToAddress(req.To)
	res, err := q.StaticCallEVM(ctx, q.Keeper.AccountKeeper().GetModuleAddress(types.ModuleName), &to, req.Data)
	if err != nil {
		return nil, err
	}
	return &types.QueryStaticCallResponse{Data: res}, nil
}

func (q Querier) Pointer(c context.Context, req *types.QueryPointerRequest) (*types.QueryPointerResponse, error) {
	if req.Pointee == "" {
		return nil, ErrMustSpecifyPointee
	}
	ctx := sdk.UnwrapSDKContext(c)
	switch req.PointerType {
	case types.PointerType_NATIVE:
		p, v, e := q.GetERC20NativePointer(ctx, req.Pointee)
		if !e {
			return &types.QueryPointerResponse{Exists: e}, nil
		}
		return &types.QueryPointerResponse{
			Pointer: p.Hex(),
			Version: uint32(v),
			Exists:  e,
		}, nil
	case types.PointerType_CW20, types.PointerType_CW721, types.PointerType_CW1155,
		types.PointerType_ERC20, types.PointerType_ERC721, types.PointerType_ERC1155:
		return nil, types.ErrCWPointerRetired
	default:
		return nil, errors.ErrUnsupported
	}
}

func (q Querier) PointerVersion(_ context.Context, req *types.QueryPointerVersionRequest) (*types.QueryPointerVersionResponse, error) {
	switch req.PointerType {
	case types.PointerType_NATIVE:
		return &types.QueryPointerVersionResponse{
			Version: uint32(native.CurrentVersion),
		}, nil
	case types.PointerType_CW20, types.PointerType_CW721, types.PointerType_CW1155,
		types.PointerType_ERC20, types.PointerType_ERC721, types.PointerType_ERC1155:
		return nil, types.ErrCWPointerRetired
	default:
		return nil, errors.ErrUnsupported
	}
}

func (q Querier) Pointee(c context.Context, req *types.QueryPointeeRequest) (*types.QueryPointeeResponse, error) {
	if req.Pointer == "" {
		return nil, ErrMustSpecifyPointer
	}
	ctx := sdk.UnwrapSDKContext(c)
	switch req.PointerType {
	case types.PointerType_NATIVE:
		p, v, e := q.GetNativePointee(ctx, req.Pointer)
		if !e {
			return &types.QueryPointeeResponse{Exists: e}, nil
		}
		return &types.QueryPointeeResponse{
			Pointee: p,
			Version: uint32(v),
			Exists:  e,
		}, nil
	case types.PointerType_CW20, types.PointerType_CW721, types.PointerType_CW1155,
		types.PointerType_ERC20, types.PointerType_ERC721, types.PointerType_ERC1155:
		return nil, types.ErrCWPointerRetired
	default:
		return nil, errors.ErrUnsupported
	}
}
