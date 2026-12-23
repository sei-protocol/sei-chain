package cli_test

import (
	"bytes"
	"path/filepath"
	"testing"

	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	pvm "github.com/sei-protocol/sei-chain/sei-tendermint/privval"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/types/module/testutil"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/client/cli"
)

// saveKeyFile writes a new validator key file of keyType in dir and returns its path.
func saveKeyFile(t *testing.T, dir, name, keyType string) string {
	t.Helper()
	path := filepath.Join(dir, name+".json")
	pv, err := pvm.GenFilePV(path, filepath.Join(dir, name+"-state.json"), tmcrypto.KeyType(keyType))
	require.NoError(t, err)
	require.NoError(t, pv.Key.Save())
	return path
}

// pubKeyJSON returns the --pubkey value for the key in keyFile.
func pubKeyJSON(t *testing.T, keyFile string) string {
	t.Helper()
	key, err := pvm.LoadFilePVKey(keyFile)
	require.NoError(t, err)
	pk, err := cryptocodec.FromTmPubKeyInterface(key.PubKey)
	require.NoError(t, err)
	bz, err := testutil.MakeTestEncodingConfig(staking.AppModuleBasic{}).Codec.MarshalInterfaceJSON(pk)
	require.NoError(t, err)
	return string(bz)
}

func TestConsKeyCmdErrors(t *testing.T) {
	dir := t.TempDir()
	keyFile := saveKeyFile(t, dir, "next", string(tmcrypto.KeyTypeMLDSA65))
	activeFile := saveKeyFile(t, dir, "active", string(tmcrypto.KeyTypeEd25519))
	otherFile := saveKeyFile(t, dir, "other", string(tmcrypto.KeyTypeMLDSA65))
	missing := filepath.Join(dir, "missing.json")
	consAddr := sdk.ConsAddress(bytes.Repeat([]byte{3}, 20)).String()
	createArgs := []string{
		"--pubkey", pubKeyJSON(t, keyFile), "--amount", "1000usei", "--moniker", "validator",
		"--commission-rate", "0.1", "--commission-max-rate", "0.2", "--commission-max-change-rate", "0.01",
		"--min-self-delegation", "1",
	}

	for name, tc := range map[string]struct {
		cmd  func() *cobra.Command
		args []string
		want string
	}{
		"commit: missing key file": {cli.NewCommitConsPubKeyCmd,
			[]string{"--key-file", missing, "--active-key-file", activeFile, "--key-sequence", "0"}, "--key-file"},
		"commit: missing active key file": {cli.NewCommitConsPubKeyCmd,
			[]string{"--key-file", keyFile, "--active-key-file", missing, "--key-sequence", "0"}, "--active-key-file"},
		"commit: bad validator": {cli.NewCommitConsPubKeyCmd,
			[]string{"--key-file", keyFile, "--active-key-file", activeFile, "--key-sequence", "0", "--validator", "bad"}, "--validator"},
		"commit: sequence needs a node": {cli.NewCommitConsPubKeyCmd,
			[]string{"--key-file", keyFile, "--active-key-file", activeFile}, "reading the key operation sequence"},
		"decommit: bad cons address": {cli.NewDecommitConsPubKeyCmd,
			[]string{"--cons-address", "bad", "--active-key-file", activeFile, "--key-sequence", "0"}, "--cons-address"},
		"decommit: commitment needs a node": {cli.NewDecommitConsPubKeyCmd,
			[]string{"--cons-address", consAddr, "--active-key-file", activeFile, "--key-sequence", "0"}, "reading the commitment"},
		"decommit: missing key file": {cli.NewDecommitConsPubKeyCmd,
			[]string{"--key-file", missing, "--active-key-file", activeFile, "--key-sequence", "0"}, "--key-file"},
		"decommit: missing active key file": {cli.NewDecommitConsPubKeyCmd,
			[]string{"--key-file", keyFile, "--active-key-file", missing, "--key-sequence", "0"}, "--active-key-file"},
		"decommit: sequence needs a node": {cli.NewDecommitConsPubKeyCmd,
			[]string{"--key-file", keyFile, "--active-key-file", activeFile}, "reading the key operation sequence"},
		"activate: missing key file": {cli.NewActivateConsPubKeyCmd,
			[]string{"--key-file", missing, "--active-cons-address", consAddr, "--key-sequence", "0"}, "--key-file"},
		"activate: bad active cons address": {cli.NewActivateConsPubKeyCmd,
			[]string{"--key-file", keyFile, "--active-cons-address", "bad", "--key-sequence", "0"}, "--active-cons-address"},
		"activate: active key needs a node": {cli.NewActivateConsPubKeyCmd,
			[]string{"--key-file", keyFile, "--key-sequence", "0"}, "reading the validator"},
		"create-validator: proof needs a key file": {cli.NewCreateValidatorCmd,
			createArgs, "needs its validator key file"},
		"create-validator: key file holds another key": {cli.NewCreateValidatorCmd,
			append([]string{"--key-file", otherFile, "--key-sequence", "0"}, createArgs...), "holds a different key"},
		"create-validator: missing key file": {cli.NewCreateValidatorCmd,
			append([]string{"--key-file", missing, "--key-sequence", "0"}, createArgs...), missing},
		"create-validator: sequence needs a node": {cli.NewCreateValidatorCmd,
			append([]string{"--key-file", keyFile}, createArgs...), "reading the key operation sequence"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := executeGenerateOnly(t, tc.cmd(), tc.args...)
			require.ErrorContains(t, err, tc.want)
		})
	}
}
