package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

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
