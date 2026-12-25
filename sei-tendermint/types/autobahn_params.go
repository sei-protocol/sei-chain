package types

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/upgrade"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
)

// AutobahnParams contains Autobahn's genesis parameters.
type AutobahnParams struct {
	// EVMChainID is the EIP-155 chain ID the EVM-only executor signs and serves.
	// TODO(PLT-2097): Separate JSON encoding from AutobahnParams so required genesis
	// fields are non-Option and there is no implicit default AutobahnParams struct.
	// TODO(PLT-2098): Evaluate moving evm_chain_id out of per-epoch AutobahnParams
	// to outer GenesisDoc and unifying with App (x/evm) as the single source of truth.
	EVMChainID utils.Option[jsonutil.Uint64] `json:"evm_chain_id,omitzero"`
	// EVMAlloc is each listed EVM account's balance, nonce, code and storage at
	// the chain's initial height, and every other account starts empty. A node
	// refuses to start without one, or with one that funds no account.
	// TODO(PLT-2097): Make evm_alloc a required field once JSON encoding is
	// separated from AutobahnParams and the implicit default AutobahnParams{} is removed.
	// TODO(PLT-2098): Move evm_alloc out of per-epoch AutobahnParams if
	// chain-level / non-epoch genesis fields are split out.
	EVMAlloc map[common.Address]EVMGenesisAccount `json:"evm_alloc,omitempty"`
	// Validators is the epoch-0 Autobahn consensus validator set.
	// TODO(PLT-2097): Make validators a required field once JSON encoding is
	// separated from AutobahnParams and the implicit default AutobahnParams{} is removed.
	// TODO(PLT-2098): Move validators out of per-epoch AutobahnParams if
	// chain-level / non-epoch genesis fields are split out.
	Validators []AutobahnGenesisValidator `json:"validators,omitempty"`
	// EVMGovernance enables the EVM-only gov precompile, voted on by the
	// validators' evm_voter addresses, or with evm_staking by staked power once
	// staking bonds its first set.
	// TODO(PLT-2097): Group coupled precompile options (evm_governance,
	// evm_staking, evm_distribution) under a single Option / nesting so invalid
	// combinations (staking without gov, distribution without staking) are
	// unrepresentable, or drop optional precompile modes altogether.
	EVMGovernance utils.Option[EVMGovernance] `json:"evm_governance,omitzero"`
	// EVMStaking enables the EVM-only staking precompile, starting from every
	// validator's evm_stake.
	// TODO(PLT-2097): Nest under EVMGovernance or group with coupled precompile
	// options (or drop optional precompile modes).
	EVMStaking utils.Option[EVMStaking] `json:"evm_staking,omitzero"`
	// EVMDistribution enables the EVM-only distribution precompile, which pays
	// staking rewards.
	// TODO(PLT-2097): Nest under EVMStaking or group with coupled precompile
	// options (or drop optional precompile modes).
	EVMDistribution utils.Option[EVMDistribution] `json:"evm_distribution,omitzero"`
	// ViewTimeout is the base consensus view timeout and proposal timestamp window.
	ViewTimeout utils.Option[jsonutil.Duration] `json:"view_timeout,omitzero"`
	// RoadInterval is the target interval between road blocks and non-full lane blocks.
	RoadInterval utils.Option[jsonutil.Duration] `json:"road_interval,omitzero"`
	// LaneRangeCap is the maximum lane-block advance per lane in a road block.
	LaneRangeCap utils.Option[jsonutil.Uint64] `json:"lane_range_cap,omitzero"`
	// LaneBufferCap is the maximum number of buffered blocks per lane.
	LaneBufferCap utils.Option[jsonutil.Uint64] `json:"lane_buffer_cap,omitzero"`
	// EpochLength is the number of road blocks per epoch.
	EpochLength utils.Option[jsonutil.Uint64] `json:"epoch_length,omitzero"`
	// MaxGas is the maximum estimated gas per lane block.
	MaxGas utils.Option[jsonutil.Uint64] `json:"max_gas,omitzero"`
	// MaxGasWanted is the maximum gas wanted per lane block.
	MaxGasWanted utils.Option[jsonutil.Uint64] `json:"max_gas_wanted,omitzero"`
	// MaxTxs is the maximum number of transactions per lane block.
	MaxTxs utils.Option[jsonutil.Uint64] `json:"max_txs,omitzero"`
	// Deprecated: use RoadInterval. This field is ignored.
	MinRoadBlockInterval utils.Option[jsonutil.Duration] `json:"min_road_block_interval,omitzero"`
	// Deprecated: use RoadInterval. This field is ignored.
	LaneBlockInterval utils.Option[jsonutil.Duration] `json:"lane_block_interval,omitzero"`
}

