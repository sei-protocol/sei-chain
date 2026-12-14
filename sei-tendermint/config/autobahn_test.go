package config

import (
	"encoding/json"
	"math"
	"math/big"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

func TestURLJSONReencode(t *testing.T) {
	want := URL{URL: &url.URL{
		Scheme:   "wss",
		Host:     "example.com:8546",
		Path:     "/rpc",
		RawQuery: "foo=bar&baz=qux",
	}}

	encoded, err := json.Marshal(want)
	require.NoError(t, err)

	var got URL
	require.NoError(t, json.Unmarshal(encoded, &got))
	require.NotNil(t, got.URL)
	require.Equal(t, want.String(), got.String())
}

func TestURLUnmarshalAcceptsWebSocket(t *testing.T) {
	for _, raw := range []string{"ws://example.com:8546", "wss://example.com:8546"} {
		var got URL
		require.NoError(t, json.Unmarshal([]byte(`"`+raw+`"`), &got))
		require.NotNil(t, got.URL)
		require.Equal(t, raw, got.String())
	}
}

func TestURLUnmarshalRejectsNonWebSocket(t *testing.T) {
	for _, raw := range []string{`"http://example.com:8545"`, `"https://example.com:8545"`, `"file://localhost/rpc"`} {
		var got URL
		require.Error(t, json.Unmarshal([]byte(raw), &got))
	}
}

func validAutobahnFileConfig() AutobahnFileConfig {
	return AutobahnFileConfig{
		Validators:     []AutobahnValidator{{Address: tcp.HostPort{Hostname: "validator.example", Port: 26656}}},
		MaxTxsPerBlock: 1,
		DialInterval:   jsonutil.Duration(time.Second),
		EVMChainID:     713700,

		PersistentStateDir: "autobahn",
	}
}

func TestAutobahnFileConfig_EVMChainID(t *testing.T) {
	fc := validAutobahnFileConfig()
	require.NoError(t, json.Unmarshal([]byte(`{"evm_chain_id":713701}`), &fc))
	require.Equal(t, uint64(713701), fc.EVMChainID)
	require.NoError(t, fc.Validate())

	fc.EVMChainID = 0
	require.Error(t, fc.Validate())
}

func TestAutobahnFileConfig_ValidateMaxConcurrentCheckTx(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value utils.Option[uint64]
		ok    bool
	}{
		{"absent", utils.None[uint64](), true},
		{"one", utils.Some[uint64](1), true},
		{"max_int32", utils.Some[uint64](math.MaxInt32), true},
		{"zero", utils.Some[uint64](0), false},
		{"over_max_int32", utils.Some[uint64](math.MaxInt32 + 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := validAutobahnFileConfig()
			require.NoError(t, fc.Validate())
			fc.MaxConcurrentCheckTx = tc.value
			if tc.ok {
				require.NoError(t, fc.Validate())
			} else {
				require.Error(t, fc.Validate())
			}
		})
	}
}

func TestAutobahnFileConfig_IgnoresLegacyBlockDB(t *testing.T) {
	fc := validAutobahnFileConfig()
	require.NoError(t, json.Unmarshal([]byte(`{"block_db":{"retention":"30s","gc_period":"5s","write_cache_size":1048576}}`), &fc))
	require.NoError(t, fc.Validate())
}

func governedAutobahnFileConfig() AutobahnFileConfig {
	fc := validAutobahnFileConfig()
	second := fc.Validators[0]
	fc.Validators[0].EVMVoter = utils.Some(common.HexToAddress("0x01"))
	second.EVMVoter = utils.Some(common.HexToAddress("0x02"))
	fc.Validators = append(fc.Validators, second)
	fc.EVMGovernance = utils.Some(EVMGovernance{Params: NewEVMGovernanceParams(gov.DefaultParams()), StartingProposalID: 7})
	return fc
}

