package types

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestAutobahnParamsValidate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		timeout  time.Duration
		interval time.Duration
		valid    bool
	}{
		{"zero interval", time.Second, 0, false},
		{"zero timeout", 0, 0, false},
		{"negative timeout", -time.Second, 0, false},
		{"negative interval", time.Second, -time.Nanosecond, false},
		{"interval below timeout", time.Second, 500 * time.Millisecond, true},
		{"interval equals timeout", time.Second, time.Second, false},
		{"interval above timeout", time.Second, 2 * time.Second, false},
		{"subsecond timeout", 500 * time.Millisecond, 250 * time.Millisecond, true},
		{"just short enough", time.Second, time.Second - time.Nanosecond, true},
		{"just too long", time.Second, time.Second + time.Nanosecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := AutobahnParams{ViewTimeout: utils.Some(jsonutil.Duration(tc.timeout)), RoadInterval: utils.Some(jsonutil.Duration(tc.interval))}
			doc := &GenesisDoc{ChainID: "test-chain", Autobahn: utils.Some(params)}
			if !tc.valid {
				require.Error(t, params.Validate())
				require.Error(t, doc.ValidateAndComplete())
				return
			}
			require.NoError(t, params.Validate())
			require.NoError(t, doc.ValidateAndComplete())
			data, err := json.Marshal(doc)
			require.NoError(t, err)
			decoded, err := GenesisDocFromJSON(data)
			require.NoError(t, err)
			require.Equal(t, utils.Some(params), decoded.Autobahn)
		})
	}
}

func TestAutobahnParamsPartialJSON(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want AutobahnParams
	}{
		{"empty", `{}`, AutobahnParams{}},
		{"evm chain id only", `{"evm_chain_id":"713700"}`, AutobahnParams{EVMChainID: utils.Some(jsonutil.Uint64(713700))}},
		{"epoch only", `{"epoch_length":"3"}`, AutobahnParams{EpochLength: utils.Some(jsonutil.Uint64(3))}},
		{"view only", `{"view_timeout":"3s"}`, AutobahnParams{ViewTimeout: utils.Some(jsonutil.Duration(3 * time.Second))}},
		{"road only", `{"road_interval":"500ms"}`, AutobahnParams{RoadInterval: utils.Some(jsonutil.Duration(500 * time.Millisecond))}},
		{"range cap only", `{"lane_range_cap":"7"}`, AutobahnParams{LaneRangeCap: utils.Some(jsonutil.Uint64(7))}},
		{"buffer cap only", `{"lane_buffer_cap":"90"}`, AutobahnParams{LaneBufferCap: utils.Some(jsonutil.Uint64(90))}},
		{"deprecated intervals ignored", `{"min_road_block_interval":"-1s","lane_block_interval":"0s"}`, AutobahnParams{MinRoadBlockInterval: utils.Some(jsonutil.Duration(-time.Second)), LaneBlockInterval: utils.Some(jsonutil.Duration(0))}},
		{"null fields", `{"road_interval":null,"lane_range_cap":null,"lane_buffer_cap":null}`, AutobahnParams{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := GenesisDocFromJSON([]byte(`{"chain_id":"test-chain","autobahn":` + tc.raw + `}`))
			require.NoError(t, err)
			params := doc.Autobahn.OrPanic("params")
			require.Equal(t, tc.want, params)
			require.NoError(t, doc.ValidateAndComplete())
			encoded, err := json.Marshal(doc)
			require.NoError(t, err)
			decoded, err := GenesisDocFromJSON(encoded)
			require.NoError(t, err)
			require.Equal(t, doc.Autobahn, decoded.Autobahn)
		})
	}
}

