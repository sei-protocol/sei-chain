package cli_test

import (
	"encoding/json"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"

	"github.com/sei-protocol/sei-chain/sei-cosmos/client/flags"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/client/cli"
)

// newKeyTransitionCmd returns the key transition proposal command with the
// transaction flags the gov submit-proposal command gives its subcommands.
func newKeyTransitionCmd() *cobra.Command {
	cmd := cli.NewSubmitKeyTransitionProposalCmd()
	flags.AddTxFlagsToCmd(cmd)
	return cmd
}

// submittedKeyTransition runs the key transition proposal command with args and
// returns the proposal content it prints.
func submittedKeyTransition(t *testing.T, args ...string) map[string]any {
	t.Helper()
	out, err := executeGenerateOnly(t, newKeyTransitionCmd(),
		append([]string{"--title", "Retire ed25519", "--description", "description", "--deposit", "10usei"}, args...)...)
	require.NoError(t, err)
	var tx struct {
		Body struct {
			Messages []struct {
				Content map[string]any `json:"content"`
			} `json:"messages"`
		} `json:"body"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &tx), out)
	require.Len(t, tx.Body.Messages, 1)
	return tx.Body.Messages[0].Content
}

func TestSubmitKeyTransitionProposalCmd(t *testing.T) {
	content := submittedKeyTransition(t, "--pub-key-types", string(tmcrypto.KeyTypeEd25519)+","+string(tmcrypto.KeyTypeMLDSA44),
		"--switch-time", "2027-03-01T00:00:00Z")
	require.Equal(t, []any{string(tmcrypto.KeyTypeEd25519), string(tmcrypto.KeyTypeMLDSA44)}, content["pub_key_types"])
	require.Equal(t, "2027-03-01T00:00:00Z", content["switch_time"])

	withdrawal := submittedKeyTransition(t, "--withdraw")
	require.Empty(t, withdrawal["pub_key_types"])
}

func TestSubmitKeyTransitionProposalCmdErrors(t *testing.T) {
	base := []string{"--title", "Retire ed25519", "--description", "description", "--deposit", "10usei"}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"bad switch time":       {[]string{"--pub-key-types", string(tmcrypto.KeyTypeMLDSA44), "--switch-time", "tomorrow"}, "--switch-time"},
		"withdraw with types":   {[]string{"--withdraw", "--pub-key-types", string(tmcrypto.KeyTypeMLDSA44)}, "--withdraw takes no --pub-key-types"},
		"bad deposit":           {[]string{"--withdraw", "--deposit", "ten"}, "ten"},
		"invalid key type list": {[]string{"--pub-key-types", "rsa", "--switch-time", "2027-03-01T00:00:00Z"}, "rsa"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := executeGenerateOnly(t, newKeyTransitionCmd(), append(base, tc.args...)...)
			require.ErrorContains(t, err, tc.want)
		})
	}
}