func TestAutobahnFileConfig_ValidateEVMGovernance(t *testing.T) {
	valid := governedAutobahnFileConfig()
	require.NoError(t, valid.Validate())
	for name, edit := range map[string]func(*AutobahnFileConfig){
		"voter without governance": func(fc *AutobahnFileConfig) { fc.EVMGovernance = utils.None[EVMGovernance]() },
		"missing voter":            func(fc *AutobahnFileConfig) { fc.Validators[1].EVMVoter = utils.None[common.Address]() },
		"zero voter":               func(fc *AutobahnFileConfig) { fc.Validators[1].EVMVoter = utils.Some(common.Address{}) },
		"shared voter":             func(fc *AutobahnFileConfig) { fc.Validators[1].EVMVoter = fc.Validators[0].EVMVoter },
		"invalid params": func(fc *AutobahnFileConfig) {
			g, _ := fc.EVMGovernance.Get()
			g.Params.VotingPeriod = 0
			fc.EVMGovernance = utils.Some(g)
		},
		"repeated applied upgrade": func(fc *AutobahnFileConfig) {
			g, _ := fc.EVMGovernance.Get()
			g.AppliedUpgrades = []string{"v6.7", "v6.8", "v6.7"}
			fc.EVMGovernance = utils.Some(g)
		},
		"empty applied upgrade": func(fc *AutobahnFileConfig) {
			g, _ := fc.EVMGovernance.Get()
			g.AppliedUpgrades = []string{""}
			fc.EVMGovernance = utils.Some(g)
		},
		"negative period": func(fc *AutobahnFileConfig) {
			g, _ := fc.EVMGovernance.Get()
			g.Params.MaxDepositPeriod = jsonutil.Duration(-time.Hour)
			fc.EVMGovernance = utils.Some(g)
		},
	} {
		fc := governedAutobahnFileConfig()
		edit(&fc)
		require.Error(t, fc.Validate(), name)
	}
}