func TestAutobahnParamsInvalidOverrides(t *testing.T) {
	for _, raw := range []string{
		`{"view_timeout":"0s"}`,
		`{"evm_chain_id":"0"}`,
		`{"evm_chain_id":"-1"}`,
		`{"evm_chain_id":713700}`,
		`{"view_timeout":"100ms","road_interval":"100ms"}`,
		`{"road_interval":"-1ns"}`,
		`{"epoch_length":"0"}`,
		`{"epoch_length":"-1"}`,
		`{"epoch_length":"18446744073709551616"}`,
		`{"epoch_length":0}`,
		`{"epoch_length":-1}`,
		`{"road_interval":"0s"}`,
		`{"lane_range_cap":"0"}`,
		`{"lane_buffer_cap":"0"}`,
		`{"lane_buffer_cap":"9","lane_range_cap":"10"}`,
		fmt.Sprintf(`{"lane_range_cap":"%d"}`, atypes.MaxLaneRangeCap+1),
		`{"lane_buffer_cap":"18446744073709551615"}`,
		`{"view_timeout":1500000000}`,
		`{"min_road_block_interval":200000000}`,
		`{"epoch_length":3}`,
		`{"lane_block_interval":150000000}`,
	} {
		t.Run(raw, func(t *testing.T) {
			_, err := GenesisDocFromJSON([]byte(`{"chain_id":"test-chain","autobahn":` + raw + `}`))
			require.Error(t, err)
		})
	}
}

func TestAutobahnParamsIntervalEncoding(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params AutobahnParams
		want   string
	}{
		{"unset fields are omitted", AutobahnParams{}, `{}`},
		{"road override", AutobahnParams{MinRoadBlockInterval: utils.Some(jsonutil.Duration(200 * time.Millisecond))}, `{"min_road_block_interval":"200ms"}`},
		{"explicit zero is retained", AutobahnParams{MinRoadBlockInterval: utils.Some(jsonutil.Duration(0))}, `{"min_road_block_interval":"0s"}`},
		{"all overrides", AutobahnParams{ViewTimeout: utils.Some(jsonutil.Duration(1500 * time.Millisecond)), MinRoadBlockInterval: utils.Some(jsonutil.Duration(500 * time.Millisecond)), EpochLength: utils.Some(jsonutil.Uint64(108000)), LaneBlockInterval: utils.Some(jsonutil.Duration(150 * time.Millisecond))}, `{"view_timeout":"1.5s","epoch_length":"108000","min_road_block_interval":"500ms","lane_block_interval":"150ms"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(tc.params)
			require.NoError(t, err)
			require.Equal(t, tc.want, string(encoded))
			var decoded AutobahnParams
			require.NoError(t, json.Unmarshal(encoded, &decoded))
			require.Equal(t, tc.params, decoded)
		})
	}
}

func TestAutobahnParamsJSONUpdates(t *testing.T) {
	params := AutobahnParams{RoadInterval: utils.Some(jsonutil.Duration(500 * time.Millisecond))}
	require.NoError(t, json.Unmarshal([]byte(`{"epoch_length":"3"}`), &params))
	require.Equal(t, utils.Some(jsonutil.Duration(500*time.Millisecond)), params.RoadInterval)
	require.Equal(t, utils.Some(jsonutil.Uint64(3)), params.EpochLength)
	require.NoError(t, json.Unmarshal([]byte(`{"road_interval":null}`), &params))
	require.False(t, params.RoadInterval.IsPresent())
	require.Equal(t, utils.Some(jsonutil.Uint64(3)), params.EpochLength)
}

func TestAutobahnParamsOverrides(t *testing.T) {
	var params AutobahnParams
	require.NoError(t, json.Unmarshal([]byte(`{"epoch_length":"3","view_timeout":"3s","road_interval":"75ms","lane_range_cap":"7","lane_buffer_cap":"19","max_gas":"200000000","max_gas_wanted":"80000000","max_txs":"500"}`), &params))
	epochParams, err := params.GetEpochParams()
	require.NoError(t, err)
	require.Equal(t, atypes.EpochParamsBuilder{
		EpochLength:   3,
		ViewTimeout:   3 * time.Second,
		RoadInterval:  75 * time.Millisecond,
		LaneRangeCap:  7,
		LaneBufferCap: 19,
		MaxGas:        200_000_000,
		MaxGasWanted:  80_000_000,
		MaxTxs:        500,
	}, epochParams.ToBuilder())
}

func TestGenesisPreservesAbsentAutobahn(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"omitted", `{"chain_id":"test-chain"}`},
		{"null", `{"chain_id":"test-chain","autobahn":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := GenesisDocFromJSON([]byte(tc.raw))
			require.NoError(t, err)
			require.False(t, doc.Autobahn.IsPresent())
			require.NoError(t, doc.ValidateAndComplete())
			require.False(t, doc.Autobahn.IsPresent())
			data, err := json.Marshal(doc)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &fields))
			_, present := fields["autobahn"]
			require.False(t, present)
		})
	}
}

