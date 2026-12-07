package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/go-viper/mapstructure/v2"
)

// Origin is where Load found the configuration file layer.
type Origin int

const (
	// OriginNone means no configuration file exists, so only defaults and overrides apply.
	OriginNone Origin = iota
	// OriginFile means the layer came from sei.toml.
	OriginFile
	// OriginLegacy means the layer came from config.toml, app.toml and client.toml.
	OriginLegacy
)

// LegacyFileNames are the files sei.toml replaces, under <home>/config.
var LegacyFileNames = []string{"config.toml", "app.toml", "client.toml"}

// ErrConflictingFiles is returned when sei.toml and a legacy configuration file both exist.
var ErrConflictingFiles = errors.New("sei.toml and legacy configuration files both exist")

// Sources are the layers Load resolves over the defaults, lowest first: the configuration
// file under Home, the environment, then Flags.
type Sources struct {
	Home string
	// LookupEnv reads the environment; nil means os.LookupEnv.
	LookupEnv func(string) (string, bool)
	// Flags holds the flags set explicitly on the command line, keyed by sei.toml key.
	Flags map[string]any
	// FlagDefaults holds flag defaults, returned by Get for keys no other layer sets.
	FlagDefaults map[string]any
}

// Loaded is a resolved configuration.
type Loaded struct {
	Config   *SeidConfig
	Origin   Origin
	Warnings []string

	settings     tree
	lookupEnv    func(string) (string, bool)
	flagDefaults map[string]any
}

// Load resolves the configuration under src.Home: defaults < configuration file <
// SEI_* environment variables < flags.
func Load(src Sources) (*Loaded, error) {
	lookupEnv := src.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	file, origin, warnings, err := readConfigFiles(src.Home)
	if err != nil {
		return nil, err
	}
	keys, err := Keys()
	if err != nil {
		return nil, err
	}
	env, envWarnings := envOverrides(lookupEnv, append(keys, leafKeys(file, "")...))
	settings := merge(merge(file, env), flagOverrides(src.Flags))

	cfg, err := decode(settings)
	if err != nil {
		return nil, err
	}
	cfg.Tendermint.SetRoot(src.Home)
	return &Loaded{
		Config:       cfg,
		Origin:       origin,
		Warnings:     append(warnings, envWarnings...),
		settings:     settings,
		lookupEnv:    lookupEnv,
		flagDefaults: src.FlagDefaults,
	}, nil
}

// Get returns the resolved value of the dotted key, or nil if no layer sets it. It lets a
// Loaded serve as the AppOptions the application constructor reads.
func (l *Loaded) Get(key string) any {
	key = strings.ToLower(key)
	if v, ok := lookup(l.settings, key); ok {
		return v
	}
	if v, _, ok := lookupEnvVar(l.lookupEnv, key); ok {
		return v
	}
	return l.flagDefaults[key]
}

// Settings returns the resolved configuration file, environment and flag layers as one tree.
func (l *Loaded) Settings() map[string]any {
	return clone(l.settings)
}

func readConfigFiles(home string) (tree, Origin, []string, error) {
	path := Path(home)
	var legacy []string
	for _, name := range LegacyFileNames {
		p := filepath.Join(home, "config", name)
		if fileExists(p) {
			legacy = append(legacy, p)
		}
	}
	switch {
	case fileExists(path) && len(legacy) > 0:
		return nil, OriginNone, nil, fmt.Errorf("%w: remove %s or %s", ErrConflictingFiles, path, strings.Join(legacy, ", "))
	case fileExists(path):
		doc, err := readTOML(path)
		return doc, OriginFile, nil, err
	case len(legacy) > 0:
		doc, err := readLegacyFiles(home)
		warning := fmt.Sprintf("%s are deprecated; run `seid config migrate` to replace them with %s", strings.Join(legacy, ", "), path)
		return doc, OriginLegacy, []string{warning}, err
	default:
		return tree{}, OriginNone, nil, nil
	}
}

// readLegacyFiles merges config.toml and app.toml at the top level and client.toml under [client].
func readLegacyFiles(home string) (tree, error) {
	merged := tree{}
	for _, name := range LegacyFileNames {
		p := filepath.Join(home, "config", name)
		if !fileExists(p) {
			continue
		}
		doc, err := readTOML(p)
		if err != nil {
			return nil, err
		}
		if name == "client.toml" {
			doc = tree{ClientSection: doc}
		}
		merged = merge(merged, doc)
	}
	return merged, nil
}

func readTOML(path string) (tree, error) {
	content, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	doc, err := parseTOML(content)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return doc, nil
}

// Exists reports whether home holds sei.toml or any legacy configuration file.
func Exists(home string) bool {
	if fileExists(Path(home)) {
		return true
	}
	for _, name := range LegacyFileNames {
		if fileExists(filepath.Join(home, "config", name)) {
			return true
		}
	}
	return false
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// envOverrides returns the keys set by a non-empty SEI_* variable, or by its deprecated SEID_*
// alias, with a warning for each alias in use.
func envOverrides(lookupEnv func(string) (string, bool), keys []string) (tree, []string) {
	out := tree{}
	var warnings []string
	for _, key := range keys {
		v, name, ok := lookupEnvVar(lookupEnv, key)
		if !ok {
			continue
		}
		set(out, key, v)
		if name != EnvVar(key) {
			warnings = append(warnings, fmt.Sprintf("%s is deprecated; use %s", name, EnvVar(key)))
		}
	}
	return out, warnings
}

// lookupEnvVar returns the value of key's environment variable and the variable that set it.
func lookupEnvVar(lookupEnv func(string) (string, bool), key string) (value, name string, ok bool) {
	if v, ok := lookupNonEmpty(lookupEnv, EnvVar(key)); ok {
		return v, EnvVar(key), true
	}
	if alias, ok := deprecatedEnvVar(key); ok {
		if v, ok := lookupNonEmpty(lookupEnv, alias); ok {
			return v, alias, true
		}
	}
	return "", "", false
}

func lookupNonEmpty(lookupEnv func(string) (string, bool), name string) (string, bool) {
	v, ok := lookupEnv(name)
	return v, ok && v != ""
}

func flagOverrides(flags map[string]any) tree {
	out := tree{}
	for key, v := range flags {
		set(out, strings.ToLower(key), v)
	}
	return out
}

// decode overlays settings on the defaults with the weak typing viper applies, so a string from
// the environment decodes into a bool, number, duration or comma-separated slice.
func decode(settings tree) (*SeidConfig, error) {
	cfg := DefaultSeidConfig()
	client, _ := settings[ClientSection].(tree)
	for _, target := range []struct {
		input  any
		output any
	}{
		{settings, cfg.Tendermint},
		{settings, &cfg.App},
		{client, &cfg.Client},
	} {
		decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
			DecodeHook: mapstructure.ComposeDecodeHookFunc(
				mapstructure.StringToTimeDurationHookFunc(),
				stringToWeakSlice,
			),
			WeaklyTypedInput: true,
			Squash:           true,
			Result:           target.output,
		})
		if err != nil {
			return nil, err
		}
		if err := decoder.Decode(target.input); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

func stringToWeakSlice(from, to reflect.Type, data any) (any, error) {
	if from.Kind() != reflect.String || to.Kind() != reflect.Slice {
		return data, nil
	}
	if data.(string) == "" {
		return []string{}, nil
	}
	return strings.Split(data.(string), ","), nil
}
