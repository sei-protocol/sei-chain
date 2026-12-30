// Package stateview serves Giga's read API from a RawStateView, decoding the key-values the state stores hold.
package stateview

import (
	"fmt"
	"math/big"
	"sync"

	"github.com/sei-protocol/sei-chain/sei-db/common/keys"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/blockinfo"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/ktype"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/vtype"
)

var _ gigatypes.StateView = (*stateView)(nil)

// stateView decodes the key-values of the RawStateView it embeds. Closing it closes that view.
type stateView struct {
	gigatypes.RawStateView
}

// New returns a StateView that decodes the key-values raw holds. Closing it closes raw.
func New(raw gigatypes.RawStateView) gigatypes.StateView {
	return &stateView{RawStateView: raw}
}

// Empty returns a view with no stored keys at height.
func Empty(height int64) gigatypes.StateView {
	return New(emptyView(height))
}

type emptyView int64

func (v emptyView) GetBlockHeight() int64 { return int64(v) }

func (emptyView) GetRaw([]byte) ([]byte, bool) { return nil, false }

func (emptyView) BatchGetRaw([][]byte) map[string][]byte { return map[string][]byte{} }

func (emptyView) Close() {}

// AccountExists reports whether addr has an account in this block.
func (v *stateView) AccountExists(addr gigatypes.Address) bool {
	_, ok := v.storedAccount(addr)
	return ok
}

// GetNonce returns addr's account nonce, or 0 when the account does not exist.
func (v *stateView) GetNonce(addr gigatypes.Address) uint64 {
	account, ok := v.storedAccount(addr)
	if !ok {
		return 0
	}
	return account.Nonce()
}

// GetBalance returns addr's balance as a 256-bit big-endian value, or the zero value when addr holds
// no balance.
func (v *stateView) GetBalance(addr gigatypes.Address) gigatypes.Hash {
	account, ok := v.storedAccount(addr)
	if !ok {
		return gigatypes.Hash{}
	}
	return gigatypes.Hash(account.Balance())
}

// GetCodeHash returns the hash of addr's contract code, gigatypes.EmptyCodeHash when the account exists
// and holds no code, or the zero hash when it does not exist.
func (v *stateView) GetCodeHash(addr gigatypes.Address) gigatypes.Hash {
	account, ok := v.storedAccount(addr)
	if !ok {
		return gigatypes.Hash{}
	}
	codeHash := gigatypes.Hash(account.CodeHash())
	if codeHash == (gigatypes.Hash{}) {
		// A stored account with a zero code hash exists and has no code.
		return gigatypes.EmptyCodeHash
	}
	return codeHash
}

// ReadAccount returns addr's balance, nonce and code hash from one read of the stored account.
func (v *stateView) ReadAccount(addr gigatypes.Address) (gigatypes.Account, bool) {
	account, ok := v.storedAccount(addr)
	if !ok {
		return gigatypes.Account{}, false
	}
	codeHash := gigatypes.Hash(account.CodeHash())
	if codeHash == (gigatypes.Hash{}) {
		// A stored account with a zero code hash exists and has no code.
		codeHash = gigatypes.EmptyCodeHash
	}
	return gigatypes.Account{
		Balance:  gigatypes.Hash(account.Balance()),
		Nonce:    account.Nonce(),
		CodeHash: codeHash,
	}, true
}

// GetStorage returns the value at key in addr's storage, or the zero hash when the slot is unset.
func (v *stateView) GetStorage(addr gigatypes.Address, key gigatypes.Hash) gigatypes.Hash {
	raw, found := v.readEVM(keys.EVMKeyStorage, addr[:], key[:])
	if !found {
		return gigatypes.Hash{}
	}
	storage, err := vtype.ParseStorageRow(raw)
	if err != nil {
		panic(fmt.Sprintf("stateview: parse storage %x/%x at height %d: %v", addr, key, v.GetBlockHeight(), err))
	}
	if storage.IsDelete() {
		return gigatypes.Hash{}
	}
	return gigatypes.Hash(storage.Value())
}

// GetCode returns addr's contract code, or nil when it has none. The slice aliases the stored value
// and is valid until the view is closed.
func (v *stateView) GetCode(addr gigatypes.Address) []byte {
	code := v.codeData(addr[:])
	if code == nil {
		return nil
	}
	return code.GetBytecode()
}

// GetCodeSize returns the length of addr's contract code in bytes, or 0 when it has none.
func (v *stateView) GetCodeSize(addr gigatypes.Address) int {
	return len(v.GetCode(addr))
}

// BaseFee returns the base fee the block at the view's height ran at, or zero at height 0.
func (v *stateView) BaseFee() *big.Int {
	if v.GetBlockHeight() == 0 {
		return new(big.Int)
	}
	baseFee, err := blockinfo.DeserializeBaseFee(v.blockInfoValue(blockinfo.BaseFeeKey))
	if err != nil {
		panic(fmt.Sprintf("stateview: parse the base fee at height %d: %v", v.GetBlockHeight(), err))
	}
	return baseFee
}