func TestGenesisAutobahnGasFallback(t *testing.T) {
	defaults := atypes.DefaultEpochParams()

	t.Run("falls back to consensus_params.block", func(t *testing.T) {
		cp := DefaultConsensusParams()
		cp.Block.MaxGas = 42_000_000
		cp.Block.MaxGasWanted = 21_000_000
		doc := &GenesisDoc{ChainID: "test-chain", ConsensusParams: cp}
		ep, err := doc.GetAutobahn().GetEpochParams()
		require.NoError(t, err)
		require.Equal(t, uint64(42_000_000), ep.MaxGas())
		require.Equal(t, uint64(21_000_000), ep.MaxGasWanted())
		require.Equal(t, defaults.MaxTxs(), ep.MaxTxs())
	})

	t.Run("maps -1 to MaxUint64", func(t *testing.T) {
		cp := DefaultConsensusParams()
		cp.Block.MaxGas = -1
		cp.Block.MaxGasWanted = -1
		doc := &GenesisDoc{ChainID: "test-chain", ConsensusParams: cp}
		ep, err := doc.GetAutobahn().GetEpochParams()
		require.NoError(t, err)
		require.Equal(t, utils.Max[uint64](), ep.MaxGas())
		require.Equal(t, utils.Max[uint64](), ep.MaxGasWanted())
	})

	t.Run("autobahn overrides consensus_params.block", func(t *testing.T) {
		cp := DefaultConsensusParams()
		cp.Block.MaxGas = 42_000_000
		cp.Block.MaxGasWanted = 21_000_000
		doc := &GenesisDoc{
			ChainID:         "test-chain",
			ConsensusParams: cp,
			Autobahn: utils.Some(AutobahnParams{
				MaxGas:       utils.Some(jsonutil.Uint64(99_000_000)),
				MaxGasWanted: utils.Some(jsonutil.Uint64(55_000_000)),
			}),
		}
		ep, err := doc.GetAutobahn().GetEpochParams()
		require.NoError(t, err)
		require.Equal(t, uint64(99_000_000), ep.MaxGas())
		require.Equal(t, uint64(55_000_000), ep.MaxGasWanted())
	})

	t.Run("zero consensus_params.block falls back to defaults", func(t *testing.T) {
		cp := DefaultConsensusParams()
		cp.Block.MaxGas = 0
		cp.Block.MaxGasWanted = 0
		doc := &GenesisDoc{ChainID: "test-chain", ConsensusParams: cp}
		ep, err := doc.GetAutobahn().GetEpochParams()
		require.NoError(t, err)
		require.Equal(t, defaults.MaxGas(), ep.MaxGas())
		require.Equal(t, defaults.MaxGasWanted(), ep.MaxGasWanted())
	})
}
func TestAutobahnParamsGetEVMChainID(t *testing.T) {
	_, err := (AutobahnParams{}).GetEVMChainID()
	require.Error(t, err)

	_, err = (AutobahnParams{EVMChainID: utils.Some(jsonutil.Uint64(0))}).GetEVMChainID()
	require.Error(t, err)

	id, err := (AutobahnParams{EVMChainID: utils.Some(jsonutil.Uint64(713700))}).GetEVMChainID()
	require.NoError(t, err)
	require.Equal(t, uint64(713700), id)
}

