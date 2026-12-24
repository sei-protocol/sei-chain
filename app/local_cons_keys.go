package app

import (
	"os"

	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	tmcfg "github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/privval"
)

// localConsPubKeys returns the public keys of this node's validator key file and
// next validator key file, skipping any that are absent. It returns none when
// the node uses a remote signer.
func localConsPubKeys(tmConfig *tmcfg.Config) []cryptotypes.PubKey {
	if tmConfig.PrivValidator == nil || tmConfig.PrivValidator.ListenAddr != "" {
		return nil
	}
	keyFile := tmConfig.PrivValidator.KeyFile()
	var pks []cryptotypes.PubKey
	for _, path := range []string{keyFile, privval.NextKeyFilePath(keyFile)} {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		key, err := privval.LoadFilePVKey(path)
		if err != nil {
			logger.Error("reading validator key file for the key transition readiness log", "path", path, "err", err)
			continue
		}
		pk, err := cryptocodec.FromTmPubKeyInterface(key.PubKey)
		if err != nil {
			logger.Error("converting validator key for the key transition readiness log", "path", path, "err", err)
			continue
		}
		pks = append(pks, pk)
	}
	return pks
}
