package types

import (
	"errors"
	"fmt"
	"strings"
	"time"

	yaml "gopkg.in/yaml.v2"

	"github.com/sei-protocol/sei-chain/sei-cosmos/codec"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	paramtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/params/types"
)

// Staking params default values
const (
	// DefaultUnbondingTime reflects three weeks in seconds as the default
	// unbonding time.
	// TODO: Justify our choice of default here.
	DefaultUnbondingTime time.Duration = time.Hour * 24 * 7 * 3

	// Default maximum number of bonded validators
	DefaultMaxValidators uint32 = 35

	// Default maximum entries in a UBD/RED pair
	DefaultMaxEntries uint32 = 7

	// DefaultHistorical entries is 10000. Apps that don't use IBC can ignore this
	// value by not adding the staking module to the application module manager's
	// SetOrderBeginBlockers.
	DefaultHistoricalEntries uint32 = 10000

	// DefaultMinKeyTransitionNotice is the least key transition notice when
	// genesis sets none.
	DefaultMinKeyTransitionNotice = 24 * time.Hour

	minDefaultKeyTransitionNotice = 7 * 24 * time.Hour
	maxDefaultKeyTransitionNotice = 22 * 24 * time.Hour
)

var (
	// DefaultMinCommissionRate is set to 0%
	DefaultMinCommissionRate = sdk.NewDecWithPrec(5, 2)
)

var (
	KeyUnbondingTime                      = []byte("UnbondingTime")
	KeyMaxValidators                      = []byte("MaxValidators")
	KeyKeyTransitionNotice                = []byte("KeyTransitionNotice")
	KeyMaxEntries                         = []byte("MaxEntries")
	KeyMaxVotingPower                     = []byte("MaxVotingPower")
	KeyMaxVotingPowerEnforcementThreshold = []byte("MaxVotingPowerEnforcementThreshold")
	KeyBondDenom                          = []byte("BondDenom")
	KeyHistoricalEntries                  = []byte("HistoricalEntries")
	KeyPowerReduction                     = []byte("PowerReduction")
	KeyMinCommissionRate                  = []byte("MinCommissionRate")
)

var _ paramtypes.ParamSet = (*Params)(nil)

// ParamTable for staking module
func ParamKeyTable() paramtypes.KeyTable {
	return paramtypes.NewKeyTable().RegisterParamSet(&Params{})
}

// NewParams creates a new Params instance
func NewParams(
	unbondingTime time.Duration,
	maxValidators, maxEntries, historicalEntries uint32,
	bondDenom string,
	minCommissionRate sdk.Dec,
	maxVotingPowerRatio sdk.Dec,
	maxVotingPowerEnforcementThreshold sdk.Int,
) Params {
	return Params{
		UnbondingTime:                      unbondingTime,
		MaxValidators:                      maxValidators,
		MaxEntries:                         maxEntries,
		HistoricalEntries:                  historicalEntries,
		BondDenom:                          bondDenom,
		MinCommissionRate:                  minCommissionRate,
		MaxVotingPowerRatio:                maxVotingPowerRatio,
		MaxVotingPowerEnforcementThreshold: maxVotingPowerEnforcementThreshold,
	}
}

// Implements params.ParamSet
func (p *Params) ParamSetPairs() paramtypes.ParamSetPairs {
	return paramtypes.ParamSetPairs{
		paramtypes.NewParamSetPair(KeyUnbondingTime, &p.UnbondingTime, validateUnbondingTime),
		paramtypes.NewParamSetPair(KeyMaxValidators, &p.MaxValidators, validateMaxValidators),
		paramtypes.NewParamSetPair(KeyMaxEntries, &p.MaxEntries, validateMaxEntries),
		paramtypes.NewParamSetPair(KeyMaxVotingPower, &p.MaxVotingPowerRatio, validateMaxVotingPowerRatio),
		paramtypes.NewParamSetPair(KeyMaxVotingPowerEnforcementThreshold, &p.MaxVotingPowerEnforcementThreshold, validateMaxVotingPowerEnforcementThreshold),
		paramtypes.NewParamSetPair(KeyHistoricalEntries, &p.HistoricalEntries, validateHistoricalEntries),
		paramtypes.NewParamSetPair(KeyBondDenom, &p.BondDenom, validateBondDenom),
		paramtypes.NewParamSetPair(KeyMinCommissionRate, &p.MinCommissionRate, validateMinCommissionRate),
		paramtypes.NewParamSetPair(KeyKeyTransitionNotice, &p.KeyTransitionNotice, validateKeyTransitionNotice),
	}
}

// DefaultParams returns a default set of parameters.
func DefaultParams() Params {
	return NewParams(
		DefaultUnbondingTime,
		DefaultMaxValidators,
		DefaultMaxEntries,
		DefaultHistoricalEntries,
		sdk.DefaultBondDenom,
		DefaultMinCommissionRate,
		sdk.MustNewDecFromStr(sdk.DefaultMaxVotingPowerRatio),
		sdk.NewIntFromUint64(sdk.DefaultMaxVotingPowerEnforcementThreshold),
	)
}

// String returns a human readable string representation of the parameters.
func (p Params) String() string {
	out, _ := yaml.Marshal(p)
	return string(out)
}

// unmarshal the current staking params value from store key or panic
func MustUnmarshalParams(cdc *codec.LegacyAmino, value []byte) Params {
	params, err := UnmarshalParams(cdc, value)
	if err != nil {
		panic(err)
	}

	return params
}