func TestAutobahnParamsEVMAllocJSON(t *testing.T) {
	encoded, err := json.Marshal(AutobahnParams{})
	require.NoError(t, err)
	require.False(t, strings.Contains(string(encoded), "evm_alloc"))

	addr := common.HexToAddress("0xa1")
	doc, err := GenesisDocFromJSON([]byte(`{"chain_id":"test-chain","autobahn":{"evm_alloc":{"` + addr.Hex() + `":"0xde0b6b3a7640000"}}}`))
	require.NoError(t, err)
	require.Equal(t, map[common.Address]EVMGenesisAccount{
		addr: {Balance: utils.Some(hexutil.U256(*uint256.NewInt(1_000_000_000_000_000_000)))},
	}, doc.GetAutobahn().EVMAlloc)

	for _, balance := range []string{`"-0x1"`, `"0x1` + strings.Repeat("0", 64) + `"`, `1`} {
		_, err := GenesisDocFromJSON([]byte(`{"chain_id":"test-chain","autobahn":{"evm_alloc":{"` + addr.Hex() + `":` + balance + `}}}`))
		require.Error(t, err)
	}
}

func TestAutobahnParamsEVMAllocAccountObjects(t *testing.T) {
	addr, contract := common.HexToAddress("0xa1"), common.HexToAddress("0xc0")
	slot := common.BigToHash(big.NewInt(2))
	doc, err := GenesisDocFromJSON([]byte(`{"chain_id":"test-chain","autobahn":{"evm_alloc":{
		"` + addr.Hex() + `":{"balance":"0x3e8"},
		"` + contract.Hex() + `":{"nonce":"0x2","code":"0x6000f3","storage":{"` + slot.Hex() + `":"` + common.BigToHash(big.NewInt(1)).Hex() + `"}}
	}}}`))
	require.NoError(t, err)
	alloc := doc.GetAutobahn().EVMAlloc
	require.Equal(t, map[common.Address]EVMGenesisAccount{
		addr: {Balance: utils.Some(hexutil.U256(*uint256.NewInt(1_000)))},
		contract: {
			Nonce:   2,
			Code:    []byte{0x60, 0x00, 0xf3},
			Storage: map[common.Hash]common.Hash{slot: common.BigToHash(big.NewInt(1))},
		},
	}, alloc)
	require.False(t, alloc[contract].Balance.IsPresent())

	_, err = GenesisDocFromJSON([]byte(`{"chain_id":"test-chain","autobahn":{"evm_alloc":{"` + addr.Hex() + `":{"balance":"0x1","privateKey":"0x01"}}}}`))
	require.Error(t, err)
}

func TestAutobahnParamsEVMAllocWritesAccountObjects(t *testing.T) {
	addr := common.HexToAddress("0xa1")
	var legacy AutobahnParams
	require.NoError(t, json.Unmarshal([]byte(`{"evm_alloc":{"`+addr.Hex()+`":"0x3e8"}}`), &legacy))

	encoded, err := json.Marshal(legacy.EVMAlloc)
	require.NoError(t, err)
	require.Equal(t, `{"`+strings.ToLower(addr.Hex())+`":{"balance":"0x3e8"}}`, string(encoded))
}

func TestAutobahnParamsValidatorsJSONAndValidate(t *testing.T) {
	rng := utils.TestRng()
	first := atypes.GenSecretKey(rng).Public()
	second := atypes.GenSecretKey(rng).Public()

	encoded, err := json.Marshal(AutobahnParams{})
	require.NoError(t, err)
	require.False(t, strings.Contains(string(encoded), "validators"))

	raw := fmt.Sprintf(`{"chain_id":"test-chain","autobahn":{"validators":[{"validator_key":%q},{"validator_key":%q}]}}`, first.String(), second.String())
	doc, err := GenesisDocFromJSON([]byte(raw))
	require.NoError(t, err)
	require.Equal(t, []AutobahnGenesisValidator{{ValidatorKey: first}, {ValidatorKey: second}}, doc.GetAutobahn().Validators)
	require.NoError(t, doc.ValidateAndComplete())

	roundtrip, err := json.Marshal(doc)
	require.NoError(t, err)
	decoded, err := GenesisDocFromJSON(roundtrip)
	require.NoError(t, err)
	require.Equal(t, doc.Autobahn, decoded.Autobahn)

	for _, bad := range []string{
		`{"validators":[{"validator_key":"bad-key"}]}`,
		`{"validators":[{}]}`,
		fmt.Sprintf(`{"validators":[{"validator_key":%q}]}`, (atypes.PublicKey{}).String()),
		fmt.Sprintf(`{"validators":[{"validator_key":%q},{"validator_key":%q}]}`, first.String(), first.String()),
	} {
		t.Run(bad, func(t *testing.T) {
			_, err := GenesisDocFromJSON([]byte(`{"chain_id":"test-chain","autobahn":` + bad + `}`))
			require.Error(t, err)
		})
	}
}

