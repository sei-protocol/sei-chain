// Package v2migration holds what the precompiles' converters from V2 records to
// storage writes share.
package v2migration

import (
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/dec"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
)

// baseDenom is the only denom a migrated amount may be in.
const baseDenom = "usei"

var (
	// ErrInvalidRecord reports a V2 record that has no EVM-only equivalent.
	ErrInvalidRecord = errors.New("invalid V2 record")

	weiPerUsei = big.NewInt(1_000_000_000_000)
)

// Write is one storage slot a V2 record becomes.
type Write struct {
	Address common.Address
	Slot    common.Hash
	Value   common.Hash
}

// AddressResolver returns the EVM address of a Sei account. It fails for an
// account that has none, such as a CosmWasm contract.
type AddressResolver func(sdk.AccAddress) (common.Address, error)

// Account resolves a bech32 account address.
func (r AddressResolver) Account(bech32 string) (common.Address, error) {
	addr, err := sdk.AccAddressFromBech32(bech32)
	if err != nil {
		return common.Address{}, fmt.Errorf("%w: account %q: %w", ErrInvalidRecord, bech32, err)
	}
	return r(addr)
}

// Operator resolves a bech32 validator operator address.
func (r AddressResolver) Operator(bech32 string) (common.Address, error) {
	addr, err := sdk.ValAddressFromBech32(bech32)
	if err != nil {
		return common.Address{}, fmt.Errorf("%w: operator %q: %w", ErrInvalidRecord, bech32, err)
	}
	return r(sdk.AccAddress(addr))
}

type slotKey struct {
	address common.Address
	slot    common.Hash
}

// Recorder is a precompiles.State over empty storage that records the slots
// written to it. It supports storage only.
type Recorder struct {
	precompiles.State
	values  map[slotKey]common.Hash
	written map[slotKey]bool
	order   []slotKey
}

// NewRecorder returns a Recorder with nothing stored.
func NewRecorder() *Recorder {
	return &Recorder{values: map[slotKey]common.Hash{}, written: map[slotKey]bool{}}
}

func (r *Recorder) GetState(a common.Address, slot common.Hash) common.Hash {
	return r.values[slotKey{a, slot}]
}

func (r *Recorder) SetState(a common.Address, slot, value common.Hash) {
	k := slotKey{a, slot}
	r.values[k] = value
	if !r.written[k] {
		r.written[k] = true
		r.order = append(r.order, k)
	}
}

func (r *Recorder) Failed() bool { return false }

// Baseline makes everything stored so far state that existed beforehand, which
// Writes leaves out unless it is written again.
func (r *Recorder) Baseline() {
	r.written, r.order = map[slotKey]bool{}, nil
}

// Writes returns the non-zero slots written, in the order each was first
// written.
func (r *Recorder) Writes() []Write {
	out := make([]Write, 0, len(r.order))
	for _, k := range r.order {
		if v := r.values[k]; v != (common.Hash{}) {
			out = append(out, Write{Address: k.address, Slot: k.slot, Value: v})
		}
	}
	return out
}

// Wei converts a usei amount to wei.
func Wei(usei sdk.Int) (*big.Int, error) {
	v, err := nonNegative(usei.BigInt())
	if err != nil {
		return nil, err
	}
	return v.Mul(v, weiPerUsei), nil
}

// Shares converts delegation shares, issued per usei, to 1e18-scaled shares
// issued per wei.
func Shares(shares sdk.Dec) (*big.Int, error) {
	v, err := Fraction(shares)
	if err != nil {
		return nil, err
	}
	return v.Mul(v, weiPerUsei), nil
}

// DecWei converts a decimal usei amount to wei, truncated.
func DecWei(usei sdk.Dec) (*big.Int, error) {
	v, err := Shares(usei)
	if err != nil {
		return nil, err
	}
	return dec.Truncate(v), nil
}

// CoinsWei converts decimal coins, all usei, to wei, truncated.
func CoinsWei(coins sdk.DecCoins) (*big.Int, error) {
	amount, err := baseAmount(coins)
	if err != nil {
		return nil, err
	}
	return DecWei(amount)
}

// Ratio converts rewards per token, all usei, to a 1e18-scaled ratio.
func Ratio(coins sdk.DecCoins) (*big.Int, error) {
	// Rewards and tokens both scale from usei to wei, so their ratio is unchanged.
	amount, err := baseAmount(coins)
	if err != nil {
		return nil, err
	}
	return Fraction(amount)
}

// Fraction converts a decimal to its 1e18-scaled integer.
func Fraction(d sdk.Dec) (*big.Int, error) {
	return nonNegative(d.BigInt())
}

// Nanos converts a time to Unix nanoseconds.
func Nanos(t time.Time) (uint64, error) {
	// UnixNano is undefined outside the years an int64 of nanoseconds spans.
	if ns := t.UnixNano(); ns >= 0 && time.Unix(0, ns).Equal(t) {
		return uint64(ns), nil //nolint:gosec // checked non-negative
	}
	return 0, fmt.Errorf("%w: time %s", ErrInvalidRecord, t)
}

// Height converts a block height.
func Height(h int64) (uint64, error) {
	if h < 0 {
		return 0, fmt.Errorf("%w: height %d", ErrInvalidRecord, h)
	}
	return uint64(h), nil
}

// baseAmount returns the usei in coins, failing when they hold another denom.
func baseAmount(coins sdk.DecCoins) (sdk.Dec, error) {
	amount := sdk.ZeroDec()
	for _, c := range coins {
		if c.Denom != baseDenom {
			return sdk.Dec{}, fmt.Errorf("%w: amount in %q", ErrInvalidRecord, c.Denom)
		}
		amount = amount.Add(c.Amount)
	}
	return amount, nil
}

func nonNegative(v *big.Int) (*big.Int, error) {
	if v == nil || v.Sign() < 0 {
		return nil, fmt.Errorf("%w: amount %v", ErrInvalidRecord, v)
	}
	return v, nil
}