func TestAutobahnFileConfig_EVMGovernanceJSON(t *testing.T) {
	plain, err := json.Marshal(validAutobahnFileConfig())
	require.NoError(t, err)
	require.NotContains(t, string(plain), "evm_governance")
	require.NotContains(t, string(plain), "evm_voter")

	want := governedAutobahnFileConfig()
	encoded, err := json.Marshal(want)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"starting_proposal_id":7`)
	require.Contains(t, string(encoded), `"voting_period":"48h0m0s"`)
	var got AutobahnFileConfig
	require.NoError(t, json.Unmarshal(encoded, &got))
	require.NoError(t, got.Validate())
	require.Equal(t, want.EVMGovernance, got.EVMGovernance)
	require.Equal(t, want.Validators[1].EVMVoter, got.Validators[1].EVMVoter)
}

func TestEVMGovernanceParams_PeriodsAreDurationStrings(t *testing.T) {
	var p EVMGovernanceParams
	require.NoError(t, json.Unmarshal([]byte(`{"voting_period":"1.5h","expedited_voting_period":"90s","max_deposit_period":"2h"}`), &p))
	require.Equal(t, 90*time.Minute, p.VotingPeriod.Duration())
	require.Equal(t, 90*time.Second, p.ExpeditedVotingPeriod.Duration())
	require.Equal(t, 2*time.Hour, p.MaxDepositPeriod.Duration())

	require.Error(t, json.Unmarshal([]byte(`{"voting_period":172800000000000}`), &p), "a bare number is not a duration")

	want := gov.DefaultParams()
	got, err := NewEVMGovernanceParams(want).Gov()
	require.NoError(t, err)
	require.Equal(t, want, got)
}

// testSei returns n SEI in wei.
func testSei(n int64) hexutil.U256 {
	return hexutil.U256(*new(uint256.Int).Mul(uint256.NewInt(uint64(n)), uint256.NewInt(1_000_000_000_000_000_000))) //nolint:gosec // test amounts are positive
}

// stakedAutobahnFileConfig is governedAutobahnFileConfig with evm_staking at
// its default params, and its two validators holding distinct keys and staking
// 30 and 20 SEI from operators 0xa1 and 0xa2.
func stakedAutobahnFileConfig() AutobahnFileConfig {
	fc := governedAutobahnFileConfig()
	for i := range fc.Validators {
		fc.Validators[i].ValidatorKey = atypes.SecretKeyFromED25519(ed25519.TestSecretKey([]byte{byte(i)})).Public()
		fc.Validators[i].EVMStake = utils.Some(EVMGenesisStake{
			Operator:          common.BigToAddress(big.NewInt(int64(0xa1 + i))),
			SelfDelegation:    testSei(int64(30 - 10*i)),
			MinSelfDelegation: testSei(1),
		})
	}
	fc.EVMStaking = utils.Some(EVMStaking{})
	return fc
}

// setEVMStake applies edit to validator i's evm_stake.
func setEVMStake(fc *AutobahnFileConfig, i int, edit func(*EVMGenesisStake)) {
	stake := fc.Validators[i].EVMStake.OrPanic("validator stakes")
	edit(&stake)
	fc.Validators[i].EVMStake = utils.Some(stake)
}

func TestAutobahnFileConfig_ValidateEVMStaking(t *testing.T) {
	valid := stakedAutobahnFileConfig()
	require.NoError(t, valid.Validate())

	for name, tc := range map[string]struct {
		edit func(*AutobahnFileConfig)
		want string
	}{
		"stake without staking": {func(fc *AutobahnFileConfig) { fc.EVMStaking = utils.None[EVMStaking]() }, "sets evm_stake without evm_staking"},
		"staking without governance": {func(fc *AutobahnFileConfig) {
			fc.EVMGovernance = utils.None[EVMGovernance]()
			for i := range fc.Validators {
				fc.Validators[i].EVMVoter = utils.None[common.Address]()
			}
		}, "needs evm_governance"},
		"missing stake": {func(fc *AutobahnFileConfig) { fc.Validators[1].EVMStake = utils.None[EVMGenesisStake]() }, "missing evm_stake"},
		// evm_voter votes until staking bonds its first set.
		"missing voter": {func(fc *AutobahnFileConfig) { fc.Validators[1].EVMVoter = utils.None[common.Address]() }, "missing evm_voter"},
		"no operator": {func(fc *AutobahnFileConfig) {
			setEVMStake(fc, 1, func(s *EVMGenesisStake) { s.Operator = common.Address{} })
		}, "operator is the zero address"},
		"no self-delegation": {func(fc *AutobahnFileConfig) {
			setEVMStake(fc, 1, func(s *EVMGenesisStake) { s.SelfDelegation = hexutil.U256{} })
		}, "self_delegation must be positive"},
		"no minimum self-delegation": {func(fc *AutobahnFileConfig) {
			setEVMStake(fc, 1, func(s *EVMGenesisStake) { s.MinSelfDelegation = hexutil.U256{} })
		}, "min_self_delegation must be positive"},
		"invalid params": {func(fc *AutobahnFileConfig) {
			params := NewEVMStakingParams(staking.DefaultParams())
			params.MaxEntries = 0
			fc.EVMStaking = utils.Some(EVMStaking{Params: utils.Some(params)})
		}, "max_entries"},
		"missing enforcement threshold": {func(fc *AutobahnFileConfig) {
			params := NewEVMStakingParams(staking.DefaultParams())
			params.MaxVotingPowerEnforcementThreshold = utils.None[hexutil.U256]()
			fc.EVMStaking = utils.Some(EVMStaking{Params: utils.Some(params)})
		}, "max_voting_power_enforcement_threshold is missing"},
		"negative unbonding time": {func(fc *AutobahnFileConfig) {
			params := NewEVMStakingParams(staking.DefaultParams())
			params.UnbondingTime = jsonutil.Duration(-time.Hour)
			fc.EVMStaking = utils.Some(EVMStaking{Params: utils.Some(params)})
		}, "unbonding_time"},
	} {
		t.Run(name, func(t *testing.T) {
			fc := stakedAutobahnFileConfig()
			tc.edit(&fc)
			require.ErrorContains(t, fc.Validate(), tc.want)
		})
	}
}

func TestEVMStakingParams_RoundTrip(t *testing.T) {
	want := staking.DefaultParams()
	got, err := NewEVMStakingParams(want).Staking()
	require.NoError(t, err)
	require.Equal(t, want, got)

	want.CreateValidatorEnabled = true
	got, err = NewEVMStakingParams(want).Staking()
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestAutobahnFileConfig_EVMStakingJSON(t *testing.T) {
	plain, err := json.Marshal(governedAutobahnFileConfig())
	require.NoError(t, err)
	require.NotContains(t, string(plain), "evm_staking")
	require.NotContains(t, string(plain), "evm_stake")

	want := stakedAutobahnFileConfig()
	want.EVMStaking = utils.Some(EVMStaking{Params: utils.Some(NewEVMStakingParams(staking.DefaultParams()))})
	encoded, err := json.Marshal(want)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"unbonding_time":"504h0m0s"`)
	require.Contains(t, string(encoded), `"self_delegation":"0x1a055690d9db80000"`)
	require.Contains(t, string(encoded), `"max_voting_power_ratio":"0x2c68af0bb140000"`)
	require.NotContains(t, string(encoded), "create_validator_enabled", "creation is off unless the config turns it on")
	var got AutobahnFileConfig
	require.NoError(t, json.Unmarshal(encoded, &got))
	require.NoError(t, got.Validate())
	require.Equal(t, want.EVMStaking, got.EVMStaking)
	require.Equal(t, want.Validators[1].EVMStake, got.Validators[1].EVMStake)

	params := `{"unbonding_time":"504h","max_validators":35,"max_entries":7,"max_voting_power_ratio":"0x2c68af0bb140000"`
	var unset AutobahnFileConfig
	require.NoError(t, json.Unmarshal([]byte(`{"evm_staking":{"params":`+params+`}}}`), &unset))
	_, err = unset.EVMStaking.OrPanic("evm_staking is set").Params.OrPanic("params are set").Staking()
	require.Error(t, err, "a params object without the enforcement threshold is refused")
	var zero AutobahnFileConfig
	require.NoError(t, json.Unmarshal([]byte(`{"evm_staking":{"params":`+params+`,"max_voting_power_enforcement_threshold":"0x0"}}}`), &zero))
	staked, err := zero.EVMStaking.OrPanic("evm_staking is set").Params.OrPanic("params are set").Staking()
	require.NoError(t, err)
	require.Equal(t, 0, staked.MaxVotingPowerEnforcementThreshold.Sign(), "a zero enforcement threshold is a threshold")
	require.False(t, staked.CreateValidatorEnabled, "an absent create_validator_enabled is off")
	var enabled AutobahnFileConfig
	require.NoError(t, json.Unmarshal([]byte(`{"evm_staking":{"params":`+params+`,"max_voting_power_enforcement_threshold":"0x0","create_validator_enabled":true}}}`), &enabled))
	staked, err = enabled.EVMStaking.OrPanic("evm_staking is set").Params.OrPanic("params are set").Staking()
	require.NoError(t, err)
	require.True(t, staked.CreateValidatorEnabled)

	var decimal AutobahnFileConfig
	require.Error(t, json.Unmarshal([]byte(`{"validators":[{"evm_stake":{"self_delegation":30000000000000000000}}]}`), &decimal), "an amount is a hex string")

	var defaulted AutobahnFileConfig
	require.NoError(t, json.Unmarshal([]byte(`{"evm_staking":{}}`), &defaulted))
	require.Equal(t, utils.Some(EVMStaking{}), defaulted.EVMStaking, "an empty evm_staking enables staking at its default params")
}

