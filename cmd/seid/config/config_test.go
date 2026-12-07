package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/template"

	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	tmcfg "github.com/sei-protocol/sei-chain/sei-tendermint/config"
)

const legacyClientTemplate = `chain-id = "{{ .ChainID }}"
keyring-backend = "{{ .KeyringBackend }}"
output = "{{ .Output }}"
node = "{{ .Node }}"
broadcast-mode = "{{ .BroadcastMode }}"
`

func newHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, "config"), 0o700))
	return home
}

func noEnv(string) (string, bool) { return "", false }

func envOf(vars map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, ok := vars[name]
		return v, ok
	}
}

// customConfig returns a config that differs from the defaults in each part of the file.
func customConfig() *SeidConfig {
	cfg := DefaultSeidConfig()
	cfg.Tendermint.Moniker = "custom-moniker"
	cfg.Tendermint.P2P.ListenAddress = "tcp://0.0.0.0:36656"
	cfg.App.MinGasPrices = "0.02usei"
	cfg.App.EVM.HTTPEnabled = false
	cfg.App.EVM.HTTPPort = 18545
	cfg.App.StateCommit.AsyncCommitBuffer = 7
	cfg.Client.ChainID = "custom-chain"
	cfg.Client.KeyringBackend = "test"
	return cfg
}

func writeLegacyFiles(t *testing.T, home string, cfg *SeidConfig) {
	t.Helper()
	require.NoError(t, cfg.Tendermint.WriteToTemplate(filepath.Join(home, "config", "config.toml")))
	for name, doc := range map[string]struct {
		tmpl *template.Template
		data any
	}{
		"app.toml":    {appTmpl, cfg.App},
		"client.toml": {template.Must(template.New("client").Parse(legacyClientTemplate)), cfg.Client},
	} {
		var buf bytes.Buffer
		require.NoError(t, doc.tmpl.Execute(&buf, doc.data))
		require.NoError(t, os.WriteFile(filepath.Join(home, "config", name), buf.Bytes(), 0o600))
	}
}

func load(t *testing.T, src Sources) *Loaded {
	t.Helper()
	if src.LookupEnv == nil {
		src.LookupEnv = noEnv
	}
	l, err := Load(src)
	require.NoError(t, err)
	return l
}

func requireSameConfig(t *testing.T, want, got *SeidConfig) {
	t.Helper()
	require.Equal(t, string(mustRender(t, want)), string(mustRender(t, got)))
}

func TestRenderKeepsEverySetting(t *testing.T) {
	cfg := customConfig()
	got, err := parseTOML(mustRender(t, cfg))
	require.NoError(t, err)

	tm, err := cfg.Tendermint.Render()
	require.NoError(t, err)
	var app, client bytes.Buffer
	require.NoError(t, appTmpl.Execute(&app, cfg.App))
	require.NoError(t, clientTmpl.Execute(&client, cfg.Client))
	want := tree{}
	for _, part := range [][]byte{tm, app.Bytes(), client.Bytes()} {
		doc, err := parseTOML(part)
		require.NoError(t, err)
		want = merge(want, doc)
	}
	require.Equal(t, want, got)
}

func TestLoadWithoutFileReturnsDefaults(t *testing.T) {
	home := newHome(t)
	l := load(t, Sources{Home: home})
	require.Equal(t, OriginNone, l.Origin)
	require.Empty(t, l.Warnings)
	want := DefaultSeidConfig()
	want.Tendermint.SetRoot(home)
	requireSameConfig(t, want, l.Config)
}

func TestLoadReadsWrittenFile(t *testing.T) {
	home := newHome(t)
	want := customConfig()
	require.NoError(t, want.WriteFile(Path(home)))

	l := load(t, Sources{Home: home})
	require.Equal(t, OriginFile, l.Origin)
	want.Tendermint.SetRoot(home)
	requireSameConfig(t, want, l.Config)
	require.Equal(t, "custom-moniker", l.Config.Tendermint.Moniker)
	require.Equal(t, "custom-chain", l.Config.Client.ChainID)
	require.Equal(t, 18545, l.Config.App.EVM.HTTPPort)
}

// layer is the raw value one source sets for a key and the field value it decodes to.
type layer struct {
	raw   any
	typed any
}

