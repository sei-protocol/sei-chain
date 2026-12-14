package pointerview

import (
	"embed"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	pcommon "github.com/sei-protocol/sei-chain/precompiles/common"
	"github.com/sei-protocol/sei-chain/precompiles/utils"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/x/evm/types"
)

const (
	GetNativePointer = "getNativePointer"
	GetCW20Pointer   = "getCW20Pointer"
	GetCW721Pointer  = "getCW721Pointer"
	GetCW1155Pointer = "getCW1155Pointer"
)

const PointerViewAddress = "0x000000000000000000000000000000000000100A"

var cwPointerRetiredRevertData = mustEncodeRevertReason(types.ErrCWPointerRetired.Error())

// Embed abi json file to the executable binary. Needed when importing as dependency.
//
//go:embed abi.json
var f embed.FS

type PrecompileExecutor struct {
	evmKeeper utils.EVMKeeper

	GetNativePointerID []byte
}

// NewPrecompile returns the pointer view precompile at 0x…100A. Its ABI keeps getCW20Pointer,
// getCW721Pointer and getCW1155Pointer, and every call to them reverts.
func NewPrecompile(keepers utils.Keepers) (*pcommon.DynamicGasPrecompile, error) {
	newAbi := pcommon.MustGetABI(f, "abi.json")

	p := &PrecompileExecutor{
		evmKeeper:          keepers.EVMK(),
		GetNativePointerID: newAbi.Methods[GetNativePointer].ID,
	}

	return pcommon.NewDynamicGasPrecompile(newAbi, p, common.HexToAddress(PointerViewAddress), "pointerview"), nil
}

func (p PrecompileExecutor) EVMKeeper() utils.EVMKeeper {
	return p.evmKeeper
}

func (p PrecompileExecutor) Execute(ctx sdk.Context, method *abi.Method, caller common.Address, callingContract common.Address, args []interface{}, value *big.Int, readOnly bool, evm *vm.EVM, suppliedGas uint64, hooks *tracing.Hooks) (ret []byte, remainingGas uint64, err error) {
	if err = pcommon.ValidateNonPayable(value); err != nil {
		return nil, 0, err
	}
	// The pointer lookups below read state, so they self-meter against the call's
	// gas meter (like the other dynamic precompiles); no flat work charge is
	// needed. remainingGas reflects what those reads consumed.
	switch method.Name {
	case GetNativePointer:
		ret, err = p.GetNative(ctx, method, args)
	case GetCW20Pointer, GetCW721Pointer, GetCW1155Pointer:
		return cwPointerRetiredRevertData, pcommon.GetRemainingGas(ctx, p.evmKeeper), types.ErrCWPointerRetired
	default:
		err = fmt.Errorf("unknown method %s", method.Name)
	}
	if err != nil {
		return nil, 0, err
	}
	return ret, pcommon.GetRemainingGas(ctx, p.evmKeeper), nil
}

func (p PrecompileExecutor) GetNative(ctx sdk.Context, method *abi.Method, args []interface{}) (ret []byte, err error) {
	if err := pcommon.ValidateArgsLength(args, 1); err != nil {
		return nil, err
	}
	token := args[0].(string)
	existingAddr, existingVersion, exists := p.evmKeeper.GetERC20NativePointer(ctx, token)
	return method.Outputs.Pack(existingAddr, existingVersion, exists)
}

func mustEncodeRevertReason(reason string) []byte {
	stringType, err := abi.NewType("string", "", nil)
	if err != nil {
		panic(err)
	}
	reasonData, err := abi.Arguments{{Type: stringType}}.Pack(reason)
	if err != nil {
		panic(err)
	}
	return append(crypto.Keccak256([]byte("Error(string)"))[:4], reasonData...)
}
