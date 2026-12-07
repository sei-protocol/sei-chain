package types_test

import (
	"testing"

	gigaevmtypes "github.com/sei-protocol/sei-chain/giga/deps/xevm/types"
	"github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

// TestGigaEVMForkActivationKeysMatch pins the key the giga EVM reads the
// SeiAmsterdam activation time from to the key the V2 EVM records it under.
func TestGigaEVMForkActivationKeysMatch(t *testing.T) {
	require.Equal(t,
		types.EVMForkActivationTimeKey(types.EVMForkSeiAmsterdam),
		gigaevmtypes.EVMForkActivationTimeKey(gigaevmtypes.EVMForkSeiAmsterdam))
}