// testSei returns n SEI in wei.
func testSei(n int64) hexutil.U256 {
	return hexutil.U256(*new(uint256.Int).Mul(uint256.NewInt(uint64(n)), uint256.NewInt(1_000_000_000_000_000_000))) //nolint:gosec // test amounts are positive
}

func governedAutobahnParams() AutobahnParams {
	return AutobahnParams{
		Validators: []AutobahnGenesisValidator{
			{
				ValidatorKey: atypes.TestSecretKey(atypes.NodeID([]byte{0})).Public(),
				EVMVoter:     utils.Some(common.HexToAddress("0x01")),
			},
			{
				ValidatorKey: atypes.TestSecretKey(atypes.NodeID([]byte{1})).Public(),
				EVMVoter:     utils.Some(common.HexToAddress("0x02")),
			},
		},
		EVMGovernance: utils.Some(EVMGovernance{Params: NewEVMGovernanceParams(gov.DefaultParams()), StartingProposalID: 7}),
	}
}

func TestAutobahnParams_ValidateEVMGovernance(t *testing.T) {
	valid := governedAutobahnParams()
	require.NoError(t, valid.Validate())
	for name, edit := range map[string]func(*AutobahnParams){
		"voter without governance": func(p *AutobahnParams) { p.EVMGovernance = utils.None[EVMGovernance]() },
		"governance without validators": func(p *AutobahnParams) {
			p.Validators = nil
		},
		"missing voter": func(p *AutobahnParams) { p.Validators[1].EVMVoter = utils.None[common.Address]() },
		"zero voter":    func(p *AutobahnParams) { p.Validators[1].EVMVoter = utils.Some(common.Address{}) },
		"shared voter":  func(p *AutobahnParams) { p.Validators[1].EVMVoter = p.Validators[0].EVMVoter },
		"invalid params": func(p *AutobahnParams) {
			g, _ := p.EVMGovernance.Get()
			g.Params.VotingPeriod = 0
			p.EVMGovernance = utils.Some(g)
		},
		"repeated applied upgrade": func(p *AutobahnParams) {
			g, _ := p.EVMGovernance.Get()
			g.AppliedUpgrades = []string{"v6.7", "v6.8", "v6.7"}
			p.EVMGovernance = utils.Some(g)
		},
		"empty applied upgrade": func(p *AutobahnParams) {
			g, _ := p.EVMGovernance.Get()
			g.AppliedUpgrades = []string{""}
			p.EVMGovernance = utils.Some(g)
		},
		"negative period": func(p *AutobahnParams) {
			g, _ := p.EVMGovernance.Get()
			g.Params.MaxDepositPeriod = jsonutil.Duration(-time.Hour)
			p.EVMGovernance = utils.Some(g)
		},
	} {
		p := governedAutobahnParams()
		edit(&p)
		require.Error(t, p.Validate(), name)
	}
}

