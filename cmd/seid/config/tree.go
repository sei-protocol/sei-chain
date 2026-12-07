package config

import (
	"maps"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// tree is a decoded TOML document whose keys are all lower case.
type tree = map[string]any

func parseTOML(content []byte) (tree, error) {
	var doc tree
	if err := toml.Unmarshal(content, &doc); err != nil {
		return nil, err
	}
	return lowerKeys(doc), nil
}

func lowerKeys(t tree) tree {
	out := make(tree, len(t))
	for k, v := range t {
		out[strings.ToLower(k)] = lowerValue(v)
	}
	return out
}

func lowerValue(v any) any {
	switch v := v.(type) {
	case tree:
		return lowerKeys(v)
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = lowerValue(e)
		}
		return out
	default:
		return v
	}
}

// lookup returns the value at the dotted key.
func lookup(t tree, key string) (any, bool) {
	var cur any = t
	for part := range strings.SplitSeq(key, ".") {
		m, ok := cur.(tree)
		if !ok {
			return nil, false
		}
		if cur, ok = m[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// set stores v at the dotted key, replacing any non-table value on the way.
func set(t tree, key string, v any) {
	parts := strings.Split(key, ".")
	for _, part := range parts[:len(parts)-1] {
		next, ok := t[part].(tree)
		if !ok {
			next = tree{}
			t[part] = next
		}
		t = next
	}
	t[parts[len(parts)-1]] = v
}

// merge returns dst overlaid with src, table by table; neither input is modified.
func merge(dst, src tree) tree {
	out := maps.Clone(dst)
	if out == nil {
		out = tree{}
	}
	for k, v := range src {
		if sub, ok := v.(tree); ok {
			if base, ok := out[k].(tree); ok {
				out[k] = merge(base, sub)
				continue
			}
		}
		out[k] = v
	}
	return out
}

func clone(t tree) tree {
	out := make(tree, len(t))
	for k, v := range t {
		if sub, ok := v.(tree); ok {
			v = clone(sub)
		}
		out[k] = v
	}
	return out
}

// leafKeys returns the dotted keys of every non-table value in t.
func leafKeys(t tree, prefix string) []string {
	var keys []string
	for k, v := range t {
		if sub, ok := v.(tree); ok {
			keys = append(keys, leafKeys(sub, prefix+k+".")...)
			continue
		}
		keys = append(keys, prefix+k)
	}
	return keys
}