func TestAutobahnFileConfig_EVMAllocJSON(t *testing.T) {
	plain := validAutobahnFileConfig()
	require.Empty(t, plain.EVMGenesisAlloc())
	encoded, err := json.Marshal(plain)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "evm_alloc")

	addr := common.HexToAddress("0xa1")
	var got AutobahnFileConfig
	require.NoError(t, json.Unmarshal([]byte(`{"evm_alloc":{"`+addr.Hex()+`":"0xde0b6b3a7640000"}}`), &got))
	alloc := got.EVMGenesisAlloc()
	require.Equal(t, map[common.Address]evmonly.GenesisAccount{addr: {Balance: uint256.NewInt(1_000_000_000_000_000_000)}}, alloc)

	for _, balance := range []string{`"-0x1"`, `"0x1` + strings.Repeat("0", 64) + `"`, `1`} {
		require.Error(t, json.Unmarshal([]byte(`{"evm_alloc":{"`+addr.Hex()+`":`+balance+`}}`), &got), balance)
	}
}

func TestAutobahnFileConfig_LocalEVMRPC(t *testing.T) {
	fc := validAutobahnFileConfig()
	require.NoError(t, fc.Validate())
	fc.EVMRPC = utils.Some(URL{URL: &url.URL{Scheme: "ws", Host: "local.example:8546"}})
	require.NoError(t, fc.Validate())
	encoded, err := json.Marshal(fc)
	require.NoError(t, err)
	var wire map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &wire))
	require.Equal(t, `"ws://local.example:8546"`, string(wire["evmrpc"]))
	fc.EVMRPC = utils.Some(URL{URL: &url.URL{Scheme: "http", Host: "local.example:8545"}})
	require.Error(t, fc.Validate())
}

