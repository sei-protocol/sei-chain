package evmonly

import (
	"math/big"
	"runtime"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
)

// Config captures the sei-v3 executor knobs needed by the EVM-only path.
type Config struct {
	DisableNonceCheck    bool
	DisableGasPriceCheck bool
	MinGasPrice          *big.Int
	// ChainConfig is the EVM chain config; nil means DefaultChainConfig(). Production
	// wiring should set it explicitly.
	ChainConfig       *params.ChainConfig
	CustomPrecompiles precompiles.Registry
	OCCWorkers        int
	// EarlySpeculationWorkers, when positive, lets SpeculateEarly run up to this many transactions at
	// once ahead of their block's execution. 0 leaves early speculation off. A typical value is
	// ParseWorkers. It needs a state store and OCC.
	EarlySpeculationWorkers int
	// ParseWorkers controls parallel transaction decoding and sender recovery.
	// Values <= 0 default to GOMAXPROCS.
	ParseWorkers int
	// BlockResultPoolSize enables a bounded reusable output pool. Callers that
	// enable it must call BlockResult.Release when they are done with returned
	// results. Result sinks receive a retained result and must release it after
	// they finish async persistence. Pool exhaustion allocates an unpooled result
	// instead of blocking block execution.
	BlockResultPoolSize int
	// RejectUnappliableTxs records a transaction that fails ApplyMessage's
	// pre-checks (spent nonce, insufficient funds, block gas exhausted) as a
	// failed receipt with zero gas and no state change, instead of failing the
	// block. Off by default, which keeps geth's rule that such a block is invalid.
	// Unlike DisableNonceCheck, the transaction does not run.
	RejectUnappliableTxs bool
}

func DefaultConfig() Config {
	return Config{
		MinGasPrice:  big.NewInt(1_000_000_000),
		ParseWorkers: runtime.GOMAXPROCS(0),
	}
}

func (c Config) WithDefaults() Config {
	defaults := DefaultConfig()
	if c.MinGasPrice == nil {
		c.MinGasPrice = new(big.Int).Set(defaults.MinGasPrice)
	}
	if c.ParseWorkers <= 0 {
		c.ParseWorkers = defaults.ParseWorkers
	}
	return c
}

// FeeCollectorAddress is the coinbase EVM-only blocks pay their fees to. It is v2's EVM coinbase, the
// EVM address of the fee_collector module account: a CREATE address of the ecrecover precompile, so
// no key controls it and no contract can be deployed to it.
var FeeCollectorAddress = crypto.CreateAddress(common.BytesToAddress([]byte{1}), 42)

// SstoreSetGas is the gas an SSTORE charges to write a storage slot from zero to non-zero.
const SstoreSetGas uint64 = 72_000

// DefaultChainConfig returns params.AllDevChainProtocolChanges through Osaka plus Sei's Amsterdam subset,
// with the base fee paid to the coinbase and SstoreSetGas charged for a new storage slot.
func DefaultChainConfig() *params.ChainConfig {
	cfg := *params.AllDevChainProtocolChanges
	cfg.BPO1Time = nil
	cfg.BPO2Time = nil
	cfg.BPO3Time = nil
	cfg.BPO4Time = nil
	cfg.BPO5Time = nil
	cfg.AmsterdamTime = nil
	cfg.SeiAmsterdamTime = cfg.OsakaTime
	cfg.BogotaTime = nil
	cfg.UBTTime = nil
	applySeiRules(&cfg)
	return &cfg
}

// applySeiRules sets the rules every EVM-only chain config runs with: the base fee is paid to the
// coinbase, and a new storage slot costs SstoreSetGas unless cfg sets its own price.
func applySeiRules(cfg *params.ChainConfig) {
	cfg.SeiCoinbaseReceivesBaseFee = true
	if cfg.SeiSstoreSetGasEIP2200 == nil {
		cfg.SeiSstoreSetGasEIP2200 = new(SstoreSetGas)
	}
}
