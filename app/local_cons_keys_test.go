package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	tmcfg "github.com/sei-protocol/sei-chain/sei-tendermint/config"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	"github.com/sei-protocol/sei-chain/sei-tendermint/privval"
)

// saveValidatorKey writes a validator key file of keyType at path and returns its public key.
func saveValidatorKey(t *testing.T, path, keyType string) cryptotypes.PubKey {
	t.Helper()
	pv, err := privval.GenFilePV(path, filepath.Join(t.TempDir(), "state.json"), tmcrypto.KeyType(keyType))
	require.NoError(t, err)
	require.NoError(t, pv.Key.Save())
	pk, err := cryptocodec.FromTmPubKeyInterface(pv.Key.PubKey)
	require.NoError(t, err)
	return pk
}

func TestLocalConsPubKeys(t *testing.T) {
	cfg := tmcfg.TestConfig().SetRoot(t.TempDir())
	keyFile := cfg.PrivValidator.KeyFile()
	require.NoError(t, os.MkdirAll(filepath.Dir(keyFile), 0o700))
	require.Empty(t, localConsPubKeys(cfg), "no key files")

	active := saveValidatorKey(t, keyFile, string(tmcrypto.KeyTypeEd25519))
	pks := localConsPubKeys(cfg)
	require.Len(t, pks, 1)
	require.True(t, active.Equals(pks[0]))

	next := saveValidatorKey(t, privval.NextKeyFilePath(keyFile), string(tmcrypto.KeyTypeMLDSA44))
	pks = localConsPubKeys(cfg)
	require.Len(t, pks, 2)
	require.True(t, active.Equals(pks[0]))
	require.True(t, next.Equals(pks[1]))

	require.NoError(t, os.WriteFile(privval.NextKeyFilePath(keyFile), []byte("not a key"), 0o600))
	pks = localConsPubKeys(cfg)
	require.Len(t, pks, 1, "an unreadable key file is skipped")
	require.True(t, active.Equals(pks[0]))

	cfg.PrivValidator.ListenAddr = "tcp://127.0.0.1:26659"
	require.Nil(t, localConsPubKeys(cfg), "a remote signer")
	cfg.PrivValidator = nil
	require.Nil(t, localConsPubKeys(cfg))
}
