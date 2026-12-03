package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/url"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/upgrade"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/holiman/uint256"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

type URL struct{ *url.URL }

func (u URL) MarshalText() ([]byte, error) { return []byte(u.String()), nil }
func (u *URL) UnmarshalText(text []byte) error {
	parsed, err := url.Parse(string(text))
	if err != nil {
		return err
	}
	if err := utils.CheckRPCURL(*parsed); err != nil {
		return err
	}
	u.URL = parsed
	return nil
}

// AutobahnValidator represents a validator entry in the autobahn config file.
type AutobahnValidator struct {
	ValidatorKey atypes.PublicKey  `json:"validator_key"`
	NodeKey      p2p.NodePublicKey `json:"node_key"`
	Address      tcp.HostPort      `json:"address"`
	// EVMVoter is the EVM address that votes for this validator in EVM
	// governance, read at every start. Required for every validator when
	// evm_governance is set, and forbidden otherwise.
	EVMVoter utils.Option[common.Address] `json:"evm_voter,omitzero"`
	// EVMStake is this validator's stake when EVM-only staking starts, with
	// validator_key as its consensus key. Required for every validator when
	// evm_staking is set, and forbidden otherwise.
	EVMStake utils.Option[EVMGenesisStake] `json:"evm_stake,omitzero"`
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
// the committee. It requires evm_governance. The chain's first block writes
// Params and every validator's evm_stake into state, so later edits to them
// have no effect. A node refuses to start when staking would refuse that
// genesis or leave a validator unbonded, or when evm_alloc is set and does not
// pay a validator's self-delegation.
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
	// MaxVotingPowerEnforcementThreshold is None when the config leaves it
	// out. Zero is a valid threshold, so a missing one cannot read as zero.
	MaxVotingPowerEnforcementThreshold utils.Option[hexutil.U256] `json:"max_voting_power_enforcement_threshold,omitzero"`
	// CreateValidatorEnabled lets staking's createValidator accept calls from
	// the first block. Absent ⇒ off.
	CreateValidatorEnabled bool `json:"create_validator_enabled,omitzero"`
}

// NewEVMStakingParams returns p as config params. It panics when p's ratio or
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

// EVMGovernance enables the EVM-only gov precompile. The chain's first block
// writes Params and StartingProposalID into state, so later edits to them have
// no effect.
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

// NewEVMGovernanceParams returns p as config params.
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

// AutobahnBlockDBConfig holds optional overrides for the LittDB-backed BlockDB
// opened under persistent_state_dir/blockdb. Paths are never taken from here —
// Autobahn always roots BlockDB at <persistent_state_dir>/blockdb.
//
// Each field is independently optional. Absent fields keep whatever
// blockstore.DefaultConfig currently uses (do not duplicate those values here —
// they live in the blockstore / LittDB packages and may change).
//
// Disk impact (most → least useful for bounding usage): Retention, then
// GCPeriod. Segment sizing is intentionally not exposed (engine-internal).
type AutobahnBlockDBConfig struct {
	// Retention is the failsafe minimum age before pruned records may be
	// reclaimed. Primary knob for worst-case disk after PruneBefore advances.
	// Absent ⇒ blockstore.DefaultConfig Retention.
	Retention utils.Option[jsonutil.Duration] `json:"retention"`
	// GCPeriod is how often GC runs once data is eligible (reclaim latency).
	// Absent ⇒ blockstore.DefaultConfig / LittDB GCPeriod.
	GCPeriod utils.Option[jsonutil.Duration] `json:"gc_period"`
}

