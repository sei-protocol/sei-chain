package p256

import (
	"embed"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"

	pcommon "github.com/sei-protocol/sei-chain/precompiles/common"
	"github.com/sei-protocol/sei-chain/precompiles/utils"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
)

const P256VerifyAddress = "0x0000000000000000000000000000000000001011"

var ErrP256PrecompileRetired = errors.New("p256 precompile is retired; use the EIP-7951 P256VERIFY precompile at 0x0000000000000000000000000000000000000100")

var p256RetiredRevertData = mustEncodeRevertReason(ErrP256PrecompileRetired.Error())

//go:embed abi.json
var f embed.FS

type retiredExecutor struct {
	evmKeeper utils.EVMKeeper
}

// NewPrecompile returns the retired precompile at 0x…1011. It keeps the verify ABI,
// and every call to it reverts.
func NewPrecompile(keepers utils.Keepers) (*pcommon.DynamicGasPrecompile, error) {
	newABI := pcommon.MustGetABI(f, "abi.json")
	executor := &retiredExecutor{evmKeeper: keepers.EVMK()}
	return pcommon.NewDynamicGasPrecompile(newABI, executor, common.HexToAddress(P256VerifyAddress), "p256Verify"), nil
}

func (e retiredExecutor) Execute(
	ctx sdk.Context,
	_ *abi.Method,
	_ common.Address,
	_ common.Address,
	_ []interface{},
	value *big.Int,
	_ bool,
	_ *vm.EVM,
	_ uint64,
	_ *tracing.Hooks,
) ([]byte, uint64, error) {
	if err := pcommon.ValidateNonPayable(value); err != nil {
		return nil, 0, err
	}
	return p256RetiredRevertData, pcommon.GetRemainingGas(ctx, e.evmKeeper), ErrP256PrecompileRetired
}

func (e retiredExecutor) EVMKeeper() utils.EVMKeeper {
	return e.evmKeeper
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