// GetEpochParams returns the effective epoch consensus parameters.
func (p AutobahnParams) GetEpochParams() (*atypes.EpochParams, error) {
	defaults := atypes.DefaultEpochParams()
	return atypes.EpochParamsBuilder{
		EpochLength:   atypes.RoadHeight(p.EpochLength.Or(jsonutil.Uint64(defaults.EpochLength()))),
		ViewTimeout:   p.ViewTimeout.Or(jsonutil.Duration(defaults.ViewTimeout())).Duration(),
		RoadInterval:  p.RoadInterval.Or(jsonutil.Duration(defaults.RoadInterval())).Duration(),
		LaneRangeCap:  uint64(p.LaneRangeCap.Or(jsonutil.Uint64(defaults.LaneRangeCap()))),
		LaneBufferCap: uint64(p.LaneBufferCap.Or(jsonutil.Uint64(defaults.LaneBufferCap()))),
		MaxGas:        uint64(p.MaxGas.Or(jsonutil.Uint64(defaults.MaxGas()))),
		MaxGasWanted:  uint64(p.MaxGasWanted.Or(jsonutil.Uint64(defaults.MaxGasWanted()))),
		MaxTxs:        uint64(p.MaxTxs.Or(jsonutil.Uint64(defaults.MaxTxs()))),
	}.Build()
}

// GetEVMChainID returns the configured EIP-155 chain ID, failing if unset or zero.
func (p AutobahnParams) GetEVMChainID() (uint64, error) {
	id, ok := p.EVMChainID.Get()
	if !ok {
		return 0, errors.New("evm_chain_id must be set")
	}
	if id == 0 {
		return 0, errors.New("evm_chain_id must be positive")
	}
	return uint64(id), nil
}

// ValidatorPQRoots returns the validators' PQ root keys, empty when none has one. It fails when only some do.
func (p AutobahnParams) ValidatorPQRoots() (map[atypes.PublicKey][]byte, error) {
	roots := make(map[atypes.PublicKey][]byte, len(p.Validators))
	for _, v := range p.Validators {
		switch len(v.PQRootKey) {
		case 0:
		case atypes.PQRootKeySize:
			roots[v.ValidatorKey] = v.PQRootKey
		default:
			return nil, fmt.Errorf("pq_root_key of %s: %d bytes, want %d", v.ValidatorKey, len(v.PQRootKey), atypes.PQRootKeySize)
		}
	}
	if len(roots) != 0 && len(roots) != len(p.Validators) {
		return nil, fmt.Errorf("%d of %d validators have a pq_root_key; set it for all or none", len(roots), len(p.Validators))
	}
	return roots, nil
}

// Validate checks the effective Autobahn parameters and their timing constraints.
func (p AutobahnParams) Validate() error {
	if id, ok := p.EVMChainID.Get(); ok && id == 0 {
		return errors.New("evm_chain_id must be positive")
	}
	seen := make(map[atypes.PublicKey]struct{}, len(p.Validators))
	for i, v := range p.Validators {
		if v.ValidatorKey == (atypes.PublicKey{}) {
			return fmt.Errorf("validators[%d]: validator_key must be set", i)
		}
		if _, dup := seen[v.ValidatorKey]; dup {
			return fmt.Errorf("duplicate validator_key %s", v.ValidatorKey)
		}
		seen[v.ValidatorKey] = struct{}{}
	}
	if _, err := p.ValidatorPQRoots(); err != nil {
		return err
	}
	if err := p.validateEVMGovernance(); err != nil {
		return fmt.Errorf("evm_governance: %w", err)
	}
	if err := p.validateEVMStaking(); err != nil {
		return fmt.Errorf("evm_staking: %w", err)
	}
	if err := p.validateEVMDistribution(); err != nil {
		return fmt.Errorf("evm_distribution: %w", err)
	}
	_, err := p.GetEpochParams()
	return err
}

