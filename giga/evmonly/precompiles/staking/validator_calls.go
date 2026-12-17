package staking

import (
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/dec"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

// The longest description fields x/staking allows, in bytes.
const (
	maxMonikerLength         = 70
	maxIdentityLength        = 3000
	maxWebsiteLength         = 140
	maxSecurityContactLength = 140
	maxDetailsLength         = 280
)

// doNotModify, as a field of editValidator's description, keeps that field.
const doNotModify = "[do-not-modify]"

// commissionUpdatePeriod is how long a validator's commission rate stands, in
// nanoseconds, before it may change again.
const commissionUpdatePeriod = uint64(24 * time.Hour)

// keepCommissionRate, as editValidator's commission rate, keeps the rate.
var keepCommissionRate = abi.MaxUint256

var (
	errCreateValidatorDisabled       = errors.New("validator creation is disabled")
	errValidatorExists               = errors.New("validator already exists for this operator")
	errPubkeyExists                  = errors.New("validator already exists for this consensus key")
	errNoOperator                    = errors.New("no operator")
	errNoConsensusKey                = errors.New("no consensus key")
	errMinSelfDelegationNotPositive  = errors.New("minimum self-delegation must be positive")
	errSelfDelegationBelowMinimum    = errors.New("self-delegation below its minimum")
	errSelfDelegationPowerless       = errors.New("self-delegation worth no consensus power")
	errMinSelfDelegationDecreased    = errors.New("minimum self delegation cannot be decrease")
	errEmptyDescription              = errors.New("empty description")
	errDescriptionTooLong            = errors.New("description field too long")
	errCommissionHuge                = errors.New("commission cannot be more than 100%")
	errCommissionGTMaxRate           = errors.New("commission cannot be more than the max rate")
	errCommissionChangeRateGTMaxRate = errors.New("commission change rate cannot be more than the max rate")
	errCommissionUpdateTime          = errors.New("commission cannot be changed more than once in 24h")
	errCommissionGTMaxChangeRate     = errors.New("commission cannot be changed more than max change rate")
	errCommissionChangePending       = errors.New("a commission rate change is already pending")
)

// commission is StakingStorage.Commission: 1e18-scaled rates and the time the
// rate was last set.
type commission struct {
	rate, maxRate, maxChangeRate *big.Int
	updateTime                   abevm.EvmTimestamp
}

// createValidatorArgs are a createValidator call's operator, value and
// arguments.
type createValidatorArgs struct {
	operator       common.Address
	selfDelegation *big.Int
	pubkey         common.Hash
	description    Description
	commission     commission
	minSelf        *big.Int
}

// createValidatorArgsOf returns the createValidator call ctx makes with args.
func createValidatorArgsOf(ctx *precompiles.Context, args []interface{}) createValidatorArgs {
	return createValidatorArgs{
		operator:       ctx.Caller,
		selfDelegation: ctx.ApparentValue,
		pubkey:         common.Hash(args[0].([32]byte)),
		description:    descriptionArg(args[1]),
		commission: commission{
			rate:          args[2].(*big.Int),
			maxRate:       args[3].(*big.Int),
			maxChangeRate: args[4].(*big.Int),
			updateTime:    ctx.Block.Timestamp,
		},
		minSelf: args[5].(*big.Int),
	}
}

// check requires a validator checkNewValidator accepts, a minimum
// self-delegation of whole usei, a description checkDescription accepts and
// commission rates checkCommissionRates accepts.
func (a createValidatorArgs) check() error {
	if err := checkNewValidator(a.operator, a.pubkey, a.selfDelegation, a.minSelf); err != nil {
		return err
	}
	if err := checkAmount(a.minSelf); err != nil {
		return fmt.Errorf("minSelfDelegation: %w", err)
	}
	if err := checkDescription(a.description); err != nil {
		return err
	}
	return checkCommissionRates(a.commission)
}

// createValidatorCall creates the caller's validator and stages its
// self-delegation of the call's value, as delegateCall stages a delegation.
func (p Precompile) createValidatorCall(ctx *precompiles.Context, s store, method *abi.Method, args []interface{}) ([]byte, error) {
	// Creation stays off until a validator created here can take part in
	// consensus. It joins the committee two epochs later, but nodes dial only
	// the members their static autobahn config lists, so nobody dials it and
	// its weight never votes. Once such weight passes a third of a committee no
	// quorum forms again, and it cannot be unbonded out, since a committee
	// changes only through blocks the chain executes. Any funded account could
	// cause that, so governance turns creation on only once committee members
	// can be found without that config.
	//
	// The param is read as it stands, not from the copy staking adopts at an
	// epoch's end, so that turning creation off takes effect at once. The gate
	// only refuses calls, so a change mid-epoch leaves what is already staged,
	// and the epoch's projection, as they were.
	if !chainparams.CreateValidatorEnabled(s.State) {
		return nil, errCreateValidatorDisabled
	}
	a := createValidatorArgsOf(ctx, args)
	v, err := p.createValidator(ctx.Block, s, a.operator, a.pubkey, a.minSelf, a.description, a.commission)
	if err != nil {
		return nil, err
	}
	amount := new(big.Int).Set(a.selfDelegation)
	epoch, err := stageDelegation(ctx, s, a.operator, &v, amount)
	if err != nil {
		return nil, err
	}
	if err := emit(ctx, ValidatorCreatedEvent, []common.Hash{addressTopic(a.operator)}, a.pubkey, a.description.Moniker, amount, epoch); err != nil {
		return nil, err
	}
	return method.Outputs.Pack(true)
}

// createValidator creates op's validator, unbonded, holding no stake and not
// ranked, with consensus key pubkey, minimum self-delegation minSelf,
// description d and commission c, as x/staking's CreateValidator does before it
// delegates, and returns it. It fails when op or pubkey already has a
// validator.
func (p Precompile) createValidator(
	block precompiles.BlockContext, s store, op common.Address, pubkey common.Hash, minSelf *big.Int, d Description, c commission,
) (validator, error) {
	if _, ok := s.validator(op); ok {
		return validator{}, fmt.Errorf("%w: %s", errValidatorExists, op)
	}
	if s.validatorByPubkey(pubkey) != (common.Address{}) {
		return validator{}, fmt.Errorf("%w: %s", errPubkeyExists, pubkey)
	}

	v := validator{
		consensusPubkey:   pubkey,
		status:            statusUnbonded,
		tokens:            new(big.Int),
		delegatorShares:   new(big.Int),
		minSelfDelegation: minSelf,
	}
	s.setValidator(op, v)
	if err := s.setDescription(op, d); err != nil {
		return validator{}, err
	}
	s.setCommission(op, c)
	s.validatorSet().Add(solstorage.AddressKey(op))
	s.setValidatorByPubkey(pubkey, op)
	return v, p.hooks().AfterValidatorCreated(block, s.State, op)
}

// editValidatorArgs are an editValidator call's arguments.
type editValidatorArgs struct {
	description Description
	rate        *big.Int
	minSelf     *big.Int
}

// editValidatorArgsOf returns the editValidator call args make.
func editValidatorArgsOf(args []interface{}) editValidatorArgs {
	return editValidatorArgs{description: descriptionArg(args[0]), rate: args[1].(*big.Int), minSelf: args[2].(*big.Int)}
}

// check requires a description checkDescription accepts, a commission rate of
// at most one unless it keeps the rate, and a minimum self-delegation of whole
// usei unless it is zero.
func (a editValidatorArgs) check() error {
	if err := checkDescription(a.description); err != nil {
		return err
	}
	if !a.keepsRate() && a.rate.Cmp(dec.One()) > 0 {
		return fmt.Errorf("%w: commissionRate %s", errCommissionHuge, a.rate)
	}
	if a.minSelf.Sign() != 0 {
		if err := checkAmount(a.minSelf); err != nil {
			return fmt.Errorf("minSelfDelegation: %w", err)
		}
	}
	return nil
}

func (a editValidatorArgs) keepsRate() bool {
	return a.rate.Cmp(keepCommissionRate) == 0
}

// editValidatorCall edits the caller's validator, as x/staking's EditValidator
// does: it replaces the description's fields the call does not keep and sets
// the minimum self-delegation when the call changes it, at once, and stages a
// commission rate the call changes to take effect at the end of the epoch.
func (p Precompile) editValidatorCall(ctx *precompiles.Context, s store, method *abi.Method, args []interface{}) ([]byte, error) {
	op, a := ctx.Caller, editValidatorArgsOf(args)
	v, ok := s.validator(op)
	if !ok {
		return nil, fmt.Errorf("%w: %s", errNoValidatorFound, op)
	}
	c := s.commission(op)
	pending, hasPending := s.pendingCommission(op)
	if !a.keepsRate() {
		var err error
		if pending, err = stageCommissionChange(ctx, s, op, c, a.rate); err != nil {
			return nil, err
		}
		hasPending = true
	}
	if a.minSelf.Sign() != 0 {
		if err := checkMinSelfDelegationRaise(v, a.minSelf); err != nil {
			return nil, err
		}
		v.minSelfDelegation = a.minSelf
	}

	d := s.description(op).edited(a.description)
	if err := s.setDescription(op, d); err != nil {
		return nil, err
	}
	s.setValidator(op, v)
	err := emit(ctx, ValidatorEditedEvent, []common.Hash{addressTopic(op)},
		d.Moniker, c.rate, hasPending, pending.rate, pending.epoch, v.minSelfDelegation)
	if err != nil {
		return nil, err
	}
	return method.Outputs.Pack(true)
}

// checkNewValidator requires an operator, a consensus key, a positive minimum
// self-delegation, and a self-delegation of whole usei, at least that minimum,
// worth at least one unit of consensus power.
func checkNewValidator(op common.Address, pubkey common.Hash, self, minSelf *big.Int) error {
	switch {
	case op == (common.Address{}):
		return errNoOperator
	case pubkey == (common.Hash{}):
		return errNoConsensusKey
	case minSelf == nil || minSelf.Sign() <= 0:
		return errMinSelfDelegationNotPositive
	}
	if err := checkAmount(self); err != nil {
		return fmt.Errorf("self-delegation: %w", err)
	}
	if self.Cmp(minSelf) < 0 {
		return errSelfDelegationBelowMinimum
	}
	// Run takes calls only once an EndBlock has bonded a set with power, which
	// genesis validators are the only way into, and a validator with no power is
	// never ranked, so never bonded.
	if consensusPower(self).Sign() == 0 {
		return errSelfDelegationPowerless
	}
	return nil
}

// checkMinSelfDelegationRaise fails unless minSelf is above v's minimum
// self-delegation and at most its tokens, stake staged to leave v included, as
// x/staking's EditValidator checks.
func checkMinSelfDelegationRaise(v validator, minSelf *big.Int) error {
	if minSelf.Cmp(v.minSelfDelegation) <= 0 {
		return fmt.Errorf("%w: %s to %s", errMinSelfDelegationDecreased, v.minSelfDelegation, minSelf)
	}
	// Nothing enforces the minimum after this call, since a validator is never
	// jailed, so netting out stake staged to leave v would bound nothing: the
	// operator could stage an undelegation below the minimum straight after.
	if minSelf.Cmp(v.tokens) > 0 {
		return fmt.Errorf("%w: %s, tokens %s", errSelfDelegationBelowMinimum, minSelf, v.tokens)
	}
	return nil
}

// checkDescription requires a field that is not empty and every field no
// longer than x/staking allows.
func checkDescription(d Description) error {
	if d == (Description{}) {
		return errEmptyDescription
	}
	for _, f := range []struct {
		name, value string
		max         int
	}{
		{"moniker", d.Moniker, maxMonikerLength},
		{"identity", d.Identity, maxIdentityLength},
		{"website", d.Website, maxWebsiteLength},
		{"securityContact", d.SecurityContact, maxSecurityContactLength},
		{"details", d.Details, maxDetailsLength},
	} {
		if len(f.value) > f.max {
			return fmt.Errorf("%w: %s is %d bytes, max %d", errDescriptionTooLong, f.name, len(f.value), f.max)
		}
	}
	return nil
}

// checkCommissionRates requires c's rates as x/staking's CommissionRates
// Validate does: a max rate of at most one, and a rate and a max change rate of
// at most the max rate.
func checkCommissionRates(c commission) error {
	switch {
	case c.maxRate.Cmp(dec.One()) > 0:
		return fmt.Errorf("%w: commissionMaxRate %s", errCommissionHuge, c.maxRate)
	case c.rate.Cmp(c.maxRate) > 0:
		return fmt.Errorf("%w: commissionRate %s, max %s", errCommissionGTMaxRate, c.rate, c.maxRate)
	case c.maxChangeRate.Cmp(c.maxRate) > 0:
		return fmt.Errorf("%w: commissionMaxChangeRate %s, max %s", errCommissionChangeRateGTMaxRate, c.maxChangeRate, c.maxRate)
	}
	return nil
}

// checkNewRate fails when c's rate may not become rate at now, as x/staking's
// ValidateNewRate checks: within a day of the last change, above the max rate,
// or rising by more than the max change rate.
func (c commission) checkNewRate(rate *big.Int, now abevm.EvmTimestamp) error {
	switch {
	case now.UnixNano() < c.updateTime.UnixNano() || now.UnixNano()-c.updateTime.UnixNano() < commissionUpdatePeriod:
		return errCommissionUpdateTime
	case rate.Cmp(c.maxRate) > 0:
		return fmt.Errorf("%w: %s, max %s", errCommissionGTMaxRate, rate, c.maxRate)
	case new(big.Int).Sub(rate, c.rate).Cmp(c.maxChangeRate) > 0:
		return fmt.Errorf("%w: %s to %s, max change %s", errCommissionGTMaxChangeRate, c.rate, rate, c.maxChangeRate)
	}
	return nil
}

// edited returns d with each field of edit that is not doNotModify.
func (d Description) edited(edit Description) Description {
	pick := func(stored, edited string) string {
		if edited == doNotModify {
			return stored
		}
		return edited
	}
	return Description{
		Moniker:         pick(d.Moniker, edit.Moniker),
		Identity:        pick(d.Identity, edit.Identity),
		Website:         pick(d.Website, edit.Website),
		SecurityContact: pick(d.SecurityContact, edit.SecurityContact),
		Details:         pick(d.Details, edit.Details),
	}
}

// descriptionArg returns a Description argument as ABI unpacks it.
func descriptionArg(arg interface{}) Description {
	return *abi.ConvertType(arg, new(Description)).(*Description)
}

// description returns op's stored description. A field that does not decode
// reads as empty.
func (s store) description(op common.Address) Description {
	base := validatorBase(op)
	str := func(m member) string {
		value, _ := s.String(at(base, m))
		return value
	}
	return Description{
		Moniker:         str(validatorMoniker),
		Identity:        str(validatorIdentity),
		Website:         str(validatorWebsite),
		SecurityContact: str(validatorSecurityContact),
		Details:         str(validatorDetails),
	}
}

func (s store) setDescription(op common.Address, d Description) error {
	base := validatorBase(op)
	for _, f := range []struct {
		m     member
		value string
	}{
		{validatorMoniker, d.Moniker},
		{validatorIdentity, d.Identity},
		{validatorWebsite, d.Website},
		{validatorSecurityContact, d.SecurityContact},
		{validatorDetails, d.Details},
	} {
		if err := s.SetString(at(base, f.m), f.value); err != nil {
			return err
		}
	}
	return nil
}

// commission returns op's stored commission.
func (s store) commission(op common.Address) commission {
	base := validatorBase(op)
	return commission{
		rate:          s.Uint256(at(base, validatorCommissionRate)),
		maxRate:       s.Uint256(at(base, validatorCommissionMaxRate)),
		maxChangeRate: s.Uint256(at(base, validatorCommissionMaxChange)),
		updateTime:    abevm.EvmTimestamp(s.Uint64(at(base, validatorCommissionUpdate), validatorCommissionUpdate.offset)), //nolint:gosec // The slot holds a block timestamp.
	}
}

func (s store) setCommission(op common.Address, c commission) {
	base := validatorBase(op)
	s.SetUint256(at(base, validatorCommissionRate), c.rate)
	s.SetUint256(at(base, validatorCommissionMaxRate), c.maxRate)
	s.SetUint256(at(base, validatorCommissionMaxChange), c.maxChangeRate)
	s.SetUint64(at(base, validatorCommissionUpdate), validatorCommissionUpdate.offset, c.updateTime.UnixNano())
}
