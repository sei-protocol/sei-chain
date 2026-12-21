package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strconv"
	"testing"

	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	pvm "github.com/sei-protocol/sei-chain/sei-tendermint/privval"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client/flags"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/types/module/testutil"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/client/cli"
)

// generatedGasLimit runs cmd with args and --generate-only from an address, and
// returns the gas limit of the transaction it prints.
func generatedGasLimit(t *testing.T, cmd *cobra.Command, args ...string) uint64 {
	t.Helper()
	encCfg := testutil.MakeTestEncodingConfig(staking.AppModuleBasic{})
	var out bytes.Buffer
	clientCtx := client.Context{}.
		WithCodec(encCfg.Codec).
		WithInterfaceRegistry(encCfg.InterfaceRegistry).
		WithTxConfig(encCfg.TxConfig).
		WithLegacyAmino(encCfg.Amino).
		WithChainID("test-chain").
		WithKeyringDir(t.TempDir()).
		WithOutput(&out)
	cmd.SetContext(context.WithValue(context.Background(), client.ClientContextKey, &clientCtx))
	from := sdk.AccAddress(bytes.Repeat([]byte{1}, 20)).String()
	cmd.SetArgs(append(args,
		"--"+flags.FlagFrom, from,
		"--"+flags.FlagGenerateOnly,
		"--"+flags.FlagKeyringBackend, "test",
	))
	cmd.SetOut(&out)
	require.NoError(t, cmd.Execute())

	var tx struct {
		AuthInfo struct {
			Fee struct {
				GasLimit string `json:"gas_limit"`
			} `json:"fee"`
		} `json:"auth_info"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &tx), out.String())
	gas, err := strconv.ParseUint(tx.AuthInfo.Fee.GasLimit, 10, 64)
	require.NoError(t, err, out.String())
	return gas
}

func TestConsKeyCmdsUseTheConsKeyGasDefault(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "priv_validator_key_next.json")
	pv, err := pvm.GenFilePV(keyFile, filepath.Join(dir, "state.json"), tmcrypto.KeyTypeMLDSA65)
	require.NoError(t, err)
	require.NoError(t, pv.Key.Save())
	activeFile := filepath.Join(dir, "priv_validator_key.json")
	active, err := pvm.GenFilePV(activeFile, filepath.Join(dir, "state.json"), tmcrypto.KeyTypeEd25519)
	require.NoError(t, err)
	require.NoError(t, active.Key.Save())
	keyOp := []string{"--key-file", keyFile, "--key-sequence", "0"}

	for name, newCmd := range map[string]struct {
		cmd  func() *cobra.Command
		args []string
	}{
		"commit":   {cli.NewCommitConsPubKeyCmd, append([]string{"--active-key-file", activeFile}, keyOp...)},
		"decommit": {cli.NewDecommitConsPubKeyCmd, append([]string{"--active-key-file", activeFile}, keyOp...)},
		"activate": {cli.NewActivateConsPubKeyCmd, append([]string{"--active-cons-address", sdk.ConsAddress(bytes.Repeat([]byte{3}, 20)).String()}, keyOp...)},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, cli.DefaultConsKeyGas, generatedGasLimit(t, newCmd.cmd(), newCmd.args...))
			require.Equal(t, uint64(123456),
				generatedGasLimit(t, newCmd.cmd(), append(newCmd.args, "--"+flags.FlagGas, "123456")...))
		})
	}
}

func TestDelegateCmdKeepsTheGeneralGasDefault(t *testing.T) {
	val := sdk.ValAddress(bytes.Repeat([]byte{2}, 20)).String()
	require.Equal(t, uint64(flags.DefaultGasLimit),
		generatedGasLimit(t, cli.NewDelegateCmd(), val, "1000usei"))
}