// validateEVMGovernance checks evm_governance's params and applied upgrade
// names, and that every validator has a distinct nonzero evm_voter exactly when
// evm_governance is set.
func (p AutobahnParams) validateEVMGovernance() error {
	governance, enabled := p.EVMGovernance.Get()
	if !enabled {
		for _, v := range p.Validators {
			if v.EVMVoter.IsPresent() {
				return fmt.Errorf("validator %s sets evm_voter without evm_governance", v.ValidatorKey)
			}
		}
		return nil
	}
	if len(p.Validators) == 0 {
		return errors.New("validators must not be empty")
	}
	if _, err := governance.Params.Gov(); err != nil {
		return err
	}
	if err := upgrade.CheckGenesisNames(governance.AppliedUpgrades); err != nil {
		return fmt.Errorf("applied_upgrades: %w", err)
	}
	voters := make(map[common.Address]bool, len(p.Validators))
	for _, v := range p.Validators {
		voter, ok := v.EVMVoter.Get()
		if !ok {
			return fmt.Errorf("validator %s is missing evm_voter", v.ValidatorKey)
		}
		if voter == (common.Address{}) {
			return fmt.Errorf("validator %s evm_voter is the zero address", v.ValidatorKey)
		}
		if voters[voter] {
			return fmt.Errorf("validator %s evm_voter %s is shared with another validator", v.ValidatorKey, voter)
		}
		voters[voter] = true
	}
	return nil
}

// validateEVMStaking checks that evm_staking comes with evm_governance and
// valid params, and that every validator has an evm_stake exactly when
// evm_staking is set, each with an operator and positive amounts.
func (p AutobahnParams) validateEVMStaking() error {
	stakingConfig, enabled := p.EVMStaking.Get()
	if !enabled {
		for _, v := range p.Validators {
			if v.EVMStake.IsPresent() {
				return fmt.Errorf("validator %s sets evm_stake without evm_staking", v.ValidatorKey)
			}
		}
		return nil
	}
	if !p.EVMGovernance.IsPresent() {
		return errors.New("needs evm_governance")
	}
	if sp, ok := stakingConfig.Params.Get(); ok {
		params, err := sp.Staking()
		if err != nil {
			return err
		}
		if err := params.Validate(); err != nil {
			return err
		}
	}
	for _, v := range p.Validators {
		stake, ok := v.EVMStake.Get()
		if !ok {
			return fmt.Errorf("validator %s is missing evm_stake", v.ValidatorKey)
		}
		if err := stake.validate(); err != nil {
			return fmt.Errorf("validator %s evm_stake: %w", v.ValidatorKey, err)
		}
	}
	return nil
}

// validateEVMDistribution checks that evm_distribution comes with evm_staking
// and valid params, and that every release period's times are in Unix
// nanoseconds' range.
func (p AutobahnParams) validateEVMDistribution() error {
	distributionConfig, enabled := p.EVMDistribution.Get()
	if !enabled {
		return nil
	}
	if !p.EVMStaking.IsPresent() {
		return errors.New("needs evm_staking")
	}
	if err := distributionConfig.Params().Validate(); err != nil {
		return err
	}
	for i, period := range distributionConfig.TokenReleaseSchedule {
		if _, _, err := period.UnixNano(); err != nil {
			return fmt.Errorf("token_release_schedule[%d]: %w", i, err)
		}
	}
	return nil
}