// AutobahnFileConfig is the JSON structure of the autobahn config file.
type AutobahnFileConfig struct {
	// EVMRPC is this validator's advertised WebSocket RPC endpoint. Fullnodes omit it.
	EVMRPC          utils.Option[URL]    `json:"evmrpc,omitzero"`
	Validators      []AutobahnValidator  `json:"validators"`
	MaxTxsPerBlock  uint64               `json:"max_txs_per_block"`
	MaxTxsPerSecond utils.Option[uint64] `json:"max_txs_per_second"`
	// PersistentStateDir is the on-disk root for Autobahn's durable state
	// (Giga storage, BlockDB, hashvault, epoch snapshots, and the validator's
	// consensus persister, each in a subdirectory). A relative path is
	// resolved against the node's home dir. Required: every Autobahn node
	// runs on on-disk storage.
	PersistentStateDir string            `json:"persistent_state_dir"`
	DialInterval       jsonutil.Duration `json:"dial_interval"`
	// MaxInboundFullnodePeers caps concurrent inbound block-sync from
	// non-committee peers, applied on both validators and fullnodes (relay
	// fullnodes serving downstream block-sync are subject to the same
	// cap). Absent ⇒ DefaultMaxInboundFullnodePeers. Some(0) ⇒ reject every
	// inbound fullnode that is neither in p2p.persistent-peers nor in p2p.blocksync-peers.
	MaxInboundFullnodePeers utils.Option[uint64] `json:"max_inbound_fullnode_peers,omitzero"`
	// MaxConcurrentCheckTx caps the number of CheckTx calls the local mempool
	// runs concurrently for incoming broadcast_tx requests, so that ingest
	// cannot starve the consensus and data loops of CPU.
	// Absent ⇒ half of GOMAXPROCS (at least 1).
	MaxConcurrentCheckTx utils.Option[uint64] `json:"max_concurrent_check_tx,omitzero"`
	// Whether validators proxy mempool EVM RPC requests to the validator
	// handling a given shard of addresses.
	// No-op on fullnodes: they do not have a local mempool, so EVM RPC
	// requests are always proxied to the shard owner.
	// Useful for loadtesting (to compare enabled/disabled performance).
	// Defaults to true.
	EnableEvmProxy utils.Option[bool] `json:"enable_evm_proxy,omitzero"`
	// BlockDB optionally overlays AutobahnBlockDBConfig onto blockstore.DefaultConfig.
	// Zero value ⇒ blockstore.DefaultConfig unchanged (see AutobahnBlockDBConfig
	// for field semantics). Omitted from JSON when empty.
	BlockDB AutobahnBlockDBConfig `json:"block_db,omitzero"`
	// EVMGovernance enables the EVM-only gov precompile, voted on by the
	// validators' evm_voter addresses. Voters are read from this file at every
	// start and kept nowhere else, so this section and every evm_voter must be
	// identical on every node; a node that differs forks at its next tally.
	EVMGovernance utils.Option[EVMGovernance] `json:"evm_governance,omitzero"`
	// EVMStaking enables the EVM-only staking precompile, starting from every
	// validator's evm_stake. Like evm_governance, this section and every
	// evm_stake must be identical on every node.
	EVMStaking utils.Option[EVMStaking] `json:"evm_staking,omitzero"`
	// EVMAlloc, when set, is each listed EVM account's balance, nonce, code and
	// storage at the chain's initial height, and every other account starts
	// empty. Absent ⇒ every account the state holds nothing for has 2^200 wei.
	// Set it only in a new chain's genesis and identically on every node; a
	// node refuses to resume a chain that started with any other alloc, or
	// without one.
	EVMAlloc utils.Option[map[common.Address]EVMGenesisAccount] `json:"evm_alloc,omitzero"`
	// EVMChainID is the EIP-155 chain ID the EVM-only executor signs and
	// serves. Required, and identical on every node; a node refuses to resume
	// a chain that ran on any other ID.
	EVMChainID uint64 `json:"evm_chain_id"`
}

