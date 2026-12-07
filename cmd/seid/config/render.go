package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"text/template"
)

// FileName is the name of the unified configuration file under <home>/config.
const FileName = "sei.toml"

const clientTemplate = `
###############################################################################
###                           Client Configuration                          ###
###############################################################################

[client]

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

var (
	appTmpl    = template.Must(template.New("app").Parse(AppTemplate))
	clientTmpl = template.Must(template.New("client").Parse(clientTemplate))
)

// Path returns the location of sei.toml under home.
func Path(home string) string {
	return filepath.Join(home, "config", FileName)
}

// Render returns c as sei.toml content.
func (c *SeidConfig) Render() ([]byte, error) {
	tm, err := c.Tendermint.Render()
	if err != nil {
		return nil, err
	}
	var app, client bytes.Buffer
	if err := appTmpl.Execute(&app, c.App); err != nil {
		return nil, err
	}
	if err := clientTmpl.Execute(&client, c.Client); err != nil {
		return nil, err
	}
	return joinTOML(tm, app.Bytes(), client.Bytes()), nil
}

// WriteFile renders c and writes it to path.
func (c *SeidConfig) WriteFile(path string) error {
	content, err := c.Render()
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Clean(path), content, 0600)
}

// joinTOML concatenates the Tendermint, app and client documents so that the top-level keys
// of the first two precede every table. client must start with its table header.
func joinTOML(tm, app, client []byte) []byte {
	tmKeys, tmTables := splitTopLevelKeys(tm)
	appKeys, appTables := splitTopLevelKeys(app)
	return bytes.Join([][]byte{tmKeys, appKeys, tmTables, appTables, client}, []byte("\n"))
}

// splitTopLevelKeys splits doc before the comment block that precedes its first table header.
func splitTopLevelKeys(doc []byte) (keys, tables []byte) {
	lines := strings.SplitAfter(string(doc), "\n")
	first := len(lines)
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "[") {
			first = i
			break
		}
	}
	for first > 0 && first < len(lines) && isCommentOrBlank(lines[first-1]) {
		first--
	}
	return []byte(strings.Join(lines[:first], "")), []byte(strings.Join(lines[first:], ""))
}

func isCommentOrBlank(line string) bool {
	trimmed := strings.TrimSpace(line)
	return trimmed == "" || strings.HasPrefix(trimmed, "#")
}
