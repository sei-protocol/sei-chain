package evmonly

import (
	"errors"
	"fmt"
	"math"
	"math/big"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
)

var (
	errPrecompileNegativeAmount  = errors.New("custom precompile balance amount is negative")
	errPrecompileAmountOverflow  = errors.New("custom precompile balance amount exceeds uint256")
	errPrecompileBalanceOverflow = errors.New("custom precompile balance exceeds uint256")
	errPrecompileSstoreSentry    = errors.New("not enough gas for reentrancy sentry")
	errPrecompileInputTooLarge   = errors.New("custom precompile input is too large")
)

// maxPrecompileInput is the largest input a custom precompile accepts.
const maxPrecompileInput = 20 << 10

// registeredCustomPrecompile runs a native custom precompile against the
// calling EVM's StateDB, so every read and write it makes is tracked for OCC
// conflict detection and reverted along with the call.
type registeredCustomPrecompile struct {
	address  common.Address
	contract precompiles.Contract
}

var (
	_ vm.CustomPrecompiledContract     = registeredCustomPrecompile{}
	_ vm.DynamicGasPrecompiledContract = registeredCustomPrecompile{}
)

func (p registeredCustomPrecompile) RequiredGas(input []byte) uint64 {
	return p.contract.RequiredGas(input)
}

// Run runs the contract with unlimited gas for its storage reads.
func (p registeredCustomPrecompile) Run(
	evm *vm.EVM,
	sender common.Address,
	caller common.Address,
	input []byte,
	value *big.Int,
	readOnly bool,
	isFromDelegateCall bool,
	hooks *tracing.Hooks,
) ([]byte, error) {
	output, _, err := p.RunAndCalculateGas(evm, sender, caller, input, math.MaxUint64, value, hooks, readOnly, isFromDelegateCall)
	return output, err
}

// RunAndCalculateGas charges RequiredGas, then runs the contract against the
// calling EVM's StateDB, charging each storage read and write as an EIP-2929
// SLOAD or SSTORE and each log as a LOG opcode, from the remaining gas. Input
// over maxPrecompileInput fails the call before the contract runs, and a failed
// state access fails it over the contract's own result. Either uses all the gas.
func (p registeredCustomPrecompile) RunAndCalculateGas(
	evm *vm.EVM,
	sender common.Address,
	_ common.Address,
	input []byte,
	suppliedGas uint64,
	value *big.Int,
	hooks *tracing.Hooks,
	readOnly bool,
	isFromDelegateCall bool,
) ([]byte, uint64, error) {
	// ABI decoding can allocate far more than the gas charged per input byte.
	if len(input) > maxPrecompileInput {
		return nil, 0, errPrecompileInputTooLarge
	}
	gasCost := p.RequiredGas(input)
	if suppliedGas < gasCost {
		return nil, 0, vm.ErrOutOfGas
	}
	if hooks != nil && hooks.OnGasChange != nil {
		hooks.OnGasChange(suppliedGas, suppliedGas-gasCost, tracing.GasChangeCallPrecompiledContract)
	}
	block, err := precompileBlockContext(evm)
	if err != nil {
		return nil, 0, err
	}
	if !readOnly {
		materializeAccount(evm.StateDB, p.address)
	}
	start := suppliedGas - gasCost
	state := &precompileState{db: evm.StateDB, sstoreSetGas: evm.ChainConfig().SstoreSetGasEIP2200(), readOnly: readOnly, metered: true, gas: start}
	ctx := &precompiles.Context{
		Caller:        sender,
		Address:       p.address,
		ApparentValue: cloneOptionalBig(value),
		ReadOnly:      readOnly,
		DelegateCall:  isFromDelegateCall,
		GasRemaining:  start,
		Gas:           state,
		Block:         block,
		State:         state,
		Logs:          state,
	}
	output, err := p.contract.Run(ctx, input)
	if state.err != nil {
		state.gas = 0
	}
	if hooks != nil && hooks.OnGasChange != nil && state.gas != start {
		hooks.OnGasChange(start, state.gas, tracing.GasChangeCallPrecompiledContract)
	}
	if state.err != nil {
		return nil, 0, state.err
	}
	// The output is kept on error so vm.ErrExecutionReverted carries revert data.
	return output, state.gas, err
}

