package config

import (
	"reflect"
	"slices"
	"strings"
)

const (
	// EnvPrefix prefixes the environment variable of every sei.toml key.
	EnvPrefix = "SEI"
	// deprecatedEnvPrefix is the deprecated alias of EnvPrefix for non-client keys.
	deprecatedEnvPrefix = "SEID"
)

var envReplacer = strings.NewReplacer(".", "_", "-", "_")

// EnvVar returns the environment variable that overrides key. Client keys drop their section,
// so client.chain-id is SEI_CHAIN_ID.
func EnvVar(key string) string {
	if rest, ok := strings.CutPrefix(key, ClientSection+"."); ok {
		return envName(EnvPrefix, rest)
	}
	return envName(EnvPrefix, key)
}

func deprecatedEnvVar(key string) (string, bool) {
	if strings.HasPrefix(key, ClientSection+".") {
		return "", false
	}
	return envName(deprecatedEnvPrefix, key), true
}

func envName(prefix, key string) string {
	return prefix + "_" + strings.ToUpper(envReplacer.Replace(key))
}

// Keys returns the sorted dotted key of every field of SeidConfig and every key its default
// rendering writes.
func Keys() ([]string, error) {
	seen := map[string]bool{}
	cfg := DefaultSeidConfig()
	for _, k := range structKeys(reflect.TypeOf(*cfg.Tendermint), "") {
		seen[k] = true
	}
	for _, k := range structKeys(reflect.TypeOf(cfg.App), "") {
		seen[k] = true
	}
	for _, k := range structKeys(reflect.TypeOf(cfg.Client), ClientSection+".") {
		seen[k] = true
	}
	content, err := cfg.Render()
	if err != nil {
		return nil, err
	}
	doc, err := parseTOML(content)
	if err != nil {
		return nil, err
	}
	for _, k := range leafKeys(doc, "") {
		seen[k] = true
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys, nil
}

// structKeys returns the dotted mapstructure keys of t's leaf fields.
func structKeys(t reflect.Type, prefix string) []string {
	var keys []string
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, opts, _ := strings.Cut(f.Tag.Get("mapstructure"), ",")
		if opts == "remain" || name == "-" {
			continue
		}
		ft := f.Type
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if opts == "squash" || (f.Anonymous && name == "") {
			keys = append(keys, structKeys(ft, prefix)...)
			continue
		}
		if name == "" {
			name = f.Name
		}
		name = strings.ToLower(name)
		if ft.Kind() == reflect.Struct && ft.PkgPath() != "time" {
			keys = append(keys, structKeys(ft, prefix+name+".")...)
			continue
		}
		keys = append(keys, prefix+name)
	}
	return keys
}
