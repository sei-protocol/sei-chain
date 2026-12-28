package commands

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/app/upgradenames"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func runGenAutobahnGenesis(t *testing.T, args ...string) (types.AutobahnParams, error) {
	t.Helper()
	output := filepath.Join(t.TempDir(), "autobahn_genesis.json")
	cmd := MakeGenAutobahnGenesisCommand()
	cmd.SetArgs(append([]string{"--output", output}, args...))
	if err := cmd.Execute(); err != nil {
		return types.AutobahnParams{}, err
	}
	data, err := os.ReadFile(output) //nolint:gosec // G304: test temp path
	require.NoError(t, err)
	var params types.AutobahnParams
	require.NoError(t, json.Unmarshal(data, &params))
	return params, nil
}

func TestGenAutobahnGenesisWithEVMGovernance(t *testing.T) {
	voters := []string{"0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"}
	params, err := runGenAutobahnGenesis(t,
		"--evm-governance-voting-period", "40s",
		"--evm-governance-starting-proposal-id", "500",
		genNodeDir(t, "node0", voters[0]), genNodeDir(t, "node1", voters[1]))
	require.NoError(t, err)

	governance, ok := params.EVMGovernance.Get()
	require.True(t, ok)
	require.Equal(t, 40*time.Second, governance.Params.VotingPeriod.Duration())
	require.Equal(t, 40*time.Second, governance.Params.MaxDepositPeriod.Duration())
	require.Equal(t, 20*time.Second, governance.Params.ExpeditedVotingPeriod.Duration())
	require.Equal(t, uint64(500), governance.StartingProposalID)
	require.Equal(t, upgradenames.Giga(), governance.AppliedUpgrades)
	for i, v := range params.Validators {
		voter, ok := v.EVMVoter.Get()
		require.True(t, ok)
		require.Equal(t, common.HexToAddress(voters[i]), voter)
	}
	require.NoError(t, params.Validate())
}

func TestGenAutobahnGenesisWithoutEVMGovernance(t *testing.T) {
	params, err := runGenAutobahnGenesis(t, genNodeDir(t, "node0", "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266"))
	require.NoError(t, err)
	require.False(t, params.EVMGovernance.IsPresent())
	require.False(t, params.Validators[0].EVMVoter.IsPresent(), "evm_voter.txt is ignored without governance")
}

func TestGenAutobahnGenesisRejectsBadFlags(t *testing.T) {
	for name, args := range map[string][]string{
		"missing voter file": {"--evm-governance-voting-period", "40s", genNodeDir(t, "node0", "")},
		"bad voter":          {"--evm-governance-voting-period", "40s", genNodeDir(t, "node0", "not-an-address")},
		"shared voter": {"--evm-governance-voting-period", "40s",
			genNodeDir(t, "node0", "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266"),
			genNodeDir(t, "node1", "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266")},
		"period below two":      {"--evm-governance-voting-period", "1s", genNodeDir(t, "node0", "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266")},
		"start without enabled": {"--evm-governance-starting-proposal-id", "5", genNodeDir(t, "node0", "")},
	} {
		_, err := runGenAutobahnGenesis(t, args...)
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

func TestGenAutobahnGenesisWithEVMStaking(t *testing.T) {
	voters := []string{"0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8"}
	operators := []string{"0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC", "0x90F79bf6EB2c4f870365E785982E1f101E93b906"}
	params, err := runGenAutobahnGenesis(t,
		"--evm-governance-voting-period", "40s",
		"--evm-staking-self-delegation-sei", "25",
		genStakingNodeDir(t, "node0", voters[0], operators[0]), genStakingNodeDir(t, "node1", voters[1], operators[1]))
	require.NoError(t, err)

	require.Equal(t, utils.Some(types.EVMStaking{}), params.EVMStaking, "staking runs at its default params")
	for i, v := range params.Validators {
		require.Equal(t, utils.Some(types.EVMGenesisStake{
			Operator:          common.HexToAddress(operators[i]),
			SelfDelegation:    hexutil.U256(*new(uint256.Int).Mul(uint256.NewInt(25), uint256.NewInt(1e18))),
			MinSelfDelegation: hexutil.U256(*uint256.NewInt(1e18)),
		}), v.EVMStake)
	}
	require.NoError(t, params.Validate())
}

func TestGenAutobahnGenesisWithoutEVMStaking(t *testing.T) {
	params, err := runGenAutobahnGenesis(t, "--evm-governance-voting-period", "40s",
		genStakingNodeDir(t, "node0", "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266", "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC"))
	require.NoError(t, err)
	require.False(t, params.EVMStaking.IsPresent())
	require.False(t, params.Validators[0].EVMStake.IsPresent(), "evm_stake_operator.txt is ignored without staking")
}

func TestGenAutobahnGenesisRejectsBadStakingFlags(t *testing.T) {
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
			_, err := runGenAutobahnGenesis(t, tc.args...)
			require.ErrorContains(t, err, tc.want)
		})
	}
}