func TestLoadPrecedence(t *testing.T) {
	for _, tc := range []struct {
		key             string
		envVar          string
		file, env, flag layer
		field           func(*SeidConfig) any
	}{
		{
			key: "evm.http_enabled", envVar: "SEI_EVM_HTTP_ENABLED",
			file: layer{false, false}, env: layer{"true", true}, flag: layer{false, false},
			field: func(c *SeidConfig) any { return c.App.EVM.HTTPEnabled },
		},
		{
			key: "evm.http_port", envVar: "SEI_EVM_HTTP_PORT",
			file: layer{int64(1), 1}, env: layer{"2", 2}, flag: layer{3, 3},
			field: func(c *SeidConfig) any { return c.App.EVM.HTTPPort },
		},
		{
			key: "p2p.laddr", envVar: "SEI_P2P_LADDR",
			file: layer{"tcp://0.0.0.0:1", "tcp://0.0.0.0:1"}, env: layer{"tcp://0.0.0.0:2", "tcp://0.0.0.0:2"},
			flag:  layer{"tcp://0.0.0.0:3", "tcp://0.0.0.0:3"},
			field: func(c *SeidConfig) any { return c.Tendermint.P2P.ListenAddress },
		},
		{
			key: "client.chain-id", envVar: "SEI_CHAIN_ID",
			file: layer{"file-chain", "file-chain"}, env: layer{"env-chain", "env-chain"}, flag: layer{"flag-chain", "flag-chain"},
			field: func(c *SeidConfig) any { return c.Client.ChainID },
		},
	} {
		for mask := range 8 {
			useFile, useEnv, useFlag := mask&1 != 0, mask&2 != 0, mask&4 != 0
			home := newHome(t)
			doc, err := parseTOML(mustRender(t, DefaultSeidConfig()))
			require.NoError(t, err)
			defaultRaw, _ := lookup(doc, tc.key)
			want := layer{defaultRaw, tc.field(DefaultSeidConfig())}

			if useFile {
				set(doc, tc.key, tc.file.raw)
				want = tc.file
			}
			var buf bytes.Buffer
			require.NoError(t, toml.NewEncoder(&buf).Encode(doc))
			require.NoError(t, os.WriteFile(Path(home), buf.Bytes(), 0o600))

			src := Sources{Home: home}
			if useEnv {
				src.LookupEnv = envOf(map[string]string{tc.envVar: tc.env.raw.(string)})
				want = tc.env
			}
			if useFlag {
				src.Flags = map[string]any{tc.key: tc.flag.raw}
				want = tc.flag
			}
			got := load(t, src)
			msg := fmt.Sprintf("%s file=%v env=%v flag=%v", tc.key, useFile, useEnv, useFlag)
			require.Equal(t, want.raw, got.Get(tc.key), msg)
			require.Equal(t, want.typed, tc.field(got.Config), msg)
		}
	}
}

func mustRender(t *testing.T, cfg *SeidConfig) []byte {
	t.Helper()
	content, err := cfg.Render()
	require.NoError(t, err)
	return content
}

func TestLoadLegacyFilesThenMigrate(t *testing.T) {
	home := newHome(t)
	want := customConfig()
	writeLegacyFiles(t, home, want)
	want.Tendermint.SetRoot(home)

	legacy := load(t, Sources{Home: home})
	require.Equal(t, OriginLegacy, legacy.Origin)
	require.Len(t, legacy.Warnings, 1)
	require.Contains(t, legacy.Warnings[0], "seid config migrate")
	requireSameConfig(t, want, legacy.Config)

	path, err := MigrateLegacy(home)
	require.NoError(t, err)
	require.Equal(t, Path(home), path)
	for _, name := range LegacyFileNames {
		require.NoFileExists(t, filepath.Join(home, "config", name))
		require.FileExists(t, filepath.Join(home, "config", name+MigratedSuffix))
	}

	migrated := load(t, Sources{Home: home})
	require.Equal(t, OriginFile, migrated.Origin)
	require.Empty(t, migrated.Warnings)
	requireSameConfig(t, want, migrated.Config)
	require.Equal(t, legacy.Settings(), migrated.Settings())
}

func TestMigrateLegacyKeepsComments(t *testing.T) {
	home := newHome(t)
	writeLegacyFiles(t, home, DefaultSeidConfig())
	appPath := filepath.Join(home, "config", "app.toml")
	app, err := os.ReadFile(appPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(appPath, append([]byte("# operator note\n"), app...), 0o600))

	path, err := MigrateLegacy(home)
	require.NoError(t, err)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(content), "# operator note\n")
}

func TestMigrateLegacyRefusesExistingFile(t *testing.T) {
	home := newHome(t)
	writeLegacyFiles(t, home, DefaultSeidConfig())
	require.NoError(t, DefaultSeidConfig().WriteFile(Path(home)))
	_, err := MigrateLegacy(home)
	require.Error(t, err)
}