func TestAutobahnParams_EVMGovernanceJSON(t *testing.T) {
	plain, err := json.Marshal(AutobahnParams{
		Validators: []AutobahnGenesisValidator{{ValidatorKey: atypes.TestSecretKey(atypes.NodeID([]byte{0})).Public()}},
	})
	require.NoError(t, err)
	require.NotContains(t, string(plain), "evm_governance")
	require.NotContains(t, string(plain), "evm_voter")

	want := governedAutobahnParams()
	encoded, err := json.Marshal(want)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"starting_proposal_id":7`)
	require.Contains(t, string(encoded), `"voting_period":"48h0m0s"`)
	var got AutobahnParams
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

// stakedAutobahnParams is governedAutobahnParams with evm_staking at its
// default params, and its two validators staking 30 and 20 SEI from operators
// 0xa1 and 0xa2.
func stakedAutobahnParams() AutobahnParams {
	p := governedAutobahnParams()
	for i := range p.Validators {
		p.Validators[i].EVMStake = utils.Some(EVMGenesisStake{
			Operator:          common.BigToAddress(big.NewInt(int64(0xa1 + i))),
			SelfDelegation:    testSei(int64(30 - 10*i)),
			MinSelfDelegation: testSei(1),
		})
	}
	p.EVMStaking = utils.Some(EVMStaking{})
	return p
}

// setEVMStake applies edit to validator i's evm_stake.
func setEVMStake(p *AutobahnParams, i int, edit func(*EVMGenesisStake)) {
	stake := p.Validators[i].EVMStake.OrPanic("validator stakes")
	edit(&stake)
	p.Validators[i].EVMStake = utils.Some(stake)
}

func TestAutobahnParams_ValidateEVMStaking(t *testing.T) {
	valid := stakedAutobahnParams()
	require.NoError(t, valid.Validate())

	for name, tc := range map[string]struct {
		edit func(*AutobahnParams)
		want string
	}{
		"stake without staking": {func(p *AutobahnParams) { p.EVMStaking = utils.None[EVMStaking]() }, "sets evm_stake without evm_staking"},
		"staking without governance": {func(p *AutobahnParams) {
			p.EVMGovernance = utils.None[EVMGovernance]()
			for i := range p.Validators {
				p.Validators[i].EVMVoter = utils.None[common.Address]()
			}
		}, "needs evm_governance"},
		"missing stake": {func(p *AutobahnParams) { p.Validators[1].EVMStake = utils.None[EVMGenesisStake]() }, "missing evm_stake"},
		// evm_voter votes until staking bonds its first set.
		"missing voter": {func(p *AutobahnParams) { p.Validators[1].EVMVoter = utils.None[common.Address]() }, "missing evm_voter"},
		"no operator": {func(p *AutobahnParams) {
			setEVMStake(p, 1, func(s *EVMGenesisStake) { s.Operator = common.Address{} })
		}, "operator is the zero address"},
		"no self-delegation": {func(p *AutobahnParams) {
			setEVMStake(p, 1, func(s *EVMGenesisStake) { s.SelfDelegation = hexutil.U256{} })
		}, "self_delegation must be positive"},
		"no minimum self-delegation": {func(p *AutobahnParams) {
			setEVMStake(p, 1, func(s *EVMGenesisStake) { s.MinSelfDelegation = hexutil.U256{} })
		}, "min_self_delegation must be positive"},
		"invalid params": {func(p *AutobahnParams) {
			params := NewEVMStakingParams(staking.DefaultParams())
			params.MaxEntries = 0
			p.EVMStaking = utils.Some(EVMStaking{Params: utils.Some(params)})
		}, "max_entries"},
		"missing enforcement threshold": {func(p *AutobahnParams) {
			params := NewEVMStakingParams(staking.DefaultParams())
			params.MaxVotingPowerEnforcementThreshold = utils.None[hexutil.U256]()
			p.EVMStaking = utils.Some(EVMStaking{Params: utils.Some(params)})
		}, "max_voting_power_enforcement_threshold is missing"},
		"negative unbonding time": {func(p *AutobahnParams) {
			params := NewEVMStakingParams(staking.DefaultParams())
			params.UnbondingTime = jsonutil.Duration(-time.Hour)
			p.EVMStaking = utils.Some(EVMStaking{Params: utils.Some(params)})
		}, "unbonding_time"},
	} {
		t.Run(name, func(t *testing.T) {
			p := stakedAutobahnParams()
			tc.edit(&p)
			require.ErrorContains(t, p.Validate(), tc.want)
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

func TestAutobahnParams_EVMStakingJSON(t *testing.T) {
	plain, err := json.Marshal(governedAutobahnParams())
	require.NoError(t, err)
	require.NotContains(t, string(plain), "evm_staking")
	require.NotContains(t, string(plain), "evm_stake")

	want := stakedAutobahnParams()
	want.EVMStaking = utils.Some(EVMStaking{Params: utils.Some(NewEVMStakingParams(staking.DefaultParams()))})
	encoded, err := json.Marshal(want)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"unbonding_time":"504h0m0s"`)
	require.Contains(t, string(encoded), `"self_delegation":"0x1a055690d9db80000"`)
	require.Contains(t, string(encoded), `"max_voting_power_ratio":"0x2c68af0bb140000"`)
	require.NotContains(t, string(encoded), "create_validator_enabled", "creation is off unless the genesis turns it on")
	var got AutobahnParams
	require.NoError(t, json.Unmarshal(encoded, &got))
	require.NoError(t, got.Validate())
	require.Equal(t, want.EVMStaking, got.EVMStaking)
	require.Equal(t, want.Validators[1].EVMStake, got.Validators[1].EVMStake)

	params := `{"unbonding_time":"504h","max_validators":35,"max_entries":7,"max_voting_power_ratio":"0x2c68af0bb140000"`
	var unset AutobahnParams
	require.NoError(t, json.Unmarshal([]byte(`{"evm_staking":{"params":`+params+`}}}`), &unset))
	_, err = unset.EVMStaking.OrPanic("evm_staking is set").Params.OrPanic("params are set").Staking()
	require.Error(t, err, "a params object without the enforcement threshold is refused")
	var zero AutobahnParams
	require.NoError(t, json.Unmarshal([]byte(`{"evm_staking":{"params":`+params+`,"max_voting_power_enforcement_threshold":"0x0"}}}`), &zero))
	staked, err := zero.EVMStaking.OrPanic("evm_staking is set").Params.OrPanic("params are set").Staking()
	require.NoError(t, err)
	require.Equal(t, 0, staked.MaxVotingPowerEnforcementThreshold.Sign(), "a zero enforcement threshold is a threshold")
	require.False(t, staked.CreateValidatorEnabled, "an absent create_validator_enabled is off")
	var enabled AutobahnParams
	require.NoError(t, json.Unmarshal([]byte(`{"evm_staking":{"params":`+params+`,"max_voting_power_enforcement_threshold":"0x0","create_validator_enabled":true}}}`), &enabled))
	staked, err = enabled.EVMStaking.OrPanic("evm_staking is set").Params.OrPanic("params are set").Staking()
	require.NoError(t, err)
	require.True(t, staked.CreateValidatorEnabled)

	var decimal AutobahnParams
	require.Error(t, json.Unmarshal([]byte(`{"validators":[{"evm_stake":{"self_delegation":30000000000000000000}}]}`), &decimal), "an amount is a hex string")

	var defaulted AutobahnParams
	require.NoError(t, json.Unmarshal([]byte(`{"evm_staking":{}}`), &defaulted))
	require.Equal(t, utils.Some(EVMStaking{}), defaulted.EVMStaking, "an empty evm_staking enables staking at its default params")
}

