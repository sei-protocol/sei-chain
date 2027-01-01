package server

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	"github.com/sei-protocol/sei-chain/sei-cosmos/types/module/testutil"
	tmconfig "github.com/sei-protocol/sei-chain/sei-tendermint/config"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	pvm "github.com/sei-protocol/sei-chain/sei-tendermint/privval"
)

func TestPromoteNextValidatorKeyKeepsTheReplacedKey(t *testing.T) {
	cfg := tmconfig.TestConfig().SetRoot(t.TempDir())
	keyFile := cfg.PrivValidator.KeyFile()
	require.NoError(t, os.MkdirAll(filepath.Dir(keyFile), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Dir(cfg.PrivValidator.StateFile()), 0o700))
	pv, err := pvm.GenFilePV(keyFile, cfg.PrivValidator.StateFile(), tmcrypto.KeyTypeEd25519)
	require.NoError(t, err)
	require.NoError(t, pv.Save())
	next, err := pvm.GenNextFilePVKey(keyFile, tmcrypto.KeyTypeMLDSA44)
	require.NoError(t, err)

	cmd := PromoteNextValidatorKeyCmd()
	cmd.SetArgs([]string{})
	require.NoError(t, cmd.ExecuteContext(context.WithValue(context.Background(), ServerContextKey, &Context{Config: cfg})))

	key, err := pvm.LoadFilePVKey(keyFile)
	require.NoError(t, err)
	require.Equal(t, next.Address, key.Address)
	prev, err := pvm.LoadFilePVKey(pvm.PrevKeyFilePath(keyFile))
	require.NoError(t, err)
	require.Equal(t, pv.Key.Address, prev.Address)
	_, err = os.Stat(pvm.NextKeyFilePath(keyFile))
	require.ErrorIs(t, err, os.ErrNotExist)
	pubKey, err := os.ReadFile(filepath.Join(filepath.Dir(keyFile), "validator_pubkey.txt"))
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("validator:%s", next.PubKey), string(pubKey))
}

func TestPromoteNextValidatorKeyKeepsAnEarlierReplacedKey(t *testing.T) {
	cfg := tmconfig.TestConfig().SetRoot(t.TempDir())
	keyFile := cfg.PrivValidator.KeyFile()
	require.NoError(t, os.MkdirAll(filepath.Dir(keyFile), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Dir(cfg.PrivValidator.StateFile()), 0o700))
	pv, err := pvm.GenFilePV(keyFile, cfg.PrivValidator.StateFile(), tmcrypto.KeyTypeEd25519)
	require.NoError(t, err)
	require.NoError(t, pv.Save())
	ctx := context.WithValue(context.Background(), ServerContextKey, &Context{Config: cfg})
	promote := func() error {
		cmd := PromoteNextValidatorKeyCmd()
		cmd.SetArgs([]string{})
		return cmd.ExecuteContext(ctx)
	}
	_, err = pvm.GenNextFilePVKey(keyFile, tmcrypto.KeyTypeMLDSA44)
	require.NoError(t, err)
	require.NoError(t, promote())
	second, err := pvm.GenNextFilePVKey(keyFile, tmcrypto.KeyTypeMLDSA44)
	require.NoError(t, err)

	require.Error(t, promote())

	prev, err := pvm.LoadFilePVKey(pvm.PrevKeyFilePath(keyFile))
	require.NoError(t, err)
	require.Equal(t, pv.Key.Address, prev.Address)
	next, err := pvm.LoadFilePVKey(pvm.NextKeyFilePath(keyFile))
	require.NoError(t, err)
	require.Equal(t, second.Address, next.Address)
}

