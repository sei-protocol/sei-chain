package commands

import (
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"

	"github.com/sei-protocol/sei-chain/app/upgradenames"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/cmd/tendermint/commands/preinstalls"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// genNodeDir writes the files gen-autobahn-config reads for one node, plus
// evm_voter.txt when voter is set.
func genNodeDir(t *testing.T, name string, voter string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	valKey, err := atypes.TestSecretKey(atypes.NodeID(name)).Public().MarshalText()
	require.NoError(t, err)
	nodeKey, err := atypes.NodeSecretKeyFromED25519(ed25519.TestSecretKey([]byte(name))).Public().MarshalText()
	require.NoError(t, err)
	files := map[string]string{
		"validator_pubkey.txt": string(valKey),
		"node_pubkey.txt":      string(nodeKey),
		"autobahn_address.txt": "127.0.0.1:26656",
	}
	if voter != "" {
		files["evm_voter.txt"] = voter + "\n"
	}
	for file, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600))
	}
	return dir
}

func runGenAutobahnConfig(t *testing.T, args ...string) (config.AutobahnFileConfig, error) {
	t.Helper()
	output := filepath.Join(t.TempDir(), "autobahn.json")
	cmd := MakeGenAutobahnConfigCommand()
	cmd.SetArgs(append([]string{"--output", output}, args...))
	if err := cmd.Execute(); err != nil {
		return config.AutobahnFileConfig{}, err
	}
	data, err := os.ReadFile(output) //nolint:gosec // G304: test temp path
	require.NoError(t, err)
	var cfg config.AutobahnFileConfig
	require.NoError(t, json.Unmarshal(data, &cfg))
	return cfg, nil
}

func TestGenAutobahnConfigWithEVMGovernance(t *testing.T) {
	voters := []string{"0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"}
	cfg, err := runGenAutobahnConfig(t,
		"--evm-governance-voting-period", "40s",
		"--evm-governance-starting-proposal-id", "500",
		genNodeDir(t, "node0", voters[0]), genNodeDir(t, "node1", voters[1]))
	require.NoError(t, err)

	governance, ok := cfg.EVMGovernance.Get()
	require.True(t, ok)
	require.Equal(t, 40*time.Second, governance.Params.VotingPeriod.Duration())
	require.Equal(t, 40*time.Second, governance.Params.MaxDepositPeriod.Duration())
	require.Equal(t, 20*time.Second, governance.Params.ExpeditedVotingPeriod.Duration())
	require.Equal(t, uint64(500), governance.StartingProposalID)
	require.Equal(t, upgradenames.Giga(), governance.AppliedUpgrades)
	for i, v := range cfg.Validators {
		voter, ok := v.EVMVoter.Get()
		require.True(t, ok)
		require.Equal(t, common.HexToAddress(voters[i]), voter)
	}
	require.NoError(t, cfg.Validate())
}

func TestGenAutobahnConfigWithoutEVMGovernance(t *testing.T) {
	cfg, err := runGenAutobahnConfig(t, genNodeDir(t, "node0", "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266"))
	require.NoError(t, err)
	require.False(t, cfg.EVMGovernance.IsPresent())
	require.False(t, cfg.Validators[0].EVMVoter.IsPresent(), "evm_voter.txt is ignored without governance")
}

func TestGenAutobahnConfigRejectsBadFlags(t *testing.T) {
	for name, args := range map[string][]string{
		"missing voter file": {"--evm-governance-voting-period", "40s", genNodeDir(t, "node0", "")},
		"bad voter":          {"--evm-governance-voting-period", "40s", genNodeDir(t, "node0", "not-an-address")},
		"shared voter": {"--evm-governance-voting-period", "40s",
			genNodeDir(t, "node0", "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266"),
			genNodeDir(t, "node1", "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266")},
		"period below two":      {"--evm-governance-voting-period", "1s", genNodeDir(t, "node0", "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266")},
		"start without enabled": {"--evm-governance-starting-proposal-id", "5", genNodeDir(t, "node0", "")},
	} {
		_, err := runGenAutobahnConfig(t, args...)
		require.Error(t, err, name)
	}
}

// genStakingNodeDir is genNodeDir with voter and, when operator is set, an
// evm_stake_operator.txt holding it.
func genStakingNodeDir(t *testing.T, name, voter, operator string) string {
	t.Helper()
	dir := genNodeDir(t, name, voter)
	if operator != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "evm_stake_operator.txt"), []byte(operator+"\n"), 0o600))
	}
	return dir
}