func TestAutobahnFileConfig_EVMAllocAccountObjects(t *testing.T) {
	addr, contract := common.HexToAddress("0xa1"), common.HexToAddress("0xc0")
	slot := common.BigToHash(big.NewInt(2))
	var got AutobahnFileConfig
	require.NoError(t, json.Unmarshal([]byte(`{"evm_alloc":{
		"`+addr.Hex()+`":{"balance":"0x3e8"},
		"`+contract.Hex()+`":{"nonce":"0x2","code":"0x6000f3","storage":{"`+slot.Hex()+`":"`+common.BigToHash(big.NewInt(1)).Hex()+`"}}
	}}`), &got))
	alloc := got.EVMAlloc
	require.Equal(t, map[common.Address]EVMGenesisAccount{
		addr: {Balance: utils.Some(hexutil.U256(*uint256.NewInt(1_000)))},
		contract: {
			Nonce:   2,
			Code:    []byte{0x60, 0x00, 0xf3},
			Storage: map[common.Hash]common.Hash{slot: common.BigToHash(big.NewInt(1))},
		},
	}, alloc)
	require.False(t, alloc[contract].Balance.IsPresent())

	require.Error(t, json.Unmarshal([]byte(`{"evm_alloc":{"`+addr.Hex()+`":{"balance":"0x1","privateKey":"0x01"}}}`), &got))
}

func TestAutobahnFileConfig_EVMAllocWritesAccountObjects(t *testing.T) {
	addr := common.HexToAddress("0xa1")
	var legacy AutobahnFileConfig
	require.NoError(t, json.Unmarshal([]byte(`{"evm_alloc":{"`+addr.Hex()+`":"0x3e8"}}`), &legacy))

	encoded, err := json.Marshal(legacy.EVMAlloc)
	require.NoError(t, err)
	require.JSONEq(t, `{"`+strings.ToLower(addr.Hex())+`":{"balance":"0x3e8"}}`, string(encoded))
}

// distributedAutobahnFileConfig is stakedAutobahnFileConfig with
// evm_distribution paying DAO 0xda0 and releasing 100 SEI over 2025.
func distributedAutobahnFileConfig() AutobahnFileConfig {
	fc := stakedAutobahnFileConfig()
	fc.EVMDistribution = utils.Some(EVMDistribution{
		DAOAddress: common.HexToAddress("0xda0"),
		TokenReleaseSchedule: []EVMReleasePeriod{{
			StartTime: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
			EndTime:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			Amount:    testSei(100),
		}},
	})
	return fc
}

// setEVMDistribution applies edit to fc's evm_distribution.
func setEVMDistribution(fc *AutobahnFileConfig, edit func(*EVMDistribution)) {
	d := fc.EVMDistribution.OrPanic("evm_distribution is set")
	edit(&d)
	fc.EVMDistribution = utils.Some(d)
}

