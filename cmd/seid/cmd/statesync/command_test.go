package statesync

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-cosmos/server"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	tmcfg "github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/node"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// commandHome returns the server context of a fullnode home of chain testChainID with giga state
// sync enabled, and the Autobahn layout of that home.
func commandHome(t *testing.T) (*server.Context, node.AutobahnLayout) {
	t.Helper()
	home := t.TempDir()
	cfg := tmcfg.DefaultConfig()
	cfg.SetRoot(home)
	cfg.Mode = tmcfg.ModeFull
	cfg.AutobahnConfigFile = writeAutobahnConfig(t, home)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfg.GenesisFile()), 0o750))
	genDoc := &tmtypes.GenesisDoc{
		ChainID:       testChainID,
		InitialHeight: 1,
		GenesisTime:   time.Unix(1, 0).UTC(),
		Autobahn: utils.Some(tmtypes.AutobahnParams{
			EVMChainID: utils.Some(jsonutil.Uint64(testEVMChainID)),
		}),
	}
	require.NoError(t, genDoc.SaveAs(cfg.GenesisFile()))

	v := viper.New()
	v.Set("giga.state_sync.enabled", true)
	layout, err := node.ResolveAutobahnLayout(cfg)
	require.NoError(t, err)
	return server.NewContext(v, cfg), layout
}

// writeAutobahnConfig writes an Autobahn config of one validator, with the persistent state dir
// data/autobahn under home, and returns its path.
func writeAutobahnConfig(t *testing.T, home string) string {
	t.Helper()
	var validator tmcfg.AutobahnValidator
	validatorJSON, err := json.Marshal(map[string]string{
		"validator_key": atypes.TestSecretKey(atypes.NodeID("validator")).Public().String(),
		"node_key":      "node:" + ed25519.TestSecretKey([]byte("node")).Public().String(),
		"address":       "localhost:26660",
		"evmrpc":        "ws://localhost:26660",
	})
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(validatorJSON, &validator))
	data, err := json.Marshal(&tmcfg.AutobahnFileConfig{
		Validators:         []tmcfg.AutobahnValidator{validator},
		PersistentStateDir: filepath.Join("data", "autobahn"),
		DialInterval:       jsonutil.Duration(10 * time.Second),
	})
	require.NoError(t, err)
	path := filepath.Join(home, "config", "autobahn.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

// runCmd runs `statesync args...` in the server context sctx and returns its error.
func runCmd(t *testing.T, sctx *server.Context, args ...string) error {
	t.Helper()
	cmd := Cmd()
	cmd.SetArgs(args)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	return cmd.ExecuteContext(context.WithValue(t.Context(), server.ServerContextKey, sctx))
}

// runCmdOutput runs `statesync args...` in the server context sctx and returns its error and
// everything it printed.
func runCmdOutput(t *testing.T, sctx *server.Context, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := Cmd()
	cmd.SetArgs(args)
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.ExecuteContext(context.WithValue(t.Context(), server.ServerContextKey, sctx))
	return out.String(), err
}

func TestCommandsPrintNoUsageOnARunError(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want error
	}{
		{[]string{"import", "--from", filepath.Join(t.TempDir(), "missing.tar")}, os.ErrNotExist},
		{[]string{"check", "--bucket", ""}, errNoBucket},
	} {
		t.Run(tc.args[0], func(t *testing.T) {
			sctx, _ := commandHome(t)
			sctx.Viper.Set("giga.state_sync.snapshot_bucket", "")

			out, err := runCmdOutput(t, sctx, tc.args...)

			require.ErrorIs(t, err, tc.want)
			require.NotContains(t, out, "Usage:")
		})
	}
}

func TestResolveTargetNamesTheNodeDirs(t *testing.T) {
	sctx, _ := commandHome(t)

	tg, err := resolveTargetFromConfig(sctx.Config, sctx.Viper)

	require.NoError(t, err)
	home := sctx.Config.RootDir
	require.Equal(t, []string{home, filepath.Join(home, "config"), filepath.Join(home, "data")}, tg.nodeDirs)
}

func TestCommandsPrintUsageOnAFlagError(t *testing.T) {
	for _, sub := range []string{"import", "check"} {
		t.Run(sub, func(t *testing.T) {
			sctx, _ := commandHome(t)

			out, err := runCmdOutput(t, sctx, sub, "--no-such-flag")

			require.Error(t, err)
			require.Contains(t, out, "Usage:")
		})
	}
}

func TestImportCommandImportsALocalArchive(t *testing.T) {
	p := newProducer(t)
	p.commit(t, 1)
	height := p.commit(t, 2)
	path := filepath.Join(t.TempDir(), "archive.tar")
	require.NoError(t, os.WriteFile(path, p.archive(t, testChainID, height), 0o600))
	sctx, _ := commandHome(t)

	require.NoError(t, runCmd(t, sctx, "import", "--from", path))

	tg, err := resolveTargetFromConfig(sctx.Config, sctx.Viper)
	require.NoError(t, err)
	requireRestored(t, tg, p, height)
}

func TestImportCommandRejects(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want error
	}{
		"a negative height":          {[]string{"import", "--height", "-1"}, errNegativeHeight},
		"a height with --from":       {[]string{"import", "--from", "archive.tar", "--height", "5"}, errHeightWithFrom},
		"a region with a local file": {[]string{"import", "--from", "archive.tar", "--region", "us-east-2"}, errRegionWithLocalFrom},
		"no source":                  {[]string{"import"}, errNoSource},
	} {
		t.Run(name, func(t *testing.T) {
			sctx, layout := commandHome(t)
			require.ErrorIs(t, runCmd(t, sctx, tc.args...), tc.want)
			requireUntouched(t, target{layout: layout})
		})
	}
}

func TestImportCommandRefusesWhenStateSyncIsDisabled(t *testing.T) {
	sctx, _ := commandHome(t)
	sctx.Viper.Set("giga.state_sync.enabled", false)

	require.ErrorIs(t, runCmd(t, sctx, "import", "--from", "archive.tar"), errDisabled)
}

func TestCheckCommandRejectsAHomeWithNoBucket(t *testing.T) {
	sctx, _ := commandHome(t)

	require.ErrorIs(t, runCmd(t, sctx, "check"), errNoBucket)
}