func TestGenAutobahnConfigWithEVMStaking(t *testing.T) {
	voters := []string{"0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"}
	operators := []string{"0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC", "0x90F79bf6EB2c4f870365E785982E1f101E93b906"}
	cfg, err := runGenAutobahnConfig(t,
		"--evm-governance-voting-period", "40s",
		"--evm-staking-self-delegation-sei", "25",
		genStakingNodeDir(t, "node0", voters[0], operators[0]), genStakingNodeDir(t, "node1", voters[1], operators[1]))
	require.NoError(t, err)

	require.Equal(t, utils.Some(config.EVMStaking{}), cfg.EVMStaking, "staking runs at its default params")
	for i, v := range cfg.Validators {
		require.Equal(t, utils.Some(config.EVMGenesisStake{
			Operator:          common.HexToAddress(operators[i]),
			SelfDelegation:    hexutil.U256(*new(uint256.Int).Mul(uint256.NewInt(25), uint256.NewInt(1e18))),
			MinSelfDelegation: hexutil.U256(*uint256.NewInt(1e18)),
		}), v.EVMStake)
	}
	require.NoError(t, cfg.Validate())
}

func TestGenAutobahnConfigWithoutEVMStaking(t *testing.T) {
	cfg, err := runGenAutobahnConfig(t, "--evm-governance-voting-period", "40s",
		genStakingNodeDir(t, "node0", "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266", "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC"))
	require.NoError(t, err)
	require.False(t, cfg.EVMStaking.IsPresent())
	require.False(t, cfg.Validators[0].EVMStake.IsPresent(), "evm_stake_operator.txt is ignored without staking")
}