func TestAutobahnFileConfig_ValidateEVMDistribution(t *testing.T) {
	valid := distributedAutobahnFileConfig()
	require.NoError(t, valid.Validate())

	for name, tc := range map[string]struct {
		edit func(*AutobahnFileConfig)
		want string
	}{
		"distribution without staking": {func(fc *AutobahnFileConfig) {
			fc.EVMStaking = utils.None[EVMStaking]()
			for i := range fc.Validators {
				fc.Validators[i].EVMStake = utils.None[EVMGenesisStake]()
			}
		}, "needs evm_staking"},
		"no DAO": {func(fc *AutobahnFileConfig) {
			setEVMDistribution(fc, func(d *EVMDistribution) { d.DAOAddress = common.Address{} })
		}, "daoaddress must not be the zero address"},
		"period before 1970": {func(fc *AutobahnFileConfig) {
			setEVMDistribution(fc, func(d *EVMDistribution) {
				d.TokenReleaseSchedule[0].StartTime = time.Date(1969, 12, 31, 0, 0, 0, 0, time.UTC)
			})
		}, "token_release_schedule[0]: start_time: 1969-12-31T00:00:00Z is outside 1970 to 2262"},
		"period after 2262": {func(fc *AutobahnFileConfig) {
			setEVMDistribution(fc, func(d *EVMDistribution) {
				d.TokenReleaseSchedule[0].EndTime = time.Date(2263, 1, 1, 0, 0, 0, 0, time.UTC)
			})
		}, "token_release_schedule[0]: end_time: 2263-01-01T00:00:00Z is outside 1970 to 2262"},
	} {
		t.Run(name, func(t *testing.T) {
			fc := distributedAutobahnFileConfig()
			tc.edit(&fc)
			require.ErrorContains(t, fc.Validate(), tc.want)
		})
	}
}

func TestEVMDistribution_Params(t *testing.T) {
	d := distributedAutobahnFileConfig().EVMDistribution.OrPanic("evm_distribution is set")
	dao := common.HexToAddress("0xda0")
	require.Equal(t, chainparams.Distribution{WithdrawAddrEnabled: true, DAOAddress: dao}, d.Params(), "withdraw addresses are on unless the config turns them off")
	d.WithdrawAddrEnabled = utils.Some(false)
	require.Equal(t, chainparams.Distribution{DAOAddress: dao}, d.Params())

	start, end, err := d.TokenReleaseSchedule[0].UnixNano()
	require.NoError(t, err)
	require.Equal(t, uint64(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()), start)
	require.Equal(t, uint64(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()), end)
}

func TestAutobahnFileConfig_EVMDistributionJSON(t *testing.T) {
	plain, err := json.Marshal(stakedAutobahnFileConfig())
	require.NoError(t, err)
	require.NotContains(t, string(plain), "evm_distribution")

	want := distributedAutobahnFileConfig()
	encoded, err := json.Marshal(want)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"dao_address":"0x0000000000000000000000000000000000000da0"`)
	require.Contains(t, string(encoded), `"start_time":"2025-01-01T00:00:00Z"`)
	require.Contains(t, string(encoded), `"amount":"0x56bc75e2d63100000"`)
	require.NotContains(t, string(encoded), "withdraw_addr_enabled", "withdraw addresses are on unless the config turns them off")
	var got AutobahnFileConfig
	require.NoError(t, json.Unmarshal(encoded, &got))
	require.NoError(t, got.Validate())
	require.Equal(t, want.EVMDistribution, got.EVMDistribution)

	var off AutobahnFileConfig
	require.NoError(t, json.Unmarshal([]byte(`{"evm_distribution":{"dao_address":"0x0000000000000000000000000000000000000da0","withdraw_addr_enabled":false}}`), &off))
	require.Equal(t, utils.Some(EVMDistribution{DAOAddress: common.HexToAddress("0xda0"), WithdrawAddrEnabled: utils.Some(false)}), off.EVMDistribution)
}
