package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"

	"github.com/pelletier/go-toml/v2"

	"github.com/sei-protocol/sei-chain/sei-cosmos/client/flags"
	tmcli "github.com/sei-protocol/sei-chain/sei-tendermint/libs/cli"
	"github.com/spf13/viper"
)

const (
	// UnifiedFileName is the single configuration file that, when present, holds the client
	// config in its ClientSection table instead of client.toml.
	UnifiedFileName = "sei.toml"
	// ClientSection is the table of UnifiedFileName holding the client config.
	ClientSection = "client"
)

const defaultConfigTemplate = `# This is a TOML config file.
# For more information, see https://github.com/toml-lang/toml

###############################################################################
###                           Client Configuration                            ###
###############################################################################

# The network chain ID
chain-id = "{{ .ChainID }}"
# The keyring's backend, where the keys are stored (os|file|kwallet|pass|test|memory)
keyring-backend = "{{ .KeyringBackend }}"
# CLI output format (text|json)
output = "{{ .Output }}"
# <host>:<port> to Tendermint RPC interface for this chain
node = "{{ .Node }}"
# Transaction broadcasting mode (sync|async|block)
broadcast-mode = "{{ .BroadcastMode }}"
`

func SetClientConfig(key string, value string, configPath string, config *ClientConfig) error {
	switch key {
	case flags.FlagChainID:
		config.SetChainID(value)
	case flags.FlagKeyringBackend:
		config.SetKeyringBackend(value)
	case tmcli.OutputFlag:
		config.SetOutput(value)
	case flags.FlagNode:
		config.SetNode(value)
	case flags.FlagBroadcastMode:
		config.SetBroadcastMode(value)
	default:
		return errUnknownConfigKey(key)
	}

	if unified := filepath.Join(configPath, UnifiedFileName); fileExists(unified) {
		if err := setUnifiedClientKey(unified, key, value); err != nil {
			return fmt.Errorf("could not write client config to %s: %w", unified, err)
		}
		return nil
	}
	if err := os.MkdirAll(configPath, 0750); err != nil {
		return fmt.Errorf("couldn't make client config: %v", err)
	}
	confFile := filepath.Join(configPath, "client.toml")
	if err := writeConfigToFile(confFile, config); err != nil {
		return fmt.Errorf("could not write client config to the file: %v", err)
	}
	return nil
}

// setUnifiedClientKey sets key to value in the [client] table of the TOML file at path,
// adding the key, or the table, when it is missing. The rest of the file is kept as is.
func setUnifiedClientKey(path, key, value string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	content, err := os.ReadFile(path) //nolint:gosec // path is the node's own config file
	if err != nil {
		return err
	}
	entry, err := toml.Marshal(map[string]string{key: value})
	if err != nil {
		return err
	}
	updated := strings.Join(withClientKey(strings.Split(string(content), "\n"), key, strings.TrimSpace(string(entry))), "\n")
	if err := toml.Unmarshal([]byte(updated), &map[string]any{}); err != nil {
		return fmt.Errorf("updated file is not valid TOML: %w", err)
	}
	return os.WriteFile(path, []byte(updated), info.Mode().Perm()) //nolint:gosec // path is the node's own config file
}

// withClientKey returns lines with the key line in the [client] table replaced by entry,
// or entry added at the top of the table.
func withClientKey(lines []string, key, entry string) []string {
	header := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			if header >= 0 {
				break
			}
			if trimmed == "["+ClientSection+"]" {
				header = i
			}
			continue
		}
		if name, _, ok := strings.Cut(trimmed, "="); ok && header >= 0 && strings.TrimSpace(name) == key {
			lines[i] = entry
			return lines
		}
	}
	if header < 0 {
		return append(lines, "["+ClientSection+"]", entry, "")
	}
	return slices.Insert(lines, header+1, entry)
}

// writeConfigToFile parses defaultConfigTemplate, renders config using the template and writes it to
// configFilePath.
func writeConfigToFile(configFilePath string, config *ClientConfig) error {
	var buffer bytes.Buffer

	tmpl := template.New("clientConfigFileTemplate")
	configTemplate, err := tmpl.Parse(defaultConfigTemplate)
	if err != nil {
		return err
	}

	if err := configTemplate.Execute(&buffer, config); err != nil {
		return err
	}

	return os.WriteFile(configFilePath, buffer.Bytes(), 0600)
}

// GetClientConfig returns the client config read into v from the [client] table of sei.toml,
// or else from client.toml, on top of the defaults.
func GetClientConfig(configPath string, v *viper.Viper) (*ClientConfig, error) {
	conf := DefaultClientConfig()
	setClientDefaults(v, conf)
	if err := readClientFile(configPath, v); err != nil {
		return nil, err
	}
	if err := v.Unmarshal(&conf); err != nil {
		return nil, err
	}
	return &conf, nil
}

// setClientDefaults registers every client key with v, so that its environment variable is
// read even when no file sets the key.
func setClientDefaults(v *viper.Viper, conf ClientConfig) {
	v.SetDefault(flags.FlagChainID, conf.ChainID)
	v.SetDefault(flags.FlagKeyringBackend, conf.KeyringBackend)
	v.SetDefault(tmcli.OutputFlag, conf.Output)
	v.SetDefault(flags.FlagNode, conf.Node)
	v.SetDefault(flags.FlagBroadcastMode, conf.BroadcastMode)
}

// readClientFile reads the [client] table of sei.toml into v, or else client.toml when it exists.
func readClientFile(configPath string, v *viper.Viper) error {
	if unified := filepath.Join(configPath, UnifiedFileName); fileExists(unified) {
		file := viper.New()
		file.SetConfigFile(unified)
		if err := file.ReadInConfig(); err != nil {
			return err
		}
		return v.MergeConfigMap(file.GetStringMap(ClientSection))
	}
	v.AddConfigPath(configPath)
	v.SetConfigName("client")
	v.SetConfigType("toml")
	err := v.ReadInConfig()
	if errors.As(err, &viper.ConfigFileNotFoundError{}) {
		return nil
	}
	return err
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