// materializeAccount gives an account with no nonce and no code a nonce of 1.
func materializeAccount(db vm.StateDB, addr common.Address) {
	// EIP-158 treats an account with no nonce, code or balance as absent, and
	// evm.Call recreates an absent account: an account-level write that makes
	// every call to the precompile conflict under OCC, and that discards the
	// storage the account already holds.
	if db.GetNonce(addr) == 0 && len(db.GetCode(addr)) == 0 {
		db.SetNonce(addr, 1, tracing.NonceChangeUnspecified)
	}
}

func precompileBlockContext(evm *vm.EVM) (precompiles.BlockContext, error) {
	chainID, err := abevm.ChainIDFromBig(evm.ChainConfig().ChainID)
	if err != nil {
		return precompiles.BlockContext{}, err
	}
	timestamp, err := abevm.EvmTimestampFromUnixNano(evm.Context.SeiTimeNano)
	if err != nil {
		return precompiles.BlockContext{}, err
	}
	var baseFee uint256.Int
	if fee := evm.Context.BaseFee; fee != nil {
		if baseFee.SetFromBig(fee) || fee.Sign() < 0 {
			return precompiles.BlockContext{}, fmt.Errorf("invalid EVM base fee: %s", fee)
		}
	}
	block := precompiles.BlockContext{
		Number:      abevm.EvmHeight(evm.Context.BlockNumber.Uint64()),
		Timestamp:   timestamp,
		ChainID:     chainID,
		BaseFee:     baseFee,
		BlobBaseFee: cloneOptionalBig(evm.Context.BlobBaseFee),
		Coinbase:    evm.Context.Coinbase,
		GasLimit:    evm.Context.GasLimit,
	}
	if evm.Context.Random != nil {
		block.PrevRandao = *evm.Context.Random
	}
	return block, nil
}

// precompileState exposes the calling EVM's StateDB to a custom precompile, so
// every read and write it makes is tracked for OCC and reverted with the call.
// A write attempted under a static call is dropped and fails the call. When
// metered, storage reads and writes and logs are paid from gas and fail the
// call once it runs out; otherwise their cost is added to spent.
type precompileState struct {
	db vm.StateDB
	// sstoreSetGas is the gas a write charges to set a storage slot from zero to non-zero, the chain
	// config's SstoreSetGasEIP2200.
	sstoreSetGas uint64
	readOnly     bool
	metered      bool
	gas          uint64
	spent        uint64
	err          error
}

var (
	_ precompiles.State    = (*precompileState)(nil)
	_ precompiles.LogSink  = (*precompileState)(nil)
	_ precompiles.GasMeter = (*precompileState)(nil)
)

func (s *precompileState) GetBalance(addr common.Address) *big.Int {
	return s.db.GetBalance(addr).ToBig()
}

func (s *precompileState) AddBalance(addr common.Address, amount *big.Int) {
	value, ok := s.writableAmount(amount)
	if !ok {
		return
	}
	if _, overflow := new(uint256.Int).AddOverflow(s.db.GetBalance(addr), value); overflow {
		s.fail(errPrecompileBalanceOverflow)
		return
	}
	s.db.AddBalance(addr, value, tracing.BalanceChangeUnspecified)
}

func (s *precompileState) SubBalance(addr common.Address, amount *big.Int) error {
	value, ok := s.writableAmount(amount)
	if !ok {
		return s.err
	}
	if s.db.GetBalance(addr).Lt(value) {
		s.fail(errInsufficientPrecompileBalance)
		return errInsufficientPrecompileBalance
	}
	s.db.SubBalance(addr, value, tracing.BalanceChangeUnspecified)
	return nil
}

func (s *precompileState) GetNonce(addr common.Address) uint64 {
	return s.db.GetNonce(addr)
}

func (s *precompileState) SetNonce(addr common.Address, nonce uint64) {
	if !s.writable() {
		return
	}
	s.db.SetNonce(addr, nonce, tracing.NonceChangeUnspecified)
}

func (s *precompileState) GetCode(addr common.Address) []byte {
	return s.db.GetCode(addr)
}

func (s *precompileState) GetState(addr common.Address, key common.Hash) common.Hash {
	if !s.chargeSload(addr, key) {
		return common.Hash{}
	}
	return s.db.GetState(addr, key)
}

func (s *precompileState) SetState(addr common.Address, key common.Hash, value common.Hash) {
	if !s.writable() || !s.chargeSstore(addr, key, value) {
		return
	}
	// Storage is kept only by an account the EVM treats as existing.
	materializeAccount(s.db, addr)
	s.db.SetState(addr, key, value)
}

func (s *precompileState) Failed() bool {
	return s.err != nil
}

func (s *precompileState) Snapshot() int {
	return s.db.Snapshot()
}

