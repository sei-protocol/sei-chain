package node

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func TestSetPQCommittee(t *testing.T) {
	t.Cleanup(func() { require.NoError(t, atypes.SetPQCommittee(0, nil)) })
	rng := utils.TestRng()
	key, stranger := atypes.GenSecretKey(rng), atypes.GenSecretKey(rng)
	root, rootPublic, err := atypes.GeneratePQRoot()
	require.NoError(t, err)
	genesis := func(rootKey []byte) *types.GenesisDoc {
		return &types.GenesisDoc{Autobahn: utils.Some(types.AutobahnParams{
			EVMChainID: utils.Some(jsonutil.Uint64(1)),
			Validators: []types.AutobahnGenesisValidator{{ValidatorKey: key.Public(), PQRootKey: rootKey}},
		})}
	}
	nodeKey := atypes.NodeSecretKeyFromED25519(ed25519.TestSecretKey([]byte("node"))).Public()
	dir := t.TempDir()
	configFile := filepath.Join(dir, "autobahn.json")
	writeConfig := func(certsDir string) {
		fc := map[string]any{"persistent_state_dir": "data", "dial_interval": "1s", "pq_certs_dir": certsDir,
			"validators": []map[string]any{{"validator_key": key.Public(), "node_key": nodeKey, "address": "localhost:1"}}}
		require.NoError(t, os.WriteFile(configFile, utils.OrPanic1(json.Marshal(fc)), 0o600))
	}
	certFile := filepath.Join(dir, "certs", hex.EncodeToString(key.Public().Bytes())+".hex")
	require.NoError(t, os.Mkdir(filepath.Dir(certFile), 0o700))
	writeCert := func(pqKey []byte) {
		cert := utils.OrPanic1(atypes.NewPQCert(root, key.Public(), 1, pqKey))
		require.NoError(t, os.WriteFile(certFile, []byte(hex.EncodeToString(cert.Encode())+"\n"), 0o600))
	}

	require.NoError(t, setPQCommittee(genesis(nil), "no such file"), "a classical chain needs no certificates")
	writeConfig("")
	require.Error(t, setPQCommittee(genesis(rootPublic), configFile), "no certificate directory")
	writeConfig("certs")
	require.Error(t, setPQCommittee(genesis(rootPublic), configFile), "no certificate")
	writeCert(key.PQPublicKey(pqsig.MLDSA65))
	require.Error(t, setPQCommittee(genesis(make([]byte, atypes.PQRootKeySize)), configFile), "another root")
	require.NoError(t, setPQCommittee(genesis(rootPublic), configFile))
	require.NoError(t, key.CheckPQCommittee())
	require.NoError(t, key.Sign(atypes.GenValidatorAddrAnnouncement(rng)).VerifySig())

	writeCert(stranger.PQPublicKey(pqsig.MLDSA65))
	require.NoError(t, setPQCommittee(genesis(rootPublic), configFile))
	require.Error(t, key.CheckPQCommittee(), "a certificate for a key the node does not have")
}