// AutobahnGenesisValidator is an epoch-0 Autobahn consensus validator in genesis.json.
type AutobahnGenesisValidator struct {
	ValidatorKey atypes.PublicKey `json:"validator_key"`
	// PQRootKey is the validator's offline SLH-DSA-SHAKE-192f public key. Set for every validator, it
	// makes consensus use the ML-DSA-44 keys these certify in place of Ed25519.
	PQRootKey hexutil.Bytes `json:"pq_root_key,omitempty"`
	// EVMVoter is the EVM address that votes for this validator in EVM
	// governance. With evm_staking, it votes only until staking bonds its first
	// set. Required for every validator when evm_governance is set, and
	// forbidden otherwise.
	// TODO(PLT-2097): Evaluate whether both evm_voter-only and evm_stake modes
	// are needed, and group coupled per-validator fields with their parent Option.
	EVMVoter utils.Option[common.Address] `json:"evm_voter,omitzero"`
	// EVMStake is this validator's stake when EVM-only staking starts, with
	// validator_key as its consensus key. Required for every validator when
	// evm_staking is set, and forbidden otherwise.
	// TODO(PLT-2097): Make evm_stake non-Option (or group with its parent Option)
	// once optional precompile modes are resolved.
	EVMStake utils.Option[EVMGenesisStake] `json:"evm_stake,omitzero"`
}

// EVMDistribution enables the EVM-only distribution precompile: each block's
// base fees go to the DAO, and each epoch's tips and token release are paid to
// the bonded set's validators and their delegators. It requires evm_staking.
type EVMDistribution struct {
	// DAOAddress receives the base fees, half of each epoch's tips, and what
	// x/distribution would add to the community pool. Required.
	DAOAddress common.Address `json:"dao_address"`
	// WithdrawAddrEnabled lets delegators set a withdraw address. Absent ⇒ on,
	// x/distribution's default.
	WithdrawAddrEnabled utils.Option[bool] `json:"withdraw_addr_enabled,omitzero"`
	// TokenReleaseSchedule is x/mint's token release schedule, minted from the
	// chain's first block. Absent ⇒ nothing is minted.
	TokenReleaseSchedule []EVMReleasePeriod `json:"token_release_schedule,omitempty"`
}

// EVMReleasePeriod releases Amount evenly from StartTime until EndTime. Times
// are RFC 3339, and the amount is wei, written as a hex string like evm_alloc
// balances.
type EVMReleasePeriod struct {
	StartTime time.Time    `json:"start_time"`
	EndTime   time.Time    `json:"end_time"`
	Amount    hexutil.U256 `json:"amount"`
}

// Params returns d's params.
func (d EVMDistribution) Params() chainparams.Distribution {
	return chainparams.Distribution{
		WithdrawAddrEnabled: d.WithdrawAddrEnabled.Or(true),
		DAOAddress:          d.DAOAddress,
	}
}

// UnixNano returns p's start and end times in Unix nanoseconds, failing on a
// time before 1970 or after 2262, which Unix nanoseconds cannot hold.
func (p EVMReleasePeriod) UnixNano() (start, end uint64, err error) {
	if start, err = unixNano(p.StartTime); err != nil {
		return 0, 0, fmt.Errorf("start_time: %w", err)
	}
	if end, err = unixNano(p.EndTime); err != nil {
		return 0, 0, fmt.Errorf("end_time: %w", err)
	}
	return start, end, nil
}

// unixNano returns t in Unix nanoseconds, failing when t is before 1970 or
// past what an int64 of nanoseconds holds.
func unixNano(t time.Time) (uint64, error) {
	if t.Before(time.Unix(0, 0)) || t.After(time.Unix(0, math.MaxInt64)) {
		return 0, fmt.Errorf("%s is outside 1970 to 2262", t.Format(time.RFC3339))
	}
	return uint64(t.UnixNano()), nil //nolint:gosec // checked non-negative
}

// EVMGenesisStake is a validator's stake when EVM-only staking starts, paid
// from the operator's balance. Amounts are wei in whole usei, written as hex
// strings like evm_alloc balances.
type EVMGenesisStake struct {
	Operator          common.Address `json:"operator"`
	SelfDelegation    hexutil.U256   `json:"self_delegation"`
	MinSelfDelegation hexutil.U256   `json:"min_self_delegation"`
}

// validate requires an operator and positive amounts.
func (s EVMGenesisStake) validate() error {
	switch {
	case s.Operator == (common.Address{}):
		return errors.New("operator is the zero address")
	case (*uint256.Int)(&s.SelfDelegation).IsZero():
		return errors.New("self_delegation must be positive")
	case (*uint256.Int)(&s.MinSelfDelegation).IsZero():
		return errors.New("min_self_delegation must be positive")
	}
	return nil
}

