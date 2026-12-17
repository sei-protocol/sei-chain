package precompiles

import (
	"errors"
	"math/big"

	"github.com/holiman/uint256"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var ErrCustomPrecompilesOpen = errors.New("evm-only custom precompiles are not implemented")

// Registry resolves native custom precompiles for the EVM-only path.
type Registry interface {
	Get(common.Address) (Contract, bool)
	Addresses() []common.Address
	// BeginBlockers returns the addresses whose contracts run BeginBlock, in
	// the order they run.
	BeginBlockers() []common.Address
	// EndBlockers returns the addresses whose contracts run EndBlock, in the
	// order they run.
	EndBlockers() []common.Address
}

// Contract is the sdk.Context-free custom precompile interface. Run may be
// called concurrently and must be deterministic: it reads and writes chain
// state only through the Context's State and Logs, reads block data only from
// its Block, and keeps no mutable state of its own. It reads and writes nothing
// off-chain; compiled-in constants are allowed, but changing one changes the
// app hash. RequiredGas is the flat cost of a call; storage reads and writes
// and logs are charged on top of it.
type Contract interface {
	RequiredGas(input []byte) uint64
	Run(*Context, []byte) ([]byte, error)
}

// ErrDegraded marks an end blocker failure over stored data that does not add
// up, such as a proposal failed in place; the executor logs it as an error.
var ErrDegraded = errors.New("stored data does not add up")

// BeginBlocker is a Contract that also runs once at the start of every block,
// before the block's transactions, under the same rules as EndBlock. Its writes
// land in the block's changeset and the block's transactions see them.
type BeginBlocker interface {
	BeginBlock(BlockContext, State) (failures []error, err error)
}

// EndBlocker is a Contract that also runs once at the end of every block, after
// the block's transactions, under the same rules as Run. Its writes land in the
// block's changeset and its storage access is not charged gas. A returned err
// fails the block, as does a failed state access; returned failures do not, and
// the executor logs them.
type EndBlocker interface {
	EndBlock(BlockContext, State) (failures []error, err error)
}

// Context is the only execution context custom precompiles should receive in
// the EVM-only path. It deliberately excludes sdk.Context and Cosmos keepers.
type Context struct {
	Caller        common.Address
	Address       common.Address
	ApparentValue *big.Int
	ReadOnly      bool
	DelegateCall  bool
	// GasRemaining is the call's gas after RequiredGas, as Run begins. Storage
	// reads and writes and logs draw on it.
	GasRemaining uint64
	// Gas charges the call, from the same gas, for work its storage accesses and
	// logs do not pay for.
	Gas   GasMeter
	Block BlockContext
	State State
	Logs  LogSink
}

// GasMeter charges a call for work beyond its storage accesses and logs.
type GasMeter interface {
	// UseGas pays gas from what the call has left and reports whether it could.
	// When it cannot, the call fails out of gas.
	UseGas(gas uint64) bool
}

// BlockContext is the block data custom precompiles may read.
type BlockContext struct {
	Number      abevm.EvmHeight
	Timestamp   abevm.EvmTimestamp // block time in Unix nanoseconds
	ChainID     abevm.ChainID
	BaseFee     uint256.Int
	BlobBaseFee *big.Int
	Coinbase    common.Address
	PrevRandao  common.Hash
	GasLimit    uint64
	// Replay is set when the block runs only to rebuild its state, as for a
	// trace, rather than to execute it.
	Replay bool
	// Epoch is the consensus epoch this block is in, when the app knows it.
	// Only BeginBlock and EndBlock are given it.
	Epoch utils.Option[uint64]
	// ClosingEpoch is the consensus epoch this block is the last block of, if
	// it is one.
	ClosingEpoch utils.Option[uint64]
	// GasUsed is the gas the block's transactions used. Only EndBlock is given
	// it.
	GasUsed uint64
}

// State is the precompile-facing state API. Implementations must make these
// reads and writes visible to the executor's conflict tracking.
type State interface {
	GetBalance(common.Address) *big.Int
	AddBalance(common.Address, *big.Int)
	SubBalance(common.Address, *big.Int) error
	GetNonce(common.Address) uint64
	SetNonce(common.Address, uint64)
	GetCode(common.Address) []byte
	GetState(common.Address, common.Hash) common.Hash
	SetState(common.Address, common.Hash, common.Hash)
	// Failed reports whether a state access has failed, as when the call runs
	// out of gas. Storage reads after a failure return zero and cost nothing.
	Failed() bool
	// Snapshot returns an id for the state as it is now.
	Snapshot() int
	// RevertToSnapshot undoes every write since Snapshot returned id.
	RevertToSnapshot(id int)
}

// LogSink lets custom precompiles emit Ethereum logs without Cosmos events.
type LogSink interface {
	AddLog(*ethtypes.Log)
}
