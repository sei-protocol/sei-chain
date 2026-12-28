package node

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func TestSetPQCommittee(t *testing.T) {
	t.Cleanup(func() { require.NoError(t, atypes.SetPQCommittee(utils.None[atypes.PQCommittee]())) })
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
	var schedule []config.PQScheduleEntry
	writeConfig := func(certsDir string) {
		fc := map[string]any{"persistent_state_dir": "data", "dial_interval": "1s", "pq_certs_dir": certsDir, "pq_schedule": schedule,
			"validators": []map[string]any{{"validator_key": key.Public(), "node_key": nodeKey, "address": "localhost:1"}}}
		require.NoError(t, os.WriteFile(configFile, utils.OrPanic1(json.Marshal(fc)), 0o600))
	}
	certFile := filepath.Join(dir, "certs", hex.EncodeToString(key.Public().Bytes())+".hex")
	require.NoError(t, os.Mkdir(filepath.Dir(certFile), 0o700))
	writeCert := func(pqKeys ...[]byte) {
		var file []byte
		for _, pqKey := range pqKeys {
			cert := utils.OrPanic1(atypes.NewPQCert(root, key.Public(), 1, pqKey))
			file = append(hex.AppendEncode(file, cert.Encode()), '\n')
		}
		require.NoError(t, os.WriteFile(certFile, file, 0o600))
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

	writeCert(key.PQPublicKey(pqsig.MLDSA44), key.PQPublicKey(pqsig.MLDSA65))
	require.Error(t, setPQCommittee(genesis(rootPublic), configFile), "certificates for two schemes and no schedule")
	schedule = []config.PQScheduleEntry{{Epoch: 0, Scheme: "ML-DSA-44"}, {Epoch: 7, Scheme: "ML-DSA-65"}}
	writeConfig("certs")
	require.NoError(t, setPQCommittee(genesis(rootPublic), configFile))
	require.NoError(t, key.CheckPQCommittee())
	schedule[1].Scheme = "ML-DSA-87"
	writeConfig("certs")
	require.Error(t, setPQCommittee(genesis(rootPublic), configFile), "a scheduled scheme without a certificate")
	schedule[1].Scheme = "ML-DSA-1"
	writeConfig("certs")
	require.Error(t, setPQCommittee(genesis(rootPublic), configFile), "an unknown scheme")
}