// distributedAutobahnParams is stakedAutobahnParams with evm_distribution
// paying DAO 0xda0 and releasing 100 SEI over 2025.
func distributedAutobahnParams() AutobahnParams {
	p := stakedAutobahnParams()
	p.EVMDistribution = utils.Some(EVMDistribution{
		DAOAddress: common.HexToAddress("0xda0"),
		TokenReleaseSchedule: []EVMReleasePeriod{{
			StartTime: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
			EndTime:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			Amount:    testSei(100),
		}},
	})
	return p
}

// setEVMDistribution applies edit to p's evm_distribution.
func setEVMDistribution(p *AutobahnParams, edit func(*EVMDistribution)) {
	d := p.EVMDistribution.OrPanic("evm_distribution is set")
	edit(&d)
	p.EVMDistribution = utils.Some(d)
}

func TestAutobahnParams_ValidateEVMDistribution(t *testing.T) {
	valid := distributedAutobahnParams()
	require.NoError(t, valid.Validate())

	for name, tc := range map[string]struct {
		edit func(*AutobahnParams)
		want string
	}{
		"distribution without staking": {func(p *AutobahnParams) {
			p.EVMStaking = utils.None[EVMStaking]()
			for i := range p.Validators {
				p.Validators[i].EVMStake = utils.None[EVMGenesisStake]()
			}
		}, "needs evm_staking"},
		"no DAO": {func(p *AutobahnParams) {
			setEVMDistribution(p, func(d *EVMDistribution) { d.DAOAddress = common.Address{} })
		}, "daoaddress must not be the zero address"},
		"period before 1970": {func(p *AutobahnParams) {
			setEVMDistribution(p, func(d *EVMDistribution) {
				d.TokenReleaseSchedule[0].StartTime = time.Date(1969, 12, 31, 0, 0, 0, 0, time.UTC)
			})
		}, "token_release_schedule[0]: start_time: 1969-12-31T00:00:00Z is outside 1970 to 2262"},
		"period after 2262": {func(p *AutobahnParams) {
			setEVMDistribution(p, func(d *EVMDistribution) {
				d.TokenReleaseSchedule[0].EndTime = time.Date(2263, 1, 1, 0, 0, 0, 0, time.UTC)
			})
		}, "token_release_schedule[0]: end_time: 2263-01-01T00:00:00Z is outside 1970 to 2262"},
	} {
		t.Run(name, func(t *testing.T) {
			p := distributedAutobahnParams()
			tc.edit(&p)
			require.ErrorContains(t, p.Validate(), tc.want)
		})
	}
}