// unmarshal the current staking params value from store key
func UnmarshalParams(cdc *codec.LegacyAmino, value []byte) (params Params, err error) {
	err = cdc.Unmarshal(value, &params)
	if err != nil {
		return
	}

	return
}

// validate a set of params
func (p Params) Validate() error {
	if err := validateUnbondingTime(p.UnbondingTime); err != nil {
		return err
	}

	if err := validateMaxValidators(p.MaxValidators); err != nil {
		return err
	}

	if err := validateMaxEntries(p.MaxEntries); err != nil {
		return err
	}

	if err := validateBondDenom(p.BondDenom); err != nil {
		return err
	}

	if err := validateMinCommissionRate(p.MinCommissionRate); err != nil {
		return err
	}

	if err := validateMaxVotingPowerEnforcementThreshold(p.MaxVotingPowerEnforcementThreshold); err != nil {
		return err
	}

	if err := validateMaxVotingPowerRatio(p.MaxVotingPowerRatio); err != nil {
		return err
	}

	if err := validateKeyTransitionNotice(p.KeyTransitionNotice); err != nil {
		return err
	}

	return nil
}

func validateUnbondingTime(i interface{}) error {
	v, ok := i.(time.Duration)
	if !ok {
		return fmt.Errorf("invalid parameter type: %T", i)
	}

	if v <= 0 {
		return fmt.Errorf("unbonding time must be positive: %d", v)
	}

	return nil
}

func validateMaxValidators(i interface{}) error {
	v, ok := i.(uint32)
	if !ok {
		return fmt.Errorf("invalid parameter type: %T", i)
	}

	if v == 0 {
		return fmt.Errorf("max validators must be positive: %d", v)
	}

	return nil
}

func validateMaxEntries(i interface{}) error {
	v, ok := i.(uint32)
	if !ok {
		return fmt.Errorf("invalid parameter type: %T", i)
	}

	if v == 0 {
		return fmt.Errorf("max entries must be positive: %d", v)
	}

	return nil
}

func validateMaxVotingPowerEnforcementThreshold(i interface{}) error {
	v, ok := i.(sdk.Int)
	if !ok {
		return fmt.Errorf("invalid parameter type: %T", i)
	}

	if v.IsNil() {
		return fmt.Errorf("max voting power must be not nil")
	}

	if v.IsNegative() {
		return fmt.Errorf("max voting power must be positive: %s", v)
	}

	return nil
}

func validateMaxVotingPowerRatio(i interface{}) error {
	v, ok := i.(sdk.Dec)
	if !ok {
		return fmt.Errorf("invalid parameter type: %T", i)
	}

	if v.IsNil() {
		return fmt.Errorf("max voting power must be not nil")
	}
	if !v.IsPositive() {
		return fmt.Errorf("max voting power must be positive: %s", v)
	}
	if v.GT(sdk.OneDec()) {
		return fmt.Errorf("max voting power must be smaller than 1: %s", v)
	}

	return nil
}

func validateHistoricalEntries(i interface{}) error {
	_, ok := i.(uint32)
	if !ok {
		return fmt.Errorf("invalid parameter type: %T", i)
	}

	return nil
}

func validateBondDenom(i interface{}) error {
	v, ok := i.(string)
	if !ok {
		return fmt.Errorf("invalid parameter type: %T", i)
	}

	if strings.TrimSpace(v) == "" {
		return errors.New("bond denom cannot be blank")
	}

	if err := sdk.ValidateDenom(v); err != nil {
		return err
	}

	return nil
}

func ValidatePowerReduction(i interface{}) error {
	v, ok := i.(sdk.Int)
	if !ok {
		return fmt.Errorf("invalid parameter type: %T", i)
	}

	if v.LT(sdk.NewInt(1)) {
		return fmt.Errorf("power reduction cannot be lower than 1")
	}

	return nil
}

func validateMinCommissionRate(i interface{}) error {
	v, ok := i.(sdk.Dec)
	if !ok {
		return fmt.Errorf("invalid parameter type: %T", i)
	}

	if v.IsNegative() {
		return fmt.Errorf("minimum commission rate cannot be negative: %s", v)
	}
	if v.GT(sdk.OneDec()) {
		return fmt.Errorf("minimum commission rate cannot be greater than 100%%: %s", v)
	}
	return nil
}

func validateKeyTransitionNotice(i interface{}) error {
	v, ok := i.(time.Duration)
	if !ok {
		return fmt.Errorf("invalid parameter type: %T", i)
	}
	if v < 0 {
		return fmt.Errorf("negative key transition notice %s", v)
	}
	return nil
}

// MinKeyTransitionNotice returns min when it is nonzero, and otherwise
// DefaultMinKeyTransitionNotice.
func MinKeyTransitionNotice(min time.Duration) time.Duration {
	if min != 0 {
		return min
	}
	return DefaultMinKeyTransitionNotice
}

// KeyTransitionNotice returns notice when it is nonzero, and otherwise twice
// unbondingTime, bounded to between 7 and 22 days.
func KeyTransitionNotice(notice, unbondingTime time.Duration) time.Duration {
	if notice != 0 {
		return notice
	}
	return min(maxDefaultKeyTransitionNotice, max(2*unbondingTime, minDefaultKeyTransitionNotice))
}
