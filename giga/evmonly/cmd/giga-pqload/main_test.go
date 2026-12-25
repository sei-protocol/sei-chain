package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The addresses are sei-load's for this seed and shard, so it can send from the accounts setup creates.
func TestSendersMatchSeiLoad(t *testing.T) {
	*seed, *shard = "giga-pq", 3
	require.Equal(t, "0xDceB94e053C1Fe75094Da784C97700565621aB01", deriveSender(0).address.Hex())
	require.Equal(t, "0xaBf0bF8a9eb513719d119cEEbf4aD65A93fA9B4d", deriveSender(1).address.Hex())
}
