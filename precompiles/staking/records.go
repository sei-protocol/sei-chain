package staking

import (
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/ed25519"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	stakingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
	"github.com/sei-protocol/sei-chain/x/evm/state"
)

// Description is a validator's description, as a ValidatorRecord holds it.
type Description struct {
	Moniker         string
	Identity        string
	Website         string
	SecurityContact string
	Details         string
}

// ValidatorRecord is a validator as the methods naming validators by their
// operators' EVM addresses return it, in the EVM-only staking precompile's
// shape: amounts in wei, shares and rates 1e18-scaled, and times in Unix
// nanoseconds.
type ValidatorRecord struct {
	Operator                common.Address
	ConsensusPubkey         [32]byte
	Jailed                  bool
	Status                  uint8
	Tokens                  *big.Int
	DelegatorShares         *big.Int
	Description             Description
	UnbondingHeight         uint64
	UnbondingTime           uint64
	CommissionRate          *big.Int
	CommissionMaxRate       *big.Int
	CommissionMaxChangeRate *big.Int
	CommissionUpdateTime    uint64
	MinSelfDelegation       *big.Int
}

// DelegationRecord is a delegation in the EVM-only staking precompile's shape.
// Balance is the tokens its shares are worth, truncated to whole wei.
type DelegationRecord struct {
	Delegator common.Address
	Validator common.Address
	Shares    *big.Int
	Balance   *big.Int
}

// UnbondingDelegationEntryRecord is an unbonding entry in the EVM-only staking
// precompile's shape.
type UnbondingDelegationEntryRecord struct {
	CreationHeight uint64
	CompletionTime uint64
	InitialBalance *big.Int
	Balance        *big.Int
}

// UnbondingDelegationRecord is a delegator's unbonding entries from one
// validator in the EVM-only staking precompile's shape, oldest first.
type UnbondingDelegationRecord struct {
	Delegator common.Address
	Validator common.Address
	Entries   []UnbondingDelegationEntryRecord
}

// validatorRecord returns val, whose operator's EVM address is operator, as a
// ValidatorRecord. It fails when val's consensus key is not ed25519.
func validatorRecord(operator common.Address, val stakingtypes.Validator) (ValidatorRecord, error) {
	consensusPubkey, err := ed25519Key(val)
	if err != nil {
		return ValidatorRecord{}, err
	}
	return ValidatorRecord{
		Operator:        operator,
		ConsensusPubkey: consensusPubkey,
		Jailed:          val.Jailed,
		Status:          uint8(val.Status), //nolint:gosec // a bond status is at most 3
		Tokens:          weiFromUsei(val.Tokens),
		DelegatorShares: weiShares(val.DelegatorShares),
		Description: Description{
			Moniker:         val.Description.Moniker,
			Identity:        val.Description.Identity,
			Website:         val.Description.Website,
			SecurityContact: val.Description.SecurityContact,
			Details:         val.Description.Details,
		},
		UnbondingHeight:         uint64(val.UnbondingHeight), //nolint:gosec // heights are never negative
		UnbondingTime:           unixNano(val.UnbondingTime),
		CommissionRate:          val.Commission.Rate.BigInt(),
		CommissionMaxRate:       val.Commission.MaxRate.BigInt(),
		CommissionMaxChangeRate: val.Commission.MaxChangeRate.BigInt(),
		CommissionUpdateTime:    unixNano(val.Commission.UpdateTime),
		MinSelfDelegation:       weiFromUsei(val.MinSelfDelegation),
	}, nil
}

// delegationRecord returns delegator's delegation of shares to val, whose
// operator's EVM address is operator, as a DelegationRecord.
func delegationRecord(delegator, operator common.Address, shares sdk.Dec, val stakingtypes.Validator) DelegationRecord {
	return DelegationRecord{
		Delegator: delegator,
		Validator: operator,
		Shares:    weiShares(shares),
		Balance:   val.TokensFromShares(shares).MulInt(state.SdkUseiToSweiMultiplier).TruncateInt().BigInt(),
	}
}

// unbondingDelegationRecord returns ubd, delegator's unbonding entries from the
// validator whose operator's EVM address is operator, as an
// UnbondingDelegationRecord.
func unbondingDelegationRecord(delegator, operator common.Address, ubd stakingtypes.UnbondingDelegation) UnbondingDelegationRecord {
	entries := make([]UnbondingDelegationEntryRecord, len(ubd.Entries))
	for i, entry := range ubd.Entries {
		entries[i] = UnbondingDelegationEntryRecord{
			CreationHeight: uint64(entry.CreationHeight), //nolint:gosec // heights are never negative
			CompletionTime: unixNano(entry.CompletionTime),
			InitialBalance: weiFromUsei(entry.InitialBalance),
			Balance:        weiFromUsei(entry.Balance),
		}
	}
	return UnbondingDelegationRecord{Delegator: delegator, Validator: operator, Entries: entries}
}

// weiFromUsei returns amount, given in usei, in wei.
func weiFromUsei(amount sdk.Int) *big.Int {
	return new(big.Int).Mul(amount.BigInt(), state.UseiToSweiMultiplier)
}

// weiShares returns shares issued against usei as the 1e18-scaled shares the
// EVM-only staking precompile issues against the same tokens in wei.
func weiShares(shares sdk.Dec) *big.Int {
	return new(big.Int).Mul(shares.BigInt(), state.UseiToSweiMultiplier)
}

// ed25519Key returns val's ed25519 consensus key.
func ed25519Key(val stakingtypes.Validator) ([32]byte, error) {
	var key [32]byte
	pubKey, err := val.ConsPubKey()
	if err != nil {
		return key, err
	}
	edKey, ok := pubKey.(*ed25519.PubKey)
	if !ok || len(edKey.Key) != len(key) {
		return key, fmt.Errorf("validator %s has a %s consensus key, not ed25519", val.OperatorAddress, pubKey.Type())
	}
	copy(key[:], edKey.Key)
	return key, nil
}

// unixNano returns t in Unix nanoseconds, or zero when t is before the Unix
// epoch.
func unixNano(t time.Time) uint64 {
	if t.Before(time.Unix(0, 0)) {
		return 0
	}
	return uint64(t.UnixNano()) //nolint:gosec // not before the Unix epoch
}