func TestEVMDistribution_Params(t *testing.T) {
	d := distributedAutobahnParams().EVMDistribution.OrPanic("evm_distribution is set")
	dao := common.HexToAddress("0xda0")
	require.Equal(t, chainparams.Distribution{WithdrawAddrEnabled: true, DAOAddress: dao}, d.Params(), "withdraw addresses are on unless the genesis turns them off")
	d.WithdrawAddrEnabled = utils.Some(false)
	require.Equal(t, chainparams.Distribution{DAOAddress: dao}, d.Params())

	start, end, err := d.TokenReleaseSchedule[0].UnixNano()
	require.NoError(t, err)
	require.Equal(t, uint64(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()), start)
	require.Equal(t, uint64(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()), end)
}

func TestAutobahnParams_EVMDistributionJSON(t *testing.T) {
	plain, err := json.Marshal(stakedAutobahnParams())
	require.NoError(t, err)
	require.NotContains(t, string(plain), "evm_distribution")

	want := distributedAutobahnParams()
	encoded, err := json.Marshal(want)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"dao_address":"0x0000000000000000000000000000000000000da0"`)
	require.Contains(t, string(encoded), `"start_time":"2025-01-01T00:00:00Z"`)
	require.Contains(t, string(encoded), `"amount":"0x56bc75e2d63100000"`)
	require.NotContains(t, string(encoded), "withdraw_addr_enabled", "withdraw addresses are on unless the genesis turns them off")
	var got AutobahnParams
	require.NoError(t, json.Unmarshal(encoded, &got))
	require.NoError(t, got.Validate())
	require.Equal(t, want.EVMDistribution, got.EVMDistribution)

	var off AutobahnParams
	require.NoError(t, json.Unmarshal([]byte(`{"evm_distribution":{"dao_address":"0x0000000000000000000000000000000000000da0","withdraw_addr_enabled":false}}`), &off))
	require.Equal(t, utils.Some(EVMDistribution{DAOAddress: common.HexToAddress("0xda0"), WithdrawAddrEnabled: utils.Some(false)}), off.EVMDistribution)
}