// EVMStaking enables the EVM-only staking precompile, whose bonded set becomes
// the committee and the electorate gov weighs votes by. It requires
// evm_governance.
type EVMStaking struct {
	// Params are staking's genesis params. Absent ⇒ the staking precompile's
	// DefaultParams.
	Params utils.Option[EVMStakingParams] `json:"params,omitzero"`
}

// EVMStakingParams are staking's genesis params. unbonding_time is a duration
// string such as "504h". max_voting_power_ratio, scaled by 1e18, and
// max_voting_power_enforcement_threshold, in consensus power, are hex strings
// like evm_alloc balances. Every field but create_validator_enabled is
// required.
type EVMStakingParams struct {
	UnbondingTime       jsonutil.Duration `json:"unbonding_time"`
	MaxValidators       uint32            `json:"max_validators"`
	MaxEntries          uint32            `json:"max_entries"`
	MaxVotingPowerRatio hexutil.U256      `json:"max_voting_power_ratio"`
	// MaxVotingPowerEnforcementThreshold is None when the genesis leaves it
	// out. Zero is a valid threshold, so a missing one cannot read as zero.
	MaxVotingPowerEnforcementThreshold utils.Option[hexutil.U256] `json:"max_voting_power_enforcement_threshold,omitzero"`
	// CreateValidatorEnabled lets staking's createValidator accept calls from
	// the first block. Absent ⇒ off.
	CreateValidatorEnabled bool `json:"create_validator_enabled,omitzero"`
}

// NewEVMStakingParams returns p as genesis params. It panics when p's ratio or
// threshold is negative or does not fit in 256 bits.
func NewEVMStakingParams(p chainparams.Staking) EVMStakingParams {
	return EVMStakingParams{
		UnbondingTime:                      period(p.UnbondingTime),
		MaxValidators:                      p.MaxValidators,
		MaxEntries:                         p.MaxEntries,
		MaxVotingPowerRatio:                hexutil.U256(*uint256.MustFromBig(p.MaxVotingPowerRatio)),
		MaxVotingPowerEnforcementThreshold: utils.Some(hexutil.U256(*uint256.MustFromBig(p.MaxVotingPowerEnforcementThreshold))),
		CreateValidatorEnabled:             p.CreateValidatorEnabled,
	}
}

// Staking returns p as staking's params, failing on a negative unbonding time
// or a missing enforcement threshold.
func (p EVMStakingParams) Staking() (chainparams.Staking, error) {
	if p.UnbondingTime < 0 {
		return chainparams.Staking{}, fmt.Errorf("unbonding_time %s is negative", p.UnbondingTime.Duration())
	}
	threshold, ok := p.MaxVotingPowerEnforcementThreshold.Get()
	if !ok {
		return chainparams.Staking{}, errors.New("max_voting_power_enforcement_threshold is missing")
	}
	return chainparams.Staking{
		UnbondingTime:                      uint64(p.UnbondingTime), //nolint:gosec // checked non-negative
		MaxValidators:                      p.MaxValidators,
		MaxEntries:                         p.MaxEntries,
		MaxVotingPowerRatio:                (*uint256.Int)(&p.MaxVotingPowerRatio).ToBig(),
		MaxVotingPowerEnforcementThreshold: (*uint256.Int)(&threshold).ToBig(),
		CreateValidatorEnabled:             p.CreateValidatorEnabled,
	}, nil
}

// EVMGovernance enables the EVM-only gov precompile.
type EVMGovernance struct {
	Params EVMGovernanceParams `json:"params"`
	// StartingProposalID is the id of the first proposal, so ids continue
	// past another chain's. Zero means 1.
	StartingProposalID uint64 `json:"starting_proposal_id,omitzero"`
	// AppliedUpgrades are the upgrade names the chain starts past, in order;
	// the last is the upgrade applied last. A plan cannot reuse one.
	AppliedUpgrades []string `json:"applied_upgrades,omitzero"`
}

