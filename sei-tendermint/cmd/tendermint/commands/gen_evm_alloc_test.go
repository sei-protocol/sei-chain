package commands

import (
	"bytes"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/sei-tendermint/cmd/tendermint/commands/preinstalls"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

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

func TestGenEVMAllocWritesToStdoutWhenOutputOmitted(t *testing.T) {
	var stdout bytes.Buffer
	cmd := MakeGenEVMAllocCommand()
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--evm-chain-id", "713700", "--evm-alloc", genFundedAlloc(t), "--evm-preinstalls", preinstalls.None})
	require.NoError(t, cmd.Execute())
	var alloc map[common.Address]types.EVMGenesisAccount
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &alloc))
	require.Len(t, alloc, 1)
	require.True(t, alloc[genFunder].Balance.IsPresent())
}

func TestGenEVMAllocRejectsMissingChainID(t *testing.T) {
	cmd := MakeGenEVMAllocCommand()
	cmd.SetArgs([]string{"--evm-alloc", genFundedAlloc(t)})
	require.Error(t, cmd.Execute())
}
