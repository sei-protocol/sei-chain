package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strconv"
	"testing"

	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	pvm "github.com/sei-protocol/sei-chain/sei-tendermint/privval"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client/flags"
	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/types/module/testutil"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/gov"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/client/cli"
)

// executeGenerateOnly runs cmd with args and --generate-only from an address,
// and returns what it prints.
func executeGenerateOnly(t *testing.T, cmd *cobra.Command, args ...string) (string, error) {
	t.Helper()
	encCfg := testutil.MakeTestEncodingConfig(staking.AppModuleBasic{}, gov.NewAppModuleBasic())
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
	cmd.SetErr(io.Discard)
	err := cmd.Execute()
	return out.String(), err
}

// generatedGasLimit runs cmd with args and --generate-only from an address, and
// returns the gas limit of the transaction it prints.
func generatedGasLimit(t *testing.T, cmd *cobra.Command, args ...string) uint64 {
	t.Helper()
	out, err := executeGenerateOnly(t, cmd, args...)
	require.NoError(t, err)

	var tx struct {
		AuthInfo struct {
			Fee struct {
				GasLimit string `json:"gas_limit"`
			} `json:"fee"`
		} `json:"auth_info"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &tx), out)
	gas, err := strconv.ParseUint(tx.AuthInfo.Fee.GasLimit, 10, 64)
	require.NoError(t, err, out)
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

func TestCreateValidatorCmdGasDefault(t *testing.T) {
	dir := t.TempDir()
	cdc := testutil.MakeTestEncodingConfig(staking.AppModuleBasic{}).Codec
	createArgs := func(keyType string) []string {
		keyFile := filepath.Join(dir, keyType+".json")
		pv, err := pvm.GenFilePV(keyFile, filepath.Join(dir, keyType+"-state.json"), tmcrypto.KeyType(keyType))
		require.NoError(t, err)
		require.NoError(t, pv.Key.Save())
		pk, err := cryptocodec.FromTmPubKeyInterface(pv.Key.PubKey)
		require.NoError(t, err)
		pkJSON, err := cdc.MarshalInterfaceJSON(pk)
		require.NoError(t, err)
		return []string{
			"--pubkey", string(pkJSON), "--amount", "1000usei", "--moniker", "validator",
			"--commission-rate", "0.1", "--commission-max-rate", "0.2", "--commission-max-change-rate", "0.01",
			"--min-self-delegation", "1", "--key-file", keyFile, "--key-sequence", "0",
		}
	}

	pq := createArgs(string(tmcrypto.KeyTypeMLDSA65))
	require.Equal(t, cli.DefaultConsKeyGas, generatedGasLimit(t, cli.NewCreateValidatorCmd(), pq...))
	require.Equal(t, uint64(123456), generatedGasLimit(t, cli.NewCreateValidatorCmd(), append(pq, "--"+flags.FlagGas, "123456")...))
	ed25519 := createArgs(string(tmcrypto.KeyTypeEd25519))
	require.Equal(t, uint64(flags.DefaultGasLimit), generatedGasLimit(t, cli.NewCreateValidatorCmd(), ed25519[:len(ed25519)-4]...),
		"without a key file the general default applies")
}

func TestDelegateCmdKeepsTheGeneralGasDefault(t *testing.T) {
	val := sdk.ValAddress(bytes.Repeat([]byte{2}, 20)).String()
	require.Equal(t, uint64(flags.DefaultGasLimit),
		generatedGasLimit(t, cli.NewDelegateCmd(), val, "1000usei"))
}
