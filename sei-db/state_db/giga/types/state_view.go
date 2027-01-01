package types

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// Address is an EVM account address.
type Address = common.Address

// Hash is a 256-bit value used for storage slots, balances, and code hashes.
type Hash = common.Hash

// EmptyCodeHash is keccak256 of the empty byte string, the code hash EVM semantics assign to an
// account that exists and holds no code.
var EmptyCodeHash = crypto.Keccak256Hash(nil)

// RawStateView is a read-only, point-in-time view of the state's stored key-values: each key with its
// module prefix, each value as the store holds it.
//
// Until Close, the view's underlying resources stay alive, even as later blocks are written. A view is
// thread safe with respect to updates to the store it came from, and with respect to other views.
// Close is the exception: it drops the view's reference, so a read racing it races the reclamation of
// the resource being read.
//
// There are no recoverable errors. Any error or panic from a view is fatal, and halting is the
// caller's responsibility: on the first one the caller must stop rather than proceed on state the view
// cannot vouch for.
//
// Every byte slice passed into or received from a view method must be treated as immutable: safe to
// read, never safe to modify in place.
type RawStateView interface {
	// GetBlockHeight returns the block height of this view.
	GetBlockHeight() int64

	// GetRaw returns the bytes the store holds under a physical key, and whether the key was found. The
	// bytes are the stored value as is, metadata included, and are not decoded.
	//
	// Some view implementations do not support this method and may panic.
	GetRaw(
		// The physical key: the module name, "/", then the key (including any key type prefixes).
		key []byte,
	) ([]byte, bool)

	// BatchGetRaw returns, for each found physical key, the bytes the store holds under it, keyed by
	// string(key). Keys that are not found are absent from the map. Values are as GetRaw() returns them.
	//
	// Some view implementations do not support this method and may panic.
	BatchGetRaw(
		// The physical keys to read, each in the form GetRaw() takes.
		keys [][]byte,
	) map[string][]byte

	// Close releases the view's underlying ref counting.
	// Caller is required to Close the view after using it.
	// Not closing the view properly could lead to memory leak.
	Close()
}

// StateView is a read-only, point-in-time view of the state as of one block, with the same lifetime, thread
// safety and error guarantees as RawStateView.
type StateView interface {
	// GetBlockHeight returns the block height of this view.
	GetBlockHeight() int64

	// Close releases the view. The owner must call it after all reads finish.
	Close()

	// AccountExists reports whether addr has an account in state,
	// including accounts that have self-destructed in the current block.
	// It must return true whenever GetBalance, GetNonce or GetCode returns a
	// non-zero value for addr.
	AccountExists(addr Address) bool

	// GetStorage returns the value stored at key in addr's storage.
	// Returns the zero Hash if the slot is unset.
	GetStorage(addr Address, key Hash) Hash

	// GetBalance returns addr's balance, as a 256-bit big-endian value.
	GetBalance(addr Address) Hash

	// GetNonce returns addr's account nonce. Returns 0 if unset / the
	// account does not exist.
	GetNonce(addr Address) uint64

	// GetCodeSize returns the length in bytes of addr's contract code.
	// Returns 0 for accounts with no code.
	GetCodeSize(addr Address) int

	// GetCodeHash returns the hash of addr's contract code.
	// Returns EmptyCodeHash for an account that exists with no code, and the zero
	// Hash for an account that does not exist or has been deleted.
	// Matches EXTCODEHASH / keeper.GetCodeHash.
	GetCodeHash(addr Address) Hash

	// GetCode returns addr's contract code. Returns nil/empty for
	// accounts with no code.
	GetCode(addr Address) []byte

	// ReadAccount returns addr's balance, nonce and code hash in one lookup, or false when
	// AccountExists would. CodeHash is EmptyCodeHash for an account with no code, matching GetCodeHash.
	ReadAccount(addr Address) (Account, bool)

	//////////////////////////////////////////////////////////////////////////////////////////////////////////////
	// Accessors for miscellaneous state that has no 1-1 mapping to a pure EVM implementation. Each describes the //
	// block at the view's height. At height 0, the empty state, each returns zero or empty.                      //
	//////////////////////////////////////////////////////////////////////////////////////////////////////////////

	// BaseFee returns the base fee the block ran at.
	BaseFee() *big.Int

	// GasUsed returns the gas the block used.
	GasUsed() uint64

	// GasLimit returns the block's gas limit.
	GasLimit() uint64

	// ScheduledBaseFees returns the base fees set for the blocks after this one, in height order, starting with
	// the next block.
	ScheduledBaseFees() []*big.Int
}

// Account is an account's balance, nonce and code hash, as returned by ReadAccount.
type Account struct {
	Balance  Hash
	Nonce    uint64
	CodeHash Hash
}
