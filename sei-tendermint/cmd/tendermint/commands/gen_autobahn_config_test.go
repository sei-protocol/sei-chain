package commands

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// genNodeDir writes the files gen-autobahn-config reads for one node, plus
// evm_voter.txt when voter is set.
func genNodeDir(t *testing.T, name string, voter string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	valKey, err := atypes.TestSecretKey(atypes.NodeID(name)).Public().MarshalText()
	require.NoError(t, err)
	nodeKey, err := atypes.NodeSecretKeyFromED25519(ed25519.TestSecretKey([]byte(name))).Public().MarshalText()
	require.NoError(t, err)
	files := map[string]string{
		"validator_pubkey.txt": string(valKey),
		"node_pubkey.txt":      string(nodeKey),
		"autobahn_address.txt": "127.0.0.1:26656",
	}
	if voter != "" {
		files["evm_voter.txt"] = voter + "\n"
	}
	for file, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600))
	}
	return dir
}

func runGenAutobahnConfig(t *testing.T, args ...string) (config.AutobahnFileConfig, error) {
	t.Helper()
	output := filepath.Join(t.TempDir(), "autobahn.json")
	cmd := MakeGenAutobahnConfigCommand()
	cmd.SetArgs(append([]string{"--output", output}, args...))
	if err := cmd.Execute(); err != nil {
		return config.AutobahnFileConfig{}, err
	}
	data, err := os.ReadFile(output) //nolint:gosec // G304: test temp path
	require.NoError(t, err)
	var cfg config.AutobahnFileConfig
	require.NoError(t, json.Unmarshal(data, &cfg))
	return cfg, nil
}

func TestGenAutobahnConfigLocalEVMRPC(t *testing.T) {
	cfg, err := runGenAutobahnConfig(t, "--evmrpc", "ws://local.example:8546", genNodeDir(t, "node0", ""))
	require.NoError(t, err)
	endpoint, ok := cfg.EVMRPC.Get()
	require.True(t, ok)
	require.Equal(t, "ws://local.example:8546", endpoint.String())
	require.NoError(t, cfg.Validate())
}