// newValidatorHome saves an ed25519 validator key under a fresh home and returns
// its config, its key, and the context the commands run in.
func newValidatorHome(t *testing.T) (*tmconfig.Config, *pvm.FilePV, context.Context) {
	t.Helper()
	cfg := tmconfig.TestConfig().SetRoot(t.TempDir())
	keyFile := cfg.PrivValidator.KeyFile()
	require.NoError(t, os.MkdirAll(filepath.Dir(keyFile), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Dir(cfg.PrivValidator.StateFile()), 0o700))
	pv, err := pvm.GenFilePV(keyFile, cfg.PrivValidator.StateFile(), tmcrypto.KeyTypeEd25519)
	require.NoError(t, err)
	require.NoError(t, pv.Save())
	encCfg := testutil.MakeTestEncodingConfig()
	clientCtx := client.Context{}.WithCodec(encCfg.Codec).WithInterfaceRegistry(encCfg.InterfaceRegistry)
	ctx := context.WithValue(context.Background(), ServerContextKey, &Context{Config: cfg})
	ctx = context.WithValue(ctx, client.ClientContextKey, &clientCtx)
	return cfg, pv, ctx
}

// runCmd runs cmd with args in ctx and returns what it printed.
func runCmd(ctx context.Context, cmd *cobra.Command, args ...string) (string, error) {
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(ctx)
	return out.String(), err
}

// consPubKeyJSON returns the JSON the commands print for pk.
func consPubKeyJSON(t *testing.T, pk tmcrypto.PubKey) string {
	t.Helper()
	sdkPK, err := cryptocodec.FromTmPubKeyInterface(pk)
	require.NoError(t, err)
	bz, err := testutil.MakeTestEncodingConfig().Codec.MarshalInterfaceJSON(sdkPK)
	require.NoError(t, err)
	return string(bz) + "\n"
}

func TestGenNextValidatorKeyAndShowValidator(t *testing.T) {
	cfg, pv, ctx := newValidatorHome(t)

	_, err := runCmd(ctx, ShowValidatorCmd(), "--next")
	require.ErrorContains(t, err, "no next validator key")

	out, err := runCmd(ctx, GenNextValidatorKeyCmd(), "--key", string(tmcrypto.KeyTypeMLDSA65))
	require.NoError(t, err)
	next, err := pvm.LoadFilePVKey(pvm.NextKeyFilePath(cfg.PrivValidator.KeyFile()))
	require.NoError(t, err)
	require.Equal(t, tmcrypto.KeyTypeMLDSA65, next.PubKey.Type())
	require.Equal(t, consPubKeyJSON(t, next.PubKey), out)

	out, err = runCmd(ctx, ShowValidatorCmd(), "--next")
	require.NoError(t, err)
	require.Equal(t, consPubKeyJSON(t, next.PubKey), out)
	out, err = runCmd(ctx, ShowValidatorCmd())
	require.NoError(t, err)
	require.Equal(t, consPubKeyJSON(t, pv.Key.PubKey), out)

	_, err = runCmd(ctx, GenNextValidatorKeyCmd())
	require.ErrorContains(t, err, "already exists")
	_, err = runCmd(ctx, GenNextValidatorKeyCmd(), "--key", "rsa")
	require.Error(t, err)
}

// TestGenNextValidatorKeyType checks the key type generated without --key, and
// that every other type can still be asked for.
func TestGenNextValidatorKeyType(t *testing.T) {
	type testCase struct {
		args []string
		want tmcrypto.KeyType
	}
	cases := map[string]testCase{"default": {want: tmcrypto.KeyTypeMLDSA65}}
	for _, keyType := range tmcrypto.KeyTypes {
		cases[string(keyType)] = testCase{args: []string{"--key", string(keyType)}, want: keyType}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, _, ctx := newValidatorHome(t)
			_, err := runCmd(ctx, GenNextValidatorKeyCmd(), tc.args...)
			require.NoError(t, err)
			next, err := pvm.LoadFilePVKey(pvm.NextKeyFilePath(cfg.PrivValidator.KeyFile()))
			require.NoError(t, err)
			require.Equal(t, tc.want, next.PubKey.Type())
		})
	}
}

func TestPromoteNextValidatorKeyNeedsANextKey(t *testing.T) {
	cfg, pv, ctx := newValidatorHome(t)
	_, err := runCmd(ctx, PromoteNextValidatorKeyCmd())
	require.ErrorContains(t, err, "no next validator key")
	key, err := pvm.LoadFilePVKey(cfg.PrivValidator.KeyFile())
	require.NoError(t, err)
	require.Equal(t, pv.Key.Address, key.Address)
}