// GasUsed returns the gas the block at the view's height used, or zero at height 0.
func (v *stateView) GasUsed() uint64 {
	if v.GetBlockHeight() == 0 {
		return 0
	}
	gasUsed, err := blockinfo.DeserializeGas(v.blockInfoValue(blockinfo.GasUsedKey))
	if err != nil {
		panic(fmt.Sprintf("stateview: parse the gas used at height %d: %v", v.GetBlockHeight(), err))
	}
	return gasUsed
}

// GasLimit returns the gas limit of the block at the view's height, or zero at height 0.
func (v *stateView) GasLimit() uint64 {
	if v.GetBlockHeight() == 0 {
		return 0
	}
	gasLimit, err := blockinfo.DeserializeGas(v.blockInfoValue(blockinfo.GasLimitKey))
	if err != nil {
		panic(fmt.Sprintf("stateview: parse the gas limit at height %d: %v", v.GetBlockHeight(), err))
	}
	return gasLimit
}

// ScheduledBaseFees returns the base fees set for the blocks after the view's height, starting with the next
// block, or none at height 0.
func (v *stateView) ScheduledBaseFees() []*big.Int {
	if v.GetBlockHeight() == 0 {
		return nil
	}
	baseFees, err := blockinfo.DeserializeScheduledBaseFees(v.blockInfoValue(blockinfo.ScheduledBaseFeesKey))
	if err != nil {
		panic(fmt.Sprintf("stateview: parse the scheduled base fees at height %d: %v", v.GetBlockHeight(), err))
	}
	return baseFees
}

// blockInfoValue returns the value stored under a block info key. Every block above 0 writes each one, so a
// missing key panics.
func (v *stateView) blockInfoValue(key []byte) []byte {
	value, found := v.miscValue(blockinfo.BlockInfoModule, key)
	if !found {
		panic(fmt.Sprintf("stateview: block info key %q is missing at height %d", key, v.GetBlockHeight()))
	}
	return value
}

// physKeyBufLen holds the longest EVM physical key: "evm/" + kind byte + address + slot.
const physKeyBufLen = len(keys.EVMStoreKey) + 2 + ktype.AddressLen + ktype.SlotLen

// physKeyBufs holds scratch buffers for building physical keys that live only for one read.
var physKeyBufs = sync.Pool{New: func() any { return new([physKeyBufLen]byte) }}

// storedAccount returns addr's stored account, or false when no account exists in this block. It aliases
// the stored value and is valid until the view is closed.
func (v *stateView) storedAccount(addr gigatypes.Address) (vtype.AccountRow, bool) {
	raw, found := v.readEVM(ktype.EVMKeyAccount, addr[:])
	if !found {
		return vtype.AccountRow{}, false
	}
	account, err := vtype.ParseAccountRow(raw)
	if err != nil {
		panic(fmt.Sprintf("stateview: parse account %x at height %d: %v", addr, v.GetBlockHeight(), err))
	}
	if account.IsDelete() {
		return vtype.AccountRow{}, false
	}
	return account, true
}

// codeData returns the code for the 20-byte address in keyBytes, or nil when it has none.
func (v *stateView) codeData(keyBytes []byte) *vtype.CodeData {
	raw, found := v.readEVM(keys.EVMKeyCode, keyBytes)
	code, err := decode(raw, found, vtype.DeserializeCodeData)
	if err != nil {
		panic(fmt.Sprintf("stateview: parse code for %x at height %d: %v", keyBytes, v.GetBlockHeight(), err))
	}
	if code == nil || code.IsDelete() {
		return nil
	}
	return code
}

// miscValue returns the value stored under keyBytes in the named module, and whether it was found.
func (v *stateView) miscValue(module string, keyBytes []byte) ([]byte, bool) {
	raw, found := v.GetRaw(ktype.BuildPhysicalKey(module, keyBytes))
	misc, err := decode(raw, found, vtype.DeserializeMiscData)
	if err != nil {
		panic(fmt.Sprintf("stateview: parse misc %s/%x at height %d: %v", module, keyBytes, v.GetBlockHeight(), err))
	}
	if misc == nil || misc.IsDelete() {
		return nil, false
	}
	value := misc.GetValue()
	return value, value != nil
}

// readEVM returns the bytes stored under the EVM physical key for kind and key parts.
func (v *stateView) readEVM(kind keys.EVMKeyKind, keyParts ...[]byte) ([]byte, bool) {
	buf := physKeyBufs.Get().(*[physKeyBufLen]byte)
	physKey := ktype.WritePhysicalEVMKeyToBuffer(buf[:], kind, keyParts[0])
	for _, keyPart := range keyParts[1:] {
		physKey = append(physKey, keyPart...)
	}
	value, found := v.GetRaw(physKey)
	// Not deferred: after a GetRaw panic, a read worker may still hold physKey, so buf must not be reused.
	physKeyBufs.Put(buf)
	return value, found
}

// decode parses raw with parse when found, and returns the zero value when not.
func decode[T vtype.VType](raw []byte, found bool, parse func([]byte) (T, error)) (T, error) {
	var zero T
	if !found {
		return zero, nil
	}
	return parse(raw)
}