func TestGenAutobahnConfigRejectsBadStakingFlags(t *testing.T) {
	const voter, operator = "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266", "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC"
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"missing operator file": {[]string{"--evm-governance-voting-period", "40s", "--evm-staking-self-delegation-sei", "25",
			genStakingNodeDir(t, "node0", voter, "")}, "evm_stake_operator.txt"},
		"bad operator": {[]string{"--evm-governance-voting-period", "40s", "--evm-staking-self-delegation-sei", "25",
			genStakingNodeDir(t, "node0", voter, "not-an-address")}, "is not an address"},
		"staking without governance": {[]string{"--evm-staking-self-delegation-sei", "25",
			genStakingNodeDir(t, "node0", "", operator)}, "needs evm_governance"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := runGenAutobahnConfig(t, tc.args...)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestGenAutobahnConfigLocalEVMRPC(t *testing.T) {
	cfg, err := runGenAutobahnConfig(t, "--evmrpc", "ws://local.example:8546", genNodeDir(t, "node0", ""))
	require.NoError(t, err)
	endpoint, ok := cfg.EVMRPC.Get()
	require.True(t, ok)
	require.Equal(t, "ws://local.example:8546", endpoint.String())
}

var genFunder = common.HexToAddress("0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266")

// writeGenAlloc writes body to an --evm-alloc file and returns its path.
func writeGenAlloc(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "alloc.json")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func genFundedAlloc(t *testing.T) string {
	t.Helper()
	return writeGenAlloc(t, `{"`+genFunder.Hex()+`":"0xde0b6b3a7640000"}`)
}

func runGenEVMAlloc(t *testing.T, args ...string) (map[common.Address]types.EVMGenesisAccount, error) {
	t.Helper()
	output := filepath.Join(t.TempDir(), "evm_alloc.json")
	cmd := MakeGenEVMAllocCommand()
	cmd.SetArgs(append([]string{"--output", output, "--evm-chain-id", "713700"}, args...))
	if err := cmd.Execute(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(output) //nolint:gosec // G304: test temp path
	require.NoError(t, err)
	var alloc map[common.Address]types.EVMGenesisAccount
	require.NoError(t, json.Unmarshal(data, &alloc))
	return alloc, nil
}

func TestGenEVMAllocPreinstallsFullWhenTheAllocFunds(t *testing.T) {
	alloc, err := runGenEVMAlloc(t, "--evm-alloc", genFundedAlloc(t))
	require.NoError(t, err)

	full, err := preinstalls.Accounts(preinstalls.Full, big.NewInt(713700))
	require.NoError(t, err)
	require.Len(t, alloc, len(full)+1)
	require.True(t, alloc[genFunder].Balance.IsPresent())
	for _, want := range full {
		got := alloc[want.Address]
		require.Equal(t, want.Code, []byte(got.Code), want.Name)
		require.Equal(t, want.Nonce, uint64(got.Nonce), want.Name)
		require.Equal(t, len(want.Storage), len(got.Storage), want.Name)
		require.False(t, got.Balance.IsPresent(), want.Name)
	}
}

func TestGenEVMAllocPreinstallsNoneKeepsTheAllocAlone(t *testing.T) {
	alloc, err := runGenEVMAlloc(t, "--evm-alloc", genFundedAlloc(t), "--evm-preinstalls", preinstalls.None)
	require.NoError(t, err)
	require.Len(t, alloc, 1)
}

func TestGenEVMAllocRefusesABadAllocOrLevel(t *testing.T) {
	for name, args := range map[string][]string{
		"no alloc":            {"--evm-alloc", ""},
		"alloc without funds": {"--evm-alloc", writeGenAlloc(t, `{"0x00000000000000000000000000000000000000c0":{"code":"0x00"}}`), "--evm-preinstalls", preinstalls.None},
		"empty alloc":         {"--evm-alloc", writeGenAlloc(t, `{}`)},
		"null alloc":          {"--evm-alloc", writeGenAlloc(t, `null`)},
		"preinstall address":  {"--evm-alloc", writeGenAlloc(t, `{"`+genFunder.Hex()+`":"0x1","0x4e59b44847b379578588920cA78FbF26c0B4956C":"0x1"}`)},
		"unknown level":       {"--evm-alloc", genFundedAlloc(t), "--evm-preinstalls", "everything"},
		"missing file":        {"--evm-alloc", filepath.Join(t.TempDir(), "missing.json")},
	} {
		_, err := runGenEVMAlloc(t, args...)
		require.Error(t, err, name)
	}
}

func TestGenEVMAllocWritesAccountObjects(t *testing.T) {
	output := filepath.Join(t.TempDir(), "evm_alloc.json")
	cmd := MakeGenEVMAllocCommand()
	cmd.SetArgs([]string{"--output", output, "--evm-chain-id", "713700", "--evm-alloc", genFundedAlloc(t), "--evm-preinstalls", preinstalls.None})
	require.NoError(t, cmd.Execute())
	data, err := os.ReadFile(output) //nolint:gosec // G304: test temp path
	require.NoError(t, err)
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &raw))
	require.JSONEq(t, `{"balance":"0xde0b6b3a7640000"}`, string(raw[strings.ToLower(genFunder.Hex())]))
}

func TestGenEVMAllocUpdatesGenesisInPlace(t *testing.T) {
	genesisPath := filepath.Join(t.TempDir(), "genesis.json")
	cp := types.DefaultConsensusParams()
	cp.Block.MaxGasWanted = 70_000_000
	initial := &types.GenesisDoc{
		ChainID:         "test-chain",
		InitialHeight:   1,
		ConsensusParams: cp,
		AppState:        json.RawMessage(`{"kept":true}`),
		Autobahn: utils.Some(types.AutobahnParams{
			EVMChainID:  utils.Some(jsonutil.Uint64(713700)),
			EpochLength: utils.Some(jsonutil.Uint64(5)),
		}),
	}
	require.NoError(t, initial.SaveAs(genesisPath))

	// A mismatched --evm-chain-id is rejected without modifying genesis.
	mismatch := MakeGenEVMAllocCommand()
	mismatch.SetArgs([]string{"--genesis", genesisPath, "--evm-chain-id", "713701", "--evm-alloc", genFundedAlloc(t), "--evm-preinstalls", preinstalls.None})
	require.Error(t, mismatch.Execute())

	// Omitting --evm-chain-id defaults to genesis.json's autobahn.evm_chain_id.
	cmd := MakeGenEVMAllocCommand()
	cmd.SetArgs([]string{"--genesis", genesisPath, "--evm-alloc", genFundedAlloc(t), "--evm-preinstalls", preinstalls.None})
	require.NoError(t, cmd.Execute())

	got, err := types.GenesisDocFromFile(genesisPath)
	require.NoError(t, err)
	var appState map[string]bool
	require.NoError(t, json.Unmarshal(got.AppState, &appState))
	require.Equal(t, map[string]bool{"kept": true}, appState)
	require.Equal(t, int64(70_000_000), got.ConsensusParams.Block.MaxGasWanted)
	require.Equal(t, utils.Some(jsonutil.Uint64(713700)), got.GetAutobahn().EVMChainID)
	require.Equal(t, utils.Some(jsonutil.Uint64(5)), got.GetAutobahn().EpochLength)
	require.Len(t, got.GetAutobahn().EVMAlloc, 1)
	require.True(t, got.GetAutobahn().EVMAlloc[genFunder].Balance.IsPresent())
}

func TestGenEVMAllocRejectsBadFlags(t *testing.T) {
	for name, args := range map[string][]string{
		"neither destination": {"--evm-chain-id", "713700", "--evm-alloc", genFundedAlloc(t)},
		"both destinations":   {"--genesis", filepath.Join(t.TempDir(), "g.json"), "--output", filepath.Join(t.TempDir(), "o.json"), "--evm-chain-id", "713700", "--evm-alloc", genFundedAlloc(t)},
		"missing chain id":    {"--output", filepath.Join(t.TempDir(), "o.json"), "--evm-alloc", genFundedAlloc(t)},
	} {
		cmd := MakeGenEVMAllocCommand()
		cmd.SetArgs(args)
		require.Error(t, cmd.Execute(), name)
	}
}
