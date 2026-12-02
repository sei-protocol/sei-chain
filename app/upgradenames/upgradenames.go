// Package upgradenames holds the upgrade names this build ships.
package upgradenames

import (
	_ "embed"
	"slices"
	"strings"

	"golang.org/x/mod/semver"
)

//go:embed tags
var tags string

//go:embed giga_tags
var gigaTags string

var (
	release = Parse(tags)
	giga    = parseGiga(gigaTags)
)

// Release returns the upgrade names this build embeds, in semver order.
func Release() []string {
	return slices.Clone(release)
}

// Latest returns the last name of Release.
func Latest() string {
	return release[len(release)-1]
}

// Giga returns the EVM-only upgrade names this build embeds, in file order.
func Giga() []string {
	return slices.Clone(giga)
}

// Parse splits a newline- or comma-separated list of upgrade names and returns
// them in semver order.
func Parse(list string) []string {
	upgrades := strings.FieldsFunc(list, func(r rune) bool {
		return r == '\n' || r == ','
	})
	// Upgrades names must be in alphabetical order
	// https://github.com/cosmos/cosmos-sdk/issues/11707
	semver.Sort(upgrades)
	return upgrades
}

// parseGiga splits a newline-separated list of upgrade names in file order,
// skipping blank lines.
func parseGiga(list string) []string {
	var upgrades []string
	for line := range strings.SplitSeq(list, "\n") {
		if name := strings.TrimSpace(line); name != "" {
			upgrades = append(upgrades, name)
		}
	}
	return upgrades
}