func (s *precompileState) RevertToSnapshot(id int) {
	s.db.RevertToSnapshot(id)
}

// UseGas pays gas as a storage access does, failing the call when it cannot.
func (s *precompileState) UseGas(gas uint64) bool {
	return s.err == nil && s.charge(gas)
}

func (s *precompileState) AddLog(log *ethtypes.Log) {
	if !s.writable() || !s.charge(logGas(log)) {
		return
	}
	s.db.AddLog(log)
}

var errInsufficientPrecompileBalance = errors.New("custom precompile balance is insufficient")

// writable reports whether a write may proceed, recording the failure when it may not.
func (s *precompileState) writable() bool {
	if s.readOnly {
		s.fail(vm.ErrWriteProtection)
		return false
	}
	return s.err == nil
}

func (s *precompileState) writableAmount(amount *big.Int) (*uint256.Int, bool) {
	if !s.writable() {
		return nil, false
	}
	if amount == nil {
		return uint256.NewInt(0), true
	}
	if amount.Sign() < 0 {
		s.fail(errPrecompileNegativeAmount)
		return nil, false
	}
	value, overflow := uint256.FromBig(amount)
	if overflow {
		s.fail(errPrecompileAmountOverflow)
		return nil, false
	}
	return value, true
}

// chargeSload charges an EIP-2929 SLOAD of key and warms it.
func (s *precompileState) chargeSload(addr common.Address, key common.Hash) bool {
	if s.err != nil {
		return false
	}
	cost := params.WarmStorageReadCostEIP2929
	if _, warm := s.db.SlotInAccessList(addr, key); !warm {
		cost = params.ColdSloadCostEIP2929
	}
	if !s.charge(cost) {
		return false
	}
	s.db.AddSlotToAccessList(addr, key)
	return true
}

// chargeSstore charges writing value to key as the EVM's SSTORE does under
// EIP-2929 and EIP-3529, warming key. Refunds are recorded only when metered.
func (s *precompileState) chargeSstore(addr common.Address, key, value common.Hash) bool {
	if s.metered && s.gas <= params.SstoreSentryGasEIP2200 {
		s.fail(errPrecompileSstoreSentry)
		return false
	}
	var cost uint64
	if _, warm := s.db.SlotInAccessList(addr, key); !warm {
		cost = params.ColdSloadCostEIP2929
	}
	current, original := s.db.GetStateAndCommittedState(addr, key)
	var refund, unrefund uint64
	switch {
	case current == value:
		cost += params.WarmStorageReadCostEIP2929
	case original == current && original == (common.Hash{}):
		cost += s.sstoreSetGas
	case original == current:
		if value == (common.Hash{}) {
			refund = params.SstoreClearsScheduleRefundEIP3529
		}
		cost += params.SstoreResetGasEIP2200 - params.ColdSloadCostEIP2929
	default:
		cost += params.WarmStorageReadCostEIP2929
		if original != (common.Hash{}) {
			if current == (common.Hash{}) {
				unrefund = params.SstoreClearsScheduleRefundEIP3529
			} else if value == (common.Hash{}) {
				refund = params.SstoreClearsScheduleRefundEIP3529
			}
		}
		if original == value {
			if original == (common.Hash{}) {
				refund += s.sstoreSetGas - params.WarmStorageReadCostEIP2929
			} else {
				refund += params.SstoreResetGasEIP2200 - params.ColdSloadCostEIP2929 - params.WarmStorageReadCostEIP2929
			}
		}
	}
	if !s.charge(cost) {
		return false
	}
	s.db.AddSlotToAccessList(addr, key)
	if s.metered {
		s.db.SubRefund(unrefund)
		s.db.AddRefund(refund)
	}
	return true
}

// logGas is what the EVM's LOG opcodes charge to emit log.
func logGas(log *ethtypes.Log) uint64 {
	return params.LogGas + params.LogTopicGas*uint64(len(log.Topics)) + params.LogDataGas*uint64(len(log.Data))
}

// charge pays cost from gas, recording vm.ErrOutOfGas when the gas left does
// not cover it. Unmetered, it adds cost to spent.
func (s *precompileState) charge(cost uint64) bool {
	if !s.metered {
		s.spent += cost
		return true
	}
	if s.gas < cost {
		s.fail(vm.ErrOutOfGas)
		return false
	}
	s.gas -= cost
	return true
}

func (s *precompileState) fail(err error) {
	if s.err == nil {
		s.err = err
	}
}
