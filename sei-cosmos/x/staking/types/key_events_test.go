package types_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

func TestKeyEventLayoutsFitEVMLogs(t *testing.T) {
	for eventType, layout := range types.KeyEventLayouts {
		require.NotEmpty(t, layout.Indexed, eventType)
		require.LessOrEqual(t, len(layout.Indexed), 3, "%s has more indexed attributes than an EVM log has topics", eventType)
		seen := map[string]bool{}
		for _, key := range layout.Attributes() {
			require.False(t, seen[key], "%s repeats %s", eventType, key)
			seen[key] = true
		}
	}
}

func TestNewKeyEvent(t *testing.T) {
	e := types.NewKeyEvent(types.EventTypeNoEligibleConsPubKey, "seivaloper1", "ed25519")
	require.Equal(t, types.EventTypeNoEligibleConsPubKey, e.Type)
	require.Len(t, e.Attributes, 2)
	require.Equal(t, types.AttributeKeyValidator, string(e.Attributes[0].Key))
	require.Equal(t, "ed25519", string(e.Attributes[1].Value))

	require.Panics(t, func() { types.NewKeyEvent(types.EventTypeNoEligibleConsPubKey, "seivaloper1") })
	require.Panics(t, func() { types.NewKeyEvent("delegate", "x") })
}
