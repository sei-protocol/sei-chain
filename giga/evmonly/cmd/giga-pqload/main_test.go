package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The addresses are sei-load's for this seed and shard, so it can send from the accounts setup creates.
func TestSendersMatchSeiLoad(t *testing.T) {
	*seed, *shard = "giga-pq", 3
	for scheme, want := range map[string][]string{
		"ML-DSA-44": {"0xDceB94e053C1Fe75094Da784C97700565621aB01", "0xaBf0bF8a9eb513719d119cEEbf4aD65A93fA9B4d"},
		"ML-DSA-65": {"0xc710259c3B0E3b3446b30C06CA58537fFd0E5f33", "0xD26BfAee3722581A7C64c3d90A9197Bd05C09a60"},
	} {
		*schemeName = scheme
		require.Equal(t, want, []string{deriveSender(0).address.Hex(), deriveSender(1).address.Hex()})
	}
}