// EVMGovernanceParams are gov's genesis params. Periods are duration strings
// such as "48h", deposits are wei, and ratios are 1e18-scaled decimals.
type EVMGovernanceParams struct {
	VotingPeriod          jsonutil.Duration `json:"voting_period"`
	ExpeditedVotingPeriod jsonutil.Duration `json:"expedited_voting_period"`
	MinDeposit            *big.Int          `json:"min_deposit"`
	MaxDepositPeriod      jsonutil.Duration `json:"max_deposit_period"`
	MinExpeditedDeposit   *big.Int          `json:"min_expedited_deposit"`
	Quorum                uint64            `json:"quorum"`
	Threshold             uint64            `json:"threshold"`
	VetoThreshold         uint64            `json:"veto_threshold"`
	ExpeditedQuorum       uint64            `json:"expedited_quorum"`
	ExpeditedThreshold    uint64            `json:"expedited_threshold"`
}

// NewEVMGovernanceParams returns p as genesis params.
func NewEVMGovernanceParams(p gov.Params) EVMGovernanceParams {
	return EVMGovernanceParams{
		VotingPeriod:          period(p.VotingPeriod),
		ExpeditedVotingPeriod: period(p.ExpeditedVotingPeriod),
		MinDeposit:            p.MinDeposit,
		MaxDepositPeriod:      period(p.MaxDepositPeriod),
		MinExpeditedDeposit:   p.MinExpeditedDeposit,
		Quorum:                p.Quorum,
		Threshold:             p.Threshold,
		VetoThreshold:         p.VetoThreshold,
		ExpeditedQuorum:       p.ExpeditedQuorum,
		ExpeditedThreshold:    p.ExpeditedThreshold,
	}
}

// period returns ns nanoseconds as a Duration, capped at the longest one.
func period(ns uint64) jsonutil.Duration {
	return jsonutil.Duration(min(ns, math.MaxInt64)) //nolint:gosec // capped at MaxInt64
}

// Gov returns p as gov's params, failing on a negative period or params gov
// rejects.
func (p EVMGovernanceParams) Gov() (gov.Params, error) {
	params := gov.Params{
		MinDeposit:          p.MinDeposit,
		MinExpeditedDeposit: p.MinExpeditedDeposit,
		Quorum:              p.Quorum,
		Threshold:           p.Threshold,
		VetoThreshold:       p.VetoThreshold,
		ExpeditedQuorum:     p.ExpeditedQuorum,
		ExpeditedThreshold:  p.ExpeditedThreshold,
	}
	for _, d := range []struct {
		name string
		v    jsonutil.Duration
		ns   *uint64
	}{
		{"voting_period", p.VotingPeriod, &params.VotingPeriod},
		{"expedited_voting_period", p.ExpeditedVotingPeriod, &params.ExpeditedVotingPeriod},
		{"max_deposit_period", p.MaxDepositPeriod, &params.MaxDepositPeriod},
	} {
		if d.v < 0 {
			return gov.Params{}, fmt.Errorf("%s %s is negative", d.name, d.v.Duration())
		}
		*d.ns = uint64(d.v) //nolint:gosec // checked non-negative
	}
	if err := params.Validate(); err != nil {
		return gov.Params{}, err
	}
	return params, nil
}

// EVMGenesisAccount is an evm_alloc entry: an account's balance, nonce, code
// and storage at the chain's initial height.
type EVMGenesisAccount struct {
	Balance utils.Option[hexutil.U256]  `json:"balance,omitzero"`
	Nonce   hexutil.Uint64              `json:"nonce,omitzero"`
	Code    hexutil.Bytes               `json:"code,omitempty"`
	Storage map[common.Hash]common.Hash `json:"storage,omitempty"`
}

// UnmarshalJSON reads an account object, or a hex string that is the account's
// balance alone. An object with an unknown field is refused.
func (a *EVMGenesisAccount) UnmarshalJSON(data []byte) error {
	// legacy parsing support
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] == '"' {
		var balance hexutil.U256
		if err := json.Unmarshal(trimmed, &balance); err != nil {
			return err
		}
		*a = EVMGenesisAccount{Balance: utils.Some(balance)}
		return nil
	}
	type account EVMGenesisAccount
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var decoded account
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*a = EVMGenesisAccount(decoded)
	return nil
}