// EVMGenesisAlloc returns the accounts EVMAlloc sets, or None when it is absent.
func (fc *AutobahnFileConfig) EVMGenesisAlloc() utils.Option[map[common.Address]evmonly.GenesisAccount] {
	alloc, ok := fc.EVMAlloc.Get()
	if !ok {
		return utils.None[map[common.Address]evmonly.GenesisAccount]()
	}
	accounts := make(map[common.Address]evmonly.GenesisAccount, len(alloc))
	for addr, account := range alloc {
		genesis := evmonly.GenesisAccount{Nonce: uint64(account.Nonce), Code: account.Code, Storage: account.Storage}
		if balance, ok := account.Balance.Get(); ok {
			genesis.Balance = new(uint256.Int).Set((*uint256.Int)(&balance))
		}
		accounts[addr] = genesis
	}
	return utils.Some(accounts)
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

func (c *AutobahnFileConfig) GetEnableEvmProxy() bool {
	return c.EnableEvmProxy.Or(true)
}

// DefaultMaxInboundFullnodePeers is the built-in cap used when
// AutobahnFileConfig.MaxInboundFullnodePeers is absent. Peers in
// p2p.persistent-peers and p2p.blocksync-peers do not consume it.
const DefaultMaxInboundFullnodePeers = 10

// Validate performs basic validation of the autobahn file config.
func (fc *AutobahnFileConfig) Validate() error {
	if len(fc.Validators) == 0 {
		return errors.New("validators must not be empty")
	}
	if endpoint, ok := fc.EVMRPC.Get(); ok {
		if endpoint.URL == nil {
			return errors.New("evmrpc URL is missing")
		}
		if err := utils.CheckRPCURL(*endpoint.URL); err != nil {
			return fmt.Errorf("evmrpc: %w", err)
		}
	}
	if fc.MaxTxsPerBlock == 0 {
		return errors.New("max_txs_per_block must be > 0")
	}
	if fc.DialInterval <= 0 {
		return errors.New("dial_interval must be > 0")
	}
	if v, ok := fc.MaxConcurrentCheckTx.Get(); ok && (v == 0 || v > math.MaxInt32) {
		return fmt.Errorf("max_concurrent_check_tx must be in 1..%d when set", math.MaxInt32)
	}
	if fc.PersistentStateDir == "" {
		return errors.New("persistent_state_dir must not be empty")
	}
	if fc.EVMChainID == 0 {
		return errors.New("evm_chain_id must be set")
	}
	if err := fc.BlockDB.Validate(); err != nil {
		return fmt.Errorf("block_db: %w", err)
	}
	if err := fc.validateEVMGovernance(); err != nil {
		return fmt.Errorf("evm_governance: %w", err)
	}
	if err := fc.validateEVMStaking(); err != nil {
		return fmt.Errorf("evm_staking: %w", err)
	}
	return nil
}

// validateEVMGovernance checks evm_governance's params and applied upgrade
// names, and that every validator has a distinct nonzero evm_voter exactly when
// evm_governance is set.
func (fc *AutobahnFileConfig) validateEVMGovernance() error {
	governance, enabled := fc.EVMGovernance.Get()
	if !enabled {
		for _, v := range fc.Validators {
			if v.EVMVoter.IsPresent() {
				return fmt.Errorf("validator %s sets evm_voter without evm_governance", v.ValidatorKey)
			}
		}
		return nil
	}
	if _, err := governance.Params.Gov(); err != nil {
		return err
	}
	if err := upgrade.CheckGenesisNames(governance.AppliedUpgrades); err != nil {
		return fmt.Errorf("applied_upgrades: %w", err)
	}
	voters := make(map[common.Address]bool, len(fc.Validators))
	for _, v := range fc.Validators {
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
func (fc *AutobahnFileConfig) validateEVMStaking() error {
	stakingConfig, enabled := fc.EVMStaking.Get()
	if !enabled {
		for _, v := range fc.Validators {
			if v.EVMStake.IsPresent() {
				return fmt.Errorf("validator %s sets evm_stake without evm_staking", v.ValidatorKey)
			}
		}
		return nil
	}
	if !fc.EVMGovernance.IsPresent() {
		return errors.New("needs evm_governance")
	}
	if p, ok := stakingConfig.Params.Get(); ok {
		params, err := p.Staking()
		if err != nil {
			return err
		}
		if err := params.Validate(); err != nil {
			return err
		}
	}
	for _, v := range fc.Validators {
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

// Validate checks optional BlockDB overrides. Absent fields are fine.
func (c AutobahnBlockDBConfig) Validate() error {
	if r, ok := c.Retention.Get(); ok && r <= 0 {
		return errors.New("retention must be > 0 when set")
	}
	if p, ok := c.GCPeriod.Get(); ok && p <= 0 {
		return errors.New("gc_period must be > 0 when set")
	}
	return nil
}

// LittBlockConfig returns blockstore.DefaultConfig(dir) with this config's
// optional overrides applied. Fsync is always forced on.
func (c AutobahnBlockDBConfig) LittBlockConfig(dir string) (blockstore.Config, error) {
	if err := c.Validate(); err != nil {
		return blockstore.Config{}, err
	}
	cfg, err := blockstore.DefaultConfig(dir)
	if err != nil {
		return blockstore.Config{}, fmt.Errorf("blockstore.DefaultConfig: %w", err)
	}
	if r, ok := c.Retention.Get(); ok {
		cfg.RetentionTime = r.Duration()
	}
	if p, ok := c.GCPeriod.Get(); ok {
		cfg.Litt.GCPeriod = p.Duration()
	}
	// NOT SAFE to set false: crash can lose acknowledged BlockDB writes.
	cfg.Litt.Fsync = true
	return *cfg, nil
}