func TestLoadRefusesUnifiedAndLegacyFiles(t *testing.T) {
	home := newHome(t)
	require.NoError(t, DefaultSeidConfig().WriteFile(Path(home)))
	require.NoError(t, os.WriteFile(filepath.Join(home, "config", "app.toml"), nil, 0o600))
	_, err := Load(Sources{Home: home, LookupEnv: noEnv})
	require.ErrorIs(t, err, ErrConflictingFiles)
}

func TestDeprecatedEnvAlias(t *testing.T) {
	home := newHome(t)
	alias := load(t, Sources{Home: home, LookupEnv: envOf(map[string]string{"SEID_EVM_HTTP_PORT": "1"})})
	require.Equal(t, 1, alias.Config.App.EVM.HTTPPort)
	require.Equal(t, []string{"SEID_EVM_HTTP_PORT is deprecated; use SEI_EVM_HTTP_PORT"}, alias.Warnings)

	both := load(t, Sources{Home: home, LookupEnv: envOf(map[string]string{"SEID_EVM_HTTP_PORT": "1", "SEI_EVM_HTTP_PORT": "2"})})
	require.Equal(t, 2, both.Config.App.EVM.HTTPPort)
	require.Empty(t, both.Warnings)

	client := load(t, Sources{Home: home, LookupEnv: envOf(map[string]string{"SEID_CLIENT_CHAIN_ID": "x"})})
	require.Empty(t, client.Config.Client.ChainID)
}

func TestEmptyEnvVarIsUnset(t *testing.T) {
	home := newHome(t)
	l := load(t, Sources{Home: home, LookupEnv: envOf(map[string]string{"SEI_MONIKER": ""})})
	require.Equal(t, tmcfg.DefaultConfig().Moniker, l.Config.Tendermint.Moniker)
}

func TestGetFallsBackToEnvThenFlagDefaults(t *testing.T) {
	home := newHome(t)
	l := load(t, Sources{
		Home:         home,
		LookupEnv:    envOf(map[string]string{"SEI_INV_CHECK_PERIOD": "5"}),
		FlagDefaults: map[string]any{"inv-check-period": uint(0), "trace": false},
	})
	require.Equal(t, "5", l.Get("inv-check-period"))
	require.Equal(t, false, l.Get("trace"))
	require.Nil(t, l.Get("no-such-key"))
}

func TestEnvVarsAreDistinct(t *testing.T) {
	keys, err := Keys()
	require.NoError(t, err)
	seen := map[string]string{}
	for _, key := range keys {
		names := []string{EnvVar(key)}
		if alias, ok := deprecatedEnvVar(key); ok {
			names = append(names, alias)
		}
		for _, name := range names {
			if other, ok := seen[name]; ok {
				t.Errorf("%s names both %s and %s", name, other, key)
			}
			seen[name] = key
		}
	}
	require.Contains(t, seen, "SEI_EVM_HTTP_ENABLED")
	require.Contains(t, seen, "SEI_P2P_LADDR")
	require.Contains(t, seen, "SEI_CHAIN_ID")
}

// TestLegacyTendermintMatchesViper pins that Load decodes legacy files and SEID_* variables into
// the same Tendermint config as a viper reading config.toml with the SEID env prefix.
func TestLegacyTendermintMatchesViper(t *testing.T) {
	home := newHome(t)
	writeLegacyFiles(t, home, customConfig())
	env := map[string]string{
		"SEID_P2P_LADDR":                  "tcp://0.0.0.0:46656",
		"SEID_CONSENSUS_TIMEOUT_PROPOSE":  "7s",
		"SEID_P2P_PERSISTENT_PEERS":       "a@1.1.1.1:26656,b@2.2.2.2:26656",
		"SEID_RPC_CORS_ALLOWED_ORIGINS":   "x,y",
		"SEID_MEMPOOL_SIZE":               "42",
		"SEID_INSTRUMENTATION_PROMETHEUS": "true",
	}
	for k, v := range env {
		t.Setenv(k, v)
	}

	v := viper.New()
	v.SetEnvPrefix("SEID")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
	v.AutomaticEnv()
	v.SetConfigFile(filepath.Join(home, "config", "config.toml"))
	require.NoError(t, v.ReadInConfig())
	want := tmcfg.DefaultConfig()
	require.NoError(t, v.Unmarshal(want))
	want.SetRoot(home)

	got := load(t, Sources{Home: home, LookupEnv: envOf(env)}).Config.Tendermint
	require.Equal(t, "tcp://0.0.0.0:46656", got.P2P.ListenAddress)
	require.Equal(t, 42, got.Mempool.Size)
	wantContent, err := want.Render()
	require.NoError(t, err)
	gotContent, err := got.Render()
	require.NoError(t, err)
	require.Equal(t, string(wantContent), string(gotContent))
}
