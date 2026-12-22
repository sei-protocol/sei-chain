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
